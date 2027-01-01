package docker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// diskDaemon is a Docker daemon on a local socket that answers info, and keeps
// the host settings of each container it is asked to create.
type diskDaemon struct {
	info     *system.Info // nil: info fails
	infoHits int
	created  []container.HostConfig
	commits  int
	tcp      bool
}

func (d *diskDaemon) runtime(t *testing.T) *DockerRuntime {
	t.Helper()
	dir, err := os.MkdirTemp("", "d") // t.TempDir is too long for a socket on macOS
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	network, addr, host := "unix", sock, "unix://"+sock
	if d.tcp {
		network, addr = "tcp", "127.0.0.1:0"
	}
	l, err := net.Listen(network, addr)
	require.NoError(t, err)
	if d.tcp {
		host = "tcp://" + l.Addr().String()
	}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // #nosec G112 -- test server
		switch {
		case strings.HasSuffix(r.URL.Path, "/info"):
			d.infoHits++
			if d.info == nil {
				http.Error(w, "{}", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(d.info)
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			var req struct{ HostConfig container.HostConfig }
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			d.created = append(d.created, req.HostConfig)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"Id":"c"}`)
		case strings.HasSuffix(r.URL.Path, "/commit"):
			d.commits++
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"Id":"i"}`)
		default:
			http.NotFound(w, r)
		}
	})}}
	srv.Start()
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost(host), client.WithVersion("1.48"))
	require.NoError(t, err)
	return &DockerRuntime{cli: cli, logger: slog.Default(), networkID: "n", networkMode: runtime.NetworkModeInternal}
}

// localInfo is the answer of a Docker that runs on this machine.
func localInfo(t *testing.T) *system.Info {
	t.Helper()
	host, err := os.Hostname()
	require.NoError(t, err)
	return &system.Info{LoggingDriver: "json-file", Name: host, DockerRootDir: t.TempDir(), OperatingSystem: "Ubuntu"}
}

func setFreeDisk(t *testing.T, free uint64) {
	t.Helper()
	old := freeDisk
	freeDisk = func(string) (uint64, error) { return free, nil }
	t.Cleanup(func() { freeDisk = old })
}

var box = runtime.SandboxConfig{Image: "x"}

func TestCreate_CapsTheContainerLog(t *testing.T) {
	setFreeDisk(t, minFreeDisk)
	for driver, want := range map[string]container.LogConfig{
		"json-file": {Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "2"}},
		"local":     {},
		"journald":  {},
		"":          {},
	} {
		t.Run("driver "+driver, func(t *testing.T) {
			d := &diskDaemon{info: localInfo(t)}
			d.info.LoggingDriver = driver
			rt := d.runtime(t)
			require.NoError(t, rt.Create(context.Background(), "a", box))
			require.NoError(t, rt.Create(context.Background(), "b", box))
			require.Len(t, d.created, 2)
			require.Equal(t, want, d.created[1].LogConfig)
			require.Equal(t, 1, d.infoHits, "Docker is asked once")
		})
	}
}

// Without an answer a container is still created, and the next one asks again.
func TestCreate_WithoutDockerInfo(t *testing.T) {
	d := &diskDaemon{}
	rt := d.runtime(t)
	require.NoError(t, rt.Create(context.Background(), "a", box))
	require.Empty(t, d.created[0].LogConfig.Type)

	d.info = localInfo(t)
	require.NoError(t, rt.Create(context.Background(), "b", box))
	require.Equal(t, "json-file", d.created[1].LogConfig.Type)
}

func TestNearlyFullDisk_RefusesNewContainersAndSnapshots(t *testing.T) {
	setFreeDisk(t, minFreeDisk-1)
	d := &diskDaemon{info: localInfo(t)}
	rt := d.runtime(t)
	require.ErrorIs(t, rt.Create(context.Background(), "a", box), runtime.ErrDiskFull)
	_, err := rt.Snapshot(context.Background(), "a", "s")
	require.ErrorIs(t, err, runtime.ErrDiskFull)
	require.Empty(t, d.created)
	require.Zero(t, d.commits)

	// Space came back: the disk is looked at each time, not once.
	setFreeDisk(t, minFreeDisk)
	require.NoError(t, rt.Create(context.Background(), "a", box))
}

// The disk of this machine says nothing about a Docker that runs elsewhere.
func TestNearlyFullDisk_IgnoredWhenDockerIsElsewhere(t *testing.T) {
	setFreeDisk(t, 0)
	for name, change := range map[string]func(*diskDaemon){
		"another host":   func(d *diskDaemon) { d.info.Name = "elsewhere" },
		"Docker Desktop": func(d *diskDaemon) { d.info.OperatingSystem = "Docker Desktop" },
		"over tcp":       func(d *diskDaemon) { d.tcp = true },
	} {
		t.Run(name, func(t *testing.T) {
			d := &diskDaemon{info: localInfo(t)}
			change(d)
			require.NoError(t, d.runtime(t).Create(context.Background(), "a", box))
		})
	}
}

func TestFreeDisk(t *testing.T) {
	free, err := freeDisk(t.TempDir())
	require.NoError(t, err)
	require.NotZero(t, free)
	_, err = freeDisk("/does/not/exist")
	require.Error(t, err)
}
