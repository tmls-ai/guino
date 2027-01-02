package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream down"))
			return
		}
		w.WriteHeader(http.StatusRequestTimeout)
		_, _ = w.Write([]byte(`{"error":"timed out","code":"exec_timeout","stdout":"half","stderr":"warn","truncated":true}`))
	}))
	defer srv.Close()
	c := New(srv.URL)

	_, err := c.Exec(context.Background(), "a", ExecOpts{Cmd: []string{"x"}})
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, APIError{StatusCode: 408, Code: "exec_timeout", Message: "timed out", Stdout: "half", Stderr: "warn", Truncated: true}, *apiErr)
	assert.EqualError(t, err, "API error (408): timed out")

	err = c.Health(context.Background())
	require.True(t, errors.As(err, &apiErr))
	assert.Empty(t, apiErr.Code)
	assert.EqualError(t, err, "API error (502): upstream down")
}

func TestClient_ListSandboxesByLabel(t *testing.T) {
	features := `["label_filter"]`
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			_, _ = w.Write([]byte(`{"features":` + features + `}`))
			return
		}
		asked = r.URL.Query()["label"]
		_, _ = w.Write([]byte(`[{"id":"a","labels":{"app":"web"}}]`))
	}))
	defer srv.Close()

	got, err := New(srv.URL).ListSandboxesByLabel(context.Background(), map[string]string{"app": "web", "q": "a&b=c"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"app=web", "q=a&b=c"}, asked)
	assert.Equal(t, map[string]string{"app": "web"}, got[0].Labels)

	// An older server would list everything: refuse instead.
	features, asked = `["labels"]`, nil
	_, err = New(srv.URL).ListSandboxesByLabel(context.Background(), map[string]string{"app": "web"})
	assert.ErrorContains(t, err, "label_filter")
	assert.Nil(t, asked)
}
