package docker

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// s6-overlay and systemd end at once unless they are PID 1, so an image that
// starts one gets no second init.
func TestCreateKeepsTheInitOfTheImage(t *testing.T) {
	for name, tc := range map[string]struct {
		image string
		cmd   []string
		init  bool
	}{
		"plain command":    {`{"Cmd":["sleep","infinity"]}`, nil, true},
		"s6-overlay":       {`{"Entrypoint":["/init"]}`, nil, false},
		"s6 with own args": {`{"Entrypoint":["/init"]}`, []string{"sleep", "1"}, false},
		"systemd":          {`{"Cmd":["/lib/systemd/systemd"]}`, nil, false},
		"systemd replaced": {`{"Cmd":["/sbin/init"]}`, []string{"sleep", "1"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			var created string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/images/"):
					_, _ = w.Write([]byte(`{"Id":"sha256:1","Config":` + tc.image + `}`))
				case strings.HasSuffix(r.URL.Path, "/containers/create"):
					body, _ := io.ReadAll(r.Body)
					created = string(body)
					_, _ = w.Write([]byte(`{"Id":"1"}`))
				default:
					_, _ = w.Write([]byte(`{}`))
				}
			}))
			defer srv.Close()
			cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.47"))
			require.NoError(t, err)
			defer func() { _ = cli.Close() }()

			rt := &DockerRuntime{cli: cli, logger: slog.Default()}
			require.NoError(t, rt.Create(t.Context(), "a", runtime.SandboxConfig{Image: "x", Cmd: tc.cmd, NetworkMode: runtime.NetworkModeInternal}))
			require.NotEmpty(t, created)
			assert.Equal(t, tc.init, strings.Contains(created, `"Init":true`), created)
		})
	}
}
