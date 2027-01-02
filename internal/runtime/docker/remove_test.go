package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/docker/docker/client"
	"github.com/stretchr/testify/require"
)

func fakeDocker(t *testing.T, answer http.HandlerFunc) *DockerRuntime {
	t.Helper()
	srv := httptest.NewServer(answer)
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.48"))
	require.NoError(t, err)
	return &DockerRuntime{cli: cli}
}

func TestRemove_TakesUnnamedVolumesAlong(t *testing.T) {
	var query string
	rt := fakeDocker(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.WriteHeader(http.StatusNoContent)
	})
	require.NoError(t, rt.Remove(context.Background(), "a"))
	require.Equal(t, "force=1&v=1", query)
}

// A container started by hand from a snapshot image inherits the labels of the
// sandbox. It is not a sandbox.
func TestList_OnlyContainersWithASandboxName(t *testing.T) {
	rt := fakeDocker(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"Names":["/den-a"],"Labels":{"den.id":"a"}},{"Names":["/mine"],"Labels":{"den.id":"a"}},{"Names":[],"Labels":{"den.id":"b"}}]`))
	})
	got, err := rt.List(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "den-a", got[0].Name)
}
