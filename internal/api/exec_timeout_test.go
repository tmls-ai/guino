package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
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
