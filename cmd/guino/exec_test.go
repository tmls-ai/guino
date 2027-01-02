package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The command arrives as it was typed, also with a -- of its own.
func TestExecKeepsTheCommand(t *testing.T) {
	var got struct {
		Cmd []string `json:"cmd"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"exit_code":0}`))
	}))
	defer srv.Close()

	for _, c := range []struct{ args, want []string }{
		{[]string{"a", "--", "ls", "-la"}, []string{"ls", "-la"}},
		{[]string{"a", "ls"}, []string{"ls"}},
		{[]string{"a", "git", "log", "--", "path"}, []string{"git", "log", "--", "path"}},
		{[]string{"a", "--", "git", "log", "--", "path"}, []string{"git", "log", "--", "path"}},
	} {
		cmd := execCmd()
		cmd.Flags().String("server", srv.URL, "")
		cmd.SetArgs(c.args)
		require.NoError(t, cmd.Execute())
		assert.Equal(t, c.want, got.Cmd)
	}
}

func TestServerAddressNeedsAScheme(t *testing.T) {
	cmd := rmCmd()
	cmd.Flags().String("server", "localhost:8080", "")
	cmd.SetArgs([]string{"a"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	assert.ErrorContains(t, cmd.Execute(), "must start with http:// or https://")
}

func TestCreateTimeoutTakesADuration(t *testing.T) {
	var got struct {
		Timeout int `json:"timeout"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"a"}`))
	}))
	defer srv.Close()
	create := func(timeout string) error {
		cmd := createCmd()
		cmd.Flags().String("server", srv.URL, "")
		cmd.SetArgs([]string{"--timeout", timeout})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		return cmd.Execute()
	}
	for text, want := range map[string]int{"300": 300, "1h": 3600, "1m30s": 90} {
		require.NoError(t, create(text))
		assert.Equal(t, want, got.Timeout, text)
	}
	for _, text := range []string{"soon", "1500ms"} {
		assert.ErrorContains(t, create(text), "whole seconds")
	}
}

// Another program reads the list through a pipe, where colour codes are noise.
func TestListHasNoColoursInAPipe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"a","status":"running"}]`))
	}))
	defer srv.Close()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = stdout })

	cmd := lsCmd()
	cmd.Flags().String("server", srv.URL, "")
	cmd.SetArgs(nil)
	require.NoError(t, cmd.Execute())
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Contains(t, string(out), "running")
	assert.NotContains(t, string(out), "\033")
}
