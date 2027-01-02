package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
)

// Every named failure has its code, and status and text are as before.
func TestErrorCodes(t *testing.T) {
	kept := func(err error) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { require.True(t, writeKeptError(w, fmt.Errorf("op: %w", err))) }
	}
	cause := func(status int, err error) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { writeFailure(w, status, err, "m") }
	}
	for name, c := range map[string]struct {
		write  func(http.ResponseWriter)
		status int
		body   string
	}{
		"not found":         {func(w http.ResponseWriter) { writeError(w, 404, "sandbox not found") }, 404, `{"code":"not_found","error":"sandbox not found"}`},
		"invalid input":     {func(w http.ResponseWriter) { writeError(w, 400, "cmd is required") }, 400, `{"code":"invalid_input","error":"cmd is required"}`},
		"host bind":         {cause(422, engine.ErrHostBindRejected), 422, `{"code":"invalid_input","error":"m"}`},
		"not running":       {kept(engine.ErrNotRunning), 409, `{"code":"not_running","error":"sandbox is not running"}`},
		"container stopped": {kept(runtime.ErrContainerNotRunning), 409, `{"code":"not_running","error":"sandbox is not running"}`},
		"container missing": {kept(engine.ErrContainerMissing), 409, `{"code":"container_missing","error":"` + engine.ErrContainerMissing.Error() + `"}`},
		"archiving":         {kept(engine.ErrArchiving), 409, `{"code":"archiving","error":"op: ` + engine.ErrArchiving.Error() + `"}`},
		"busy":              {kept(engine.ErrBusy), 409, `{"code":"busy","error":"op: ` + engine.ErrBusy.Error() + `"}`},
		"not uploaded":      {kept(engine.ErrNotUploaded), 502, `{"code":"upload_failed","error":"` + engine.ErrNotUploaded.Error() + `"}`},
		"in use":            {cause(409, engine.ErrInUse), 409, `{"code":"in_use","error":"m"}`},
		"no state":          {cause(409, engine.ErrNoState), 409, `{"code":"no_state","error":"m"}`},
		"draining":          {kept(engine.ErrDraining), 409, `{"code":"draining","error":"draining"}`},
		"sandbox limit":     {kept(engine.ErrLimitReached), 429, `{"code":"sandbox_limit","error":"maximum sandbox limit reached"}`},
		"memory pressure":   {kept(engine.ErrPressureTooHigh), 503, `{"code":"memory_pressure","error":"host under critical memory pressure"}`},
		"disk full":         {kept(runtime.ErrDiskFull), 503, `{"code":"disk_full","error":"op: ` + runtime.ErrDiskFull.Error() + `"}`},
		"image missing":     {cause(422, runtime.ErrImageNotFound), 422, `{"code":"image_missing","error":"m"}`},
		"name taken":        {cause(409, engine.ErrNameTaken), 409, `{"code":"name_taken","error":"m"}`},
		"restore key":       {cause(422, engine.ErrRestoreKeyNotFound), 422, `{"code":"restore_key_not_found","error":"m"}`},
		"no name":           {cause(500, errors.New("x")), 500, `{"error":"m"}`},
	} {
		w := httptest.NewRecorder()
		c.write(w)
		assert.Equal(t, c.status, w.Code, name)
		assert.Equal(t, c.body+"\n", w.Body.String(), name)
	}
}

func TestExecTimeoutHasItsCodeAndOutput(t *testing.T) {
	eng, mock := newTestEngineWithMock(t)
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	mock.ExecFn = func(context.Context, string, runtime.ExecOpts) (*runtime.ExecResult, error) {
		return &runtime.ExecResult{Stdout: "half"}, runtime.ErrExecTimeout
	}
	r := chi.NewRouter()
	r.Post("/{id}/exec", NewExecHandler(eng, slog.Default()).Exec)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/"+sb.ID+"/exec", strings.NewReader(`{"cmd":["x"]}`)))
	assert.Equal(t, http.StatusRequestTimeout, w.Code)
	assert.JSONEq(t, `{"error":"`+runtime.ErrExecTimeout.Error()+`","code":"exec_timeout","stdout":"half","stderr":""}`, w.Body.String())
}

func TestListByLabel(t *testing.T) {
	eng := newTestEngine(t)
	h := NewSandboxHandler(eng, slog.Default())
	ids := map[string]string{}
	for name, labels := range map[string]map[string]string{
		"both": {"app": "web", "env": "a=b"},
		"one":  {"app": "web", "empty": ""},
		"none": nil,
	} {
		sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{Labels: labels})
		require.NoError(t, err)
		ids[sb.ID] = name
	}
	for query, want := range map[string][]string{
		"":                                 {"both", "one", "none"},
		"?label=app=web":                   {"both", "one"},
		"?label=app=web&label=env%3Da%3Db": {"both"},
		"?label=empty=":                    {"one"},
		"?label=app=web&label=app=db":      {},
		"?label=missing=":                  {},
	} {
		w := httptest.NewRecorder()
		h.List(w, httptest.NewRequest("GET", "/api/v1/sandboxes"+query, nil))
		require.Equal(t, http.StatusOK, w.Code, query)
		got := []string{}
		for id, name := range ids {
			if strings.Contains(w.Body.String(), id) {
				got = append(got, name)
			}
		}
		assert.ElementsMatch(t, want, got, query)
	}
	for _, query := range []string{"?label=app", "?label==web", "?label=", "?label=app=web&label=x"} {
		w := httptest.NewRecorder()
		h.List(w, httptest.NewRequest("GET", "/api/v1/sandboxes"+query, nil))
		assert.Equal(t, http.StatusBadRequest, w.Code, query)
		assert.Contains(t, w.Body.String(), `"code":"invalid_input"`, query)
	}
}
