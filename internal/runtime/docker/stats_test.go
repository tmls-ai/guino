package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The CPU share needs the sample before, which Docker leaves out of a one-shot
// answer.
func TestStats_AsksForTwoSamples(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"cpu_stats":{"cpu_usage":{"total_usage":300},"system_cpu_usage":2000,"online_cpus":2},
			"precpu_stats":{"cpu_usage":{"total_usage":200},"system_cpu_usage":1000}}`))
	}))
	defer srv.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.48"))
	require.NoError(t, err)

	stats, err := (&DockerRuntime{cli: cli}).Stats(context.Background(), "a")
	require.NoError(t, err)
	assert.Equal(t, "stream=0", query)
	assert.InDelta(t, 20, stats.CPUPercent, 0.01)
}
