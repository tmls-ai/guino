package docker

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"golang.org/x/sys/unix"

	"github.com/tmls-ai/guino/internal/runtime"
)

// Docker keeps what a container's main process prints in a file on the host,
// by default without a limit. Two files of 10 MB are enough to debug with.
const (
	logDriver   = "json-file"
	logMaxSize  = "10m"
	logMaxFiles = "2"
)

// minFreeDisk is what must be free on Docker's disk for a new container or
// snapshot. It is checked before the work and reserves nothing.
const minFreeDisk = 1 << 30

// infoTimeout keeps a Docker that is slow to describe itself from holding up a
// create.
const infoTimeout = 5 * time.Second

// hostDisk is what Docker says once about logs and its data folder.
type hostDisk struct {
	logs container.LogConfig // zero: leave the daemon's own setting
	root string              // Docker's data folder, empty when it is not known to be on this machine
}

// disk asks Docker on the first call and keeps the answer. After an error it
// asks again on the next call.
func (r *DockerRuntime) disk(ctx context.Context) hostDisk {
	if d := r.diskInfo.Load(); d != nil {
		return *d
	}
	ctx, cancel := context.WithTimeout(ctx, infoTimeout)
	defer cancel()
	info, err := r.SystemInfo(ctx)
	if err != nil {
		r.logger.Warn("docker info failed: no log limit set, free disk space not checked", "error", err)
		return hostDisk{}
	}

	var d hostDisk
	switch info.LoggingDriver {
	case logDriver:
		// Our size wins over a max-size of the daemon, which Docker does not
		// report; its other log options still apply.
		d.logs = container.LogConfig{Type: logDriver, Config: map[string]string{"max-size": logMaxSize, "max-file": logMaxFiles}}
	case "":
		r.logger.Warn("docker reports no log driver: container logs have no limit from Guino")
	}

	// A local socket and an existing folder do not prove that Docker runs here:
	// the socket may be forwarded, or lead into a virtual machine.
	host, _ := os.Hostname()
	if strings.HasPrefix(r.DaemonHost(), "unix://") && info.Name == host && !strings.Contains(info.OperatingSystem, "Docker Desktop") {
		if _, err := freeDisk(info.DockerRootDir); err == nil {
			d.root = info.DockerRootDir
		}
	}
	if d.root == "" {
		r.logger.Warn("Docker's data folder is not visible on this machine: free disk space is not checked", "folder", info.DockerRootDir)
	}
	r.diskInfo.Store(&d)
	return d
}

// DiskStatus reports what a create would find: Docker's data folder (empty when
// it is not visible on this machine), whether Guino caps the size of container
// logs, and runtime.ErrDiskFull when the disk is nearly full.
func (r *DockerRuntime) DiskStatus(ctx context.Context) (root string, logsCapped bool, err error) {
	d := r.disk(ctx)
	return d.root, d.logs.Type != "", d.checkFreeDisk()
}

// checkFreeDisk returns runtime.ErrDiskFull when Docker's disk is nearly full.
// A disk it cannot read is not a reason to refuse.
func (d hostDisk) checkFreeDisk() error {
	if d.root == "" {
		return nil
	}
	if free, err := freeDisk(d.root); err == nil && free < minFreeDisk {
		return fmt.Errorf("%w: %d MB free, %d MB needed", runtime.ErrDiskFull, free>>20, minFreeDisk>>20)
	}
	return nil
}

// freeDisk is the space an ordinary user may still use on the disk of path. A
// variable, so a test can fill the disk.
var freeDisk = func(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil // #nosec G115 -- a block size is positive
}
