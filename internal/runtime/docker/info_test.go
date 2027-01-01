package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/docker/docker/client"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// Info tells a container that is gone from a Docker that could not answer.
func TestInfo_OnlyNotFoundMeansGone(t *testing.T) {
	status := http.StatusNotFound
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"x"}`))
	}))
	defer srv.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.48"))
	require.NoError(t, err)
	rt := &DockerRuntime{cli: cli}

	_, err = rt.Info(context.Background(), "a")
	require.ErrorIs(t, err, runtime.ErrContainerNotFound)

	status = http.StatusInternalServerError
	_, err = rt.Info(context.Background(), "a")
	require.Error(t, err)
	require.NotErrorIs(t, err, runtime.ErrContainerNotFound)

	srv.Close()
	_, err = rt.Info(context.Background(), "a")
	require.Error(t, err)
	require.NotErrorIs(t, err, runtime.ErrContainerNotFound)
}
