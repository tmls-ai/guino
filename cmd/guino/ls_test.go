package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLsSendsTheLabels(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			_, _ = w.Write([]byte(`{"features":["label_filter"]}`))
			return
		}
		asked = r.URL.Query()["label"]
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	run := func(args ...string) error {
		cmd := lsCmd()
		cmd.Flags().String("server", srv.URL, "")
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		return cmd.Execute()
	}

	require.NoError(t, run("--label", "app=web", "--label", "q=a,b=c"))
	assert.ElementsMatch(t, []string{"app=web", "q=a,b=c"}, asked)
	for _, bad := range [][]string{{"app"}, {"=web"}, {"a=1", "a=2"}} {
		var args []string
		for _, b := range bad {
			args = append(args, "--label", b)
		}
		assert.Error(t, run(args...), bad)
	}
}
