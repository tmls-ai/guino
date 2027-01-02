package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

// execServer is the real server, with its timeouts cut to a second, on a mock
// runtime. It returns the exec URL of one sandbox.
func execServer(t *testing.T, mock *enginetest.MockRuntime) string {
	t.Helper()
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	eng := engine.NewEngine(mock, st, config.SandboxConfig{DefaultImage: "x", DefaultTimeout: time.Minute, MaxSandboxes: 5},
		config.S3Config{}, config.DefaultConfig().Resource, netpolicy.Policy{}, slog.Default())
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)

	s := NewServer(eng, mock, config.DefaultConfig(), slog.Default())
	s.httpServer.ReadTimeout, s.httpServer.WriteTimeout = time.Second, time.Second
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = s.httpServer.Serve(l) }()
	t.Cleanup(func() { _ = s.httpServer.Close() })
	return "http://" + l.Addr().String() + "/api/v1/sandboxes/" + sb.ID + "/exec"
}

// A command may take longer than the server's read and write timeouts.
func TestExec_OutlivesTheServerTimeouts(t *testing.T) {
	mock := enginetest.NewMockRuntime()
	var got time.Duration
	mock.ExecFn = func(ctx context.Context, _ string, opts runtime.ExecOpts) (*runtime.ExecResult, error) {
		got = opts.Timeout
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
			return &runtime.ExecResult{Stdout: "done", Truncated: true}, nil
		}
	}
	resp, err := http.Post(execServer(t, mock), "application/json", strings.NewReader(`{"cmd":["x"]}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{"exit_code":0,"stdout":"done","stderr":"","truncated":true}`, string(body))
	assert.Equal(t, 5*time.Minute, got, "a request without a timeout gets the longest one")
}

func TestExec_TimeoutAnswers408WithTheOutput(t *testing.T) {
	mock := enginetest.NewMockRuntime()
	mock.ExecFn = func(_ context.Context, _ string, opts runtime.ExecOpts) (*runtime.ExecResult, error) {
		assert.Equal(t, 7*time.Second, opts.Timeout)
		return &runtime.ExecResult{Stdout: "half"}, runtime.ErrExecTimeout
	}
	resp, err := http.Post(execServer(t, mock), "application/json", strings.NewReader(`{"cmd":["x"],"timeout":7}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.Equal(t, "half", body["stdout"])
	assert.Contains(t, body["error"], "timed out")
}

// kill_on_timeout reaches the runtime, and its answer reaches the caller.
func TestExec_KillOnTimeout(t *testing.T) {
	for _, killed := range []bool{true, false} {
		mock := enginetest.NewMockRuntime()
		mock.ExecFn = func(_ context.Context, _ string, opts runtime.ExecOpts) (*runtime.ExecResult, error) {
			assert.True(t, opts.KillOnTimeout)
			return &runtime.ExecResult{Killed: &killed}, runtime.ErrExecTimeout
		}
		resp, err := http.Post(execServer(t, mock), "application/json", strings.NewReader(`{"cmd":["x"],"kill_on_timeout":true}`))
		require.NoError(t, err)
		var body map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
		assert.Equal(t, killed, body["killed"])
		assert.Equal(t, runtime.TimeoutMessage(&killed), body["error"])
	}
}

// A file may take longer to arrive than the server's timeouts, and the answer
// still gets out.
func TestWriteFile_OutlivesTheServerTimeouts(t *testing.T) {
	url := strings.TrimSuffix(execServer(t, enginetest.NewMockRuntime()), "/exec") + "/files?path=/a"
	body, w := io.Pipe()
	go func() {
		_, _ = w.Write([]byte("first"))
		time.Sleep(1500 * time.Millisecond)
		_, _ = w.Write([]byte("last"))
		_ = w.Close()
	}()
	req, err := http.NewRequest(http.MethodPut, url, body)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// Files and previews may take longer than the server's timeouts too.
func TestTransfers_OutliveTheServerTimeouts(t *testing.T) {
	const slow = 1500 * time.Millisecond
	mock := enginetest.NewMockRuntime()
	mock.IP = "127.0.0.1"
	mock.FileFn = func(string) error { time.Sleep(slow); return nil }
	sandbox := strings.TrimSuffix(execServer(t, mock), "/exec")
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	t.Cleanup(app.Close)
	proxy := "/proxy/" + app.URL[strings.LastIndex(app.URL, ":")+1:] + "/"
	form := "--b\r\nContent-Disposition: form-data; name=\"path\"\r\n\r\n/a\r\n--b\r\n" +
		"Content-Disposition: form-data; name=\"file\"; filename=\"a\"\r\n\r\nx\r\n--b--\r\n"

	for _, c := range []struct{ name, method, path, body string }{
		{"read", http.MethodGet, "/files?path=/a", ""},
		{"download", http.MethodGet, "/files/download?path=/a", ""},
		{"upload", http.MethodPost, "/files/upload", form},
		{"preview", http.MethodPost, proxy, "first and last"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var body io.Reader
			if c.body != "" {
				pr, pw := io.Pipe()
				go func() {
					_, _ = io.WriteString(pw, c.body[:5])
					time.Sleep(slow)
					_, _ = io.WriteString(pw, c.body[5:])
					_ = pw.Close()
				}()
				body = pr
			}
			req, err := http.NewRequest(c.method, sandbox+c.path, body)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode, string(got))
			if c.name == "preview" {
				assert.Equal(t, c.body, string(got))
			}
		})
	}
}

// The body of an upload has a limit before it is written to the disk.
func TestUpload_TooLarge(t *testing.T) {
	url := strings.TrimSuffix(execServer(t, enginetest.NewMockRuntime()), "/exec") + "/files/upload"
	head := "--b\r\nContent-Disposition: form-data; name=\"path\"\r\n\r\n/a\r\n--b\r\n" +
		"Content-Disposition: form-data; name=\"file\"; filename=\"a\"\r\n\r\n"
	body := io.MultiReader(strings.NewReader(head), io.LimitReader(zeros{}, 102<<20), strings.NewReader("\r\n--b--\r\n"))
	resp, err := http.Post(url, "multipart/form-data; boundary=b", body)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, string(got))
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
