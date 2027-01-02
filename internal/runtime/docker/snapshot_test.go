package docker

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// On a Docker without snapshots one that is asked for is not found, which the
// API answers with 404, and the list is [] in JSON.
func TestSnapshots_None(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.47"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	r := &DockerRuntime{cli: cli}

	_, err = r.SnapshotImage(t.Context(), "gone")
	assert.ErrorIs(t, err, runtime.ErrSnapshotNotFound)
	assert.ErrorIs(t, r.RemoveSnapshot(t.Context(), "gone"), runtime.ErrSnapshotNotFound)

	list, err := r.ListSnapshots(t.Context(), "")
	require.NoError(t, err)
	got, err := json.Marshal(list)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(got))
}
