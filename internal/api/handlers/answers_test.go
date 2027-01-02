package handlers

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// A file call on a stopped sandbox, or a read of a directory, is the caller's
// mistake and no 500.
func TestFiles_AnswerForWhatCannotBeRead(t *testing.T) {
	eng, mock := newTestEngineWithMock(t)
	h := NewFileHandler(eng, slog.Default())
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	r := chi.NewRouter()
	r.Get("/{id}/files", h.ReadFile)
	r.Put("/{id}/files", h.WriteFile)
	r.Get("/{id}/files/list", h.ListDir)
	r.Get("/{id}/files/download", h.Download)
	call := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/"+sb.ID+path+"?path=/tmp", strings.NewReader("x")))
		return w
	}

	mock.FileFn = func(string) error { return fmt.Errorf("/tmp: %w", runtime.ErrIsDirectory) }
	for _, path := range []string{"/files", "/files/download"} {
		w := call("GET", path)
		assert.Equal(t, http.StatusBadRequest, w.Code, path)
		assert.Contains(t, w.Body.String(), "path is a directory: /tmp")
	}

	mock.FileFn = nil
	require.NoError(t, eng.StopSandbox(context.Background(), sb.ID))
	mock.Exited[sb.ID] = true
	for _, c := range [][2]string{{"GET", "/files"}, {"PUT", "/files"}, {"GET", "/files/list"}, {"GET", "/files/download"}} {
		w := call(c[0], c[1])
		assert.Equal(t, http.StatusConflict, w.Code, "%s %s", c[0], c[1])
		assert.Contains(t, w.Body.String(), "sandbox is not running")
	}
}

func TestBodyOverTheLimitIs413(t *testing.T) {
	h := NewSandboxHandler(newTestEngine(t), slog.Default())
	for body, want := range map[string]int{
		`{"image":"` + strings.Repeat("a", 2<<20) + `"}`: http.StatusRequestEntityTooLarge,
		`{`: http.StatusBadRequest,
	} {
		w := httptest.NewRecorder()
		h.Create(w, httptest.NewRequest("POST", "/api/v1/sandboxes", strings.NewReader(body)))
		assert.Equal(t, want, w.Code)
	}
}

func TestPortHandler_List_NoPortsIsAnEmptyList(t *testing.T) {
	eng := newTestEngine(t)
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	r := chi.NewRouter()
	r.Get("/{id}/ports", NewPortHandler(eng, slog.Default()).List)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/"+sb.ID+"/ports", nil))
	assert.JSONEq(t, "[]", w.Body.String())
}

// A browser refuses a response that allows its origin twice.
func TestProxy_AllowOriginOnce(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}))
	defer app.Close()
	u, err := url.Parse(app.URL)
	require.NoError(t, err)
	srv, id := proxyServer(t)
	outer := httptest.NewServer(cors.Handler(cors.Options{AllowedOrigins: []string{"http://allowed.example"}})(srv.Config.Handler))
	defer outer.Close()

	for origin, want := range map[string]string{"http://allowed.example": "http://allowed.example", "": "*"} {
		req, err := http.NewRequest("GET", outer.URL+"/api/v1/sandboxes/"+id+"/proxy/"+u.Port()+"/", nil)
		require.NoError(t, err)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		assert.Equal(t, []string{want}, resp.Header.Values("Access-Control-Allow-Origin"))
	}
}
