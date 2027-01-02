package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/docker"
	"github.com/tmls-ai/guino/internal/store"
)

// fakeDocker is the few API routes doctor reads, on a unix socket.
type fakeDocker struct {
	image     bool
	logDriver string
	runtimes  string
	writes    []string
}

func (f *fakeDocker) start(t *testing.T) {
	t.Helper()
	// A socket path has little room: not t.TempDir().
	dir, err := os.MkdirTemp("", "gd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	require.NoError(t, err)
	host, err := os.Hostname()
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			f.writes = append(f.writes, r.Method+" "+r.URL.Path)
		}
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = fmt.Fprintf(w, `{"ServerVersion":"28.1.0","OSType":"linux","OperatingSystem":"Ubuntu","Name":%q,"DockerRootDir":%q,"LoggingDriver":%q,"Runtimes":{%s}}`,
				host, dir, f.logDriver, f.runtimes)
		case strings.Contains(r.URL.Path, "/images/") && f.image:
			_, _ = fmt.Fprint(w, `{"Id":"sha256:1"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"message":"No such image"}`)
		}
	}))
	_ = srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "unix://"+l.Addr().String())
}

// doctor runs the checks in an empty directory and returns the output by check.
func doctor(t *testing.T, yaml string, disk diskStatus) (map[string]string, int) {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "guino.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(yaml), 0o600))
	if disk == nil {
		disk = realDiskStatus
	}
	var out bytes.Buffer
	n := runDoctor(context.Background(), cfg, &out, false, disk)
	lines := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		fields := strings.Fields(line)
		lines[fields[1]] = line
	}
	t.Log("\n" + out.String())
	return lines, n
}

func assertLine(t *testing.T, lines map[string]string, name, level, text string) {
	t.Helper()
	assert.True(t, strings.HasPrefix(lines[name], level+" "), "%s: want %s, got %q", name, level, lines[name])
	assert.Contains(t, lines[name], text)
}

func TestDoctorReady(t *testing.T) {
	t.Chdir(t.TempDir())
	f := &fakeDocker{image: true, logDriver: "json-file", runtimes: `"runsc":{}`}
	f.start(t)
	lines, n := doctor(t, "runtime:\n  oci_runtime: runsc\n  egress_profile: desktop\n", nil)
	assert.Zero(t, n)
	assertLine(t, lines, "docker", checkOK, "version 28.1.0")
	assertLine(t, lines, "image", checkOK, "guino/default:latest is present")
	assertLine(t, lines, "disk", checkOK, "enough free space")
	assertLine(t, lines, "logs", checkOK, "caps the size")
	assertLine(t, lines, "network", checkOK, "mode none, listen 127.0.0.1:8080")
	assertLine(t, lines, "runtime", checkOK, "runsc")
	assertLine(t, lines, "store", checkOK, "den.db")
	assert.Empty(t, f.writes, "doctor must only read from Docker")
	left, err := os.ReadDir(".")
	require.NoError(t, err)
	assert.Empty(t, left, "doctor must create no file")
}

func TestDoctorNotReady(t *testing.T) {
	t.Chdir(t.TempDir())
	(&fakeDocker{logDriver: "syslog"}).start(t)
	full := func(context.Context, *docker.DockerRuntime) (string, bool, error) {
		return "/data", false, fmt.Errorf("%w: 3 MB free", runtime.ErrDiskFull)
	}
	require.NoError(t, os.WriteFile("bad.db", []byte(strings.Repeat("x", 9000)), 0o600))
	lines, n := doctor(t, "runtime:\n  default_network_mode: bridge\n  oci_runtime: runsc\n  egress_profile: desktop\nstore:\n  path: bad.db\n", full)
	assert.Equal(t, 4, n)
	assertLine(t, lines, "image", checkWarning, "docker build -t guino/default:latest images/default/")
	assertLine(t, lines, "disk", checkProblem, "3 MB free")
	assertLine(t, lines, "logs", checkWarning, "syslog")
	assertLine(t, lines, "network", checkProblem, "allow_unsafe_bridge")
	assertLine(t, lines, "runtime", checkProblem, "no runtime runsc")
	assertLine(t, lines, "store", checkProblem, "bad.db")
}

func TestDoctorOtherImage(t *testing.T) {
	t.Chdir(t.TempDir())
	(&fakeDocker{logDriver: "local"}).start(t)
	lines, _ := doctor(t, "sandbox:\n  default_image: ubuntu:24.04\n", nil)
	assertLine(t, lines, "image", checkWarning, "Next: docker pull ubuntu:24.04")
	assertLine(t, lines, "logs", checkOK, "local")
	assert.NotContains(t, lines, "runtime", "gVisor is checked only when configured")
}

func TestDoctorWithoutDocker(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	st, err := store.NewBoltStore("den.db")
	require.NoError(t, err)
	defer func() { _ = st.Close() }()
	lines, n := doctor(t, "", nil)
	assert.Equal(t, 1, n)
	assertLine(t, lines, "docker", checkProblem, "Next: start Docker")
	for _, name := range []string{"image", "disk", "logs", "network"} {
		assertLine(t, lines, name, checkWarning, "Docker does not answer")
	}
	assertLine(t, lines, "store", checkWarning, "open in another guino")
}

func TestDoctorSocketPermission(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may use any socket")
	}
	t.Chdir(t.TempDir())
	(&fakeDocker{}).start(t)
	require.NoError(t, os.Chmod(strings.TrimPrefix(os.Getenv("DOCKER_HOST"), "unix://"), 0))
	lines, n := doctor(t, "", nil)
	assert.Equal(t, 1, n)
	assertLine(t, lines, "docker", checkProblem, "docker group")
}

func TestDoctorBadConfig(t *testing.T) {
	lines, n := doctor(t, "server:\n  port: -1\n", nil)
	assert.Equal(t, 1, n)
	assertLine(t, lines, "config", checkProblem, "invalid server port")
}

func TestDoctorExitCode(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	cmd := doctorCmd()
	cmd.SetArgs(nil)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	assert.ErrorContains(t, cmd.Execute(), "problems found: 1")

	(&fakeDocker{logDriver: "json-file"}).start(t)
	assert.NoError(t, cmd.Execute(), "warnings alone exit 0")
}
