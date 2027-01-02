package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
