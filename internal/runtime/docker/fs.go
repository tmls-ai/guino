package docker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/tmls-ai/guino/internal/runtime"
)

// From this exit code on, the command did not start or a signal ended it, for
// example for want of memory. That says nothing about the file.
const notRun = 126

// catError classifies a failed `cat` or `head`. It says "No such file or directory" for a
// missing path and something else for an unreadable one; only the first is a
// 404, and it is the common case by far.
func catError(path, id, stderr string) error {
	if strings.Contains(stderr, "No such file or directory") {
		return fmt.Errorf("%s in %s: %w", path, id, runtime.ErrFileNotFound)
	}
	if strings.Contains(stderr, "Is a directory") {
		return fmt.Errorf("%s in %s: %w", path, id, runtime.ErrIsDirectory)
	}
	return fmt.Errorf("reading file %s in %s: %w: %s", path, id, runtime.ErrUnreadable, stderr)
}

// lsError is catError for a failed `ls`: a missing directory is a 404 too.
func lsError(path, id, stderr string) error {
	if strings.Contains(stderr, "No such file or directory") {
		return fmt.Errorf("%s in %s: %w", path, id, runtime.ErrFileNotFound)
	}
	return fmt.Errorf("listing dir %s in %s: %w: %s", path, id, runtime.ErrUnreadable, stderr)
}

// ReadFile reads a file of at most maxReadFileSize from the container.
// Uses exec instead of CopyFromContainer because the latter fails with read-only rootfs.
// head and not cat: a path that never ends, such as a link to /dev/zero, then
// ends inside the container too.
func (r *DockerRuntime) ReadFile(ctx context.Context, id string, path string) ([]byte, error) {
	out, err := r.exec(ctx, id, runtime.ExecOpts{
		Cmd:     readFileCmd(path),
		Timeout: fileTimeout,
	}, maxReadFileSize+1)
	if err != nil {
		return nil, fmt.Errorf("reading file %s in %s: %w", path, id, err)
	}
	if out.exitCode != 0 {
		if out.exitCode >= notRun {
			return nil, fmt.Errorf("reading file %s in %s: exit %d: %s", path, id, out.exitCode, out.stderr.String())
		}
		return nil, catError(path, id, out.stderr.String())
	}
	if out.cut {
		return nil, fmt.Errorf("reading file %s in %s: the end did not arrive in time", path, id)
	}
	if out.truncated || out.stdout.Len() > maxReadFileSize {
		return nil, fmt.Errorf("%w: file too large: more than %d bytes", runtime.ErrUnreadable, maxReadFileSize)
	}

	return out.stdout.Bytes(), nil
}

// readFileCmd prints the file. It names a directory itself: BusyBox head only
// says "Input/output error" for one.
func readFileCmd(path string) []string {
	return []string{"sh", "-c", `if [ -d "$1" ]; then echo "Is a directory" >&2; exit 1; fi; exec head -c "$2" "$1"`,
		"sh", path, strconv.Itoa(maxReadFileSize + 1)}
}

// WriteFile writes a file to the container using exec-based approach.
// Uses exec instead of CopyToContainer because the latter fails with
// read-only rootfs. Exec works through the container's mount namespace and
// handles tmpfs correctly. The content goes in on stdin: carried in the
// command line it hit the argument size limit, so files of a few MB failed.
// The path is the script's "$1", so no shell ever parses it.
//
// A caller that leaves does not stop it: the connection's end looks like the
// end of the input to cat, so the old content would be replaced by a part of
// the new one.
func (r *DockerRuntime) WriteFile(ctx context.Context, id string, path string, content []byte) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fileTimeout)
	defer cancel()
	dir := filepath.Dir(path)

	// Ensure parent directory exists
	mkdirResult, err := r.Exec(ctx, id, runtime.ExecOpts{
		Cmd: []string{"mkdir", "-p", dir},
	})
	if err != nil {
		return fmt.Errorf("creating dir for %s in %s: %w", path, id, err)
	}
	if mkdirResult.ExitCode != 0 {
		return fmt.Errorf("creating dir for %s in %s: %s", path, id, mkdirResult.Stderr)
	}

	result, err := r.Exec(ctx, id, runtime.ExecOpts{
		Cmd:   writeFileCmd(path),
		Stdin: bytes.NewReader(content),
	})
	if err != nil {
		return fmt.Errorf("writing file %s in %s: %w", path, id, err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("writing file %s in %s: exit %d: %s", path, id, result.ExitCode, result.Stderr)
	}
	return nil
}

// writeFileCmd copies stdin to path. The path is an argument, never script text.
func writeFileCmd(path string) []string {
	return []string{"sh", "-c", `cat > "$1"`, "sh", path}
}

// listDirCmd lists path. The slash makes ls follow a link to a directory, such
// as /bin on most images, instead of listing the link.
// Both GNU coreutils and BusyBox support --full-time. The equivalent GNU-only
// --time-style flag breaks file listing and S3 cleanup on Alpine.
func listDirCmd(path string) []string {
	return []string{"sh", "-c", `if [ -d "$1" ]; then set -- "${1%/}/"; fi; exec ls -la --full-time "$1"`, "sh", path}
}

// ListDir lists the contents of a directory in the container.
func (r *DockerRuntime) ListDir(ctx context.Context, id string, path string) ([]runtime.FileInfo, error) {
	out, err := r.exec(ctx, id, runtime.ExecOpts{
		Cmd:     listDirCmd(path),
		Timeout: fileTimeout,
	}, maxListOutput)
	if err != nil {
		return nil, fmt.Errorf("listing dir %s in %s: %w", path, id, err)
	}
	if out.exitCode != 0 {
		if out.exitCode >= notRun {
			return nil, fmt.Errorf("listing dir %s in %s: exit %d: %s", path, id, out.exitCode, out.stderr.String())
		}
		return nil, lsError(path, id, out.stderr.String())
	}

	if out.truncated || out.cut {
		return nil, fmt.Errorf("listing dir %s in %s: the list is too long or did not arrive in time", path, id)
	}

	return parseLsOutput(out.stdout.String(), path), nil
}

// Stat returns metadata for a single file or directory in the container.
// Used to back a stat/get-file-info API; failure (non-zero exit) means the
// path does not exist, which the handler maps to 404.
func (r *DockerRuntime) Stat(ctx context.Context, id string, path string) (*runtime.FileInfo, error) {
	result, err := r.Exec(ctx, id, runtime.ExecOpts{
		Cmd: []string{"stat", "-c", "%A|%s|%Y|%F", path},
	})
	if err != nil {
		return nil, fmt.Errorf("stat %s in %s: %w", path, id, err)
	}
	if strings.Contains(result.Stderr, "No such file or directory") {
		return nil, fmt.Errorf("%s in %s: %w", path, id, runtime.ErrFileNotFound)
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("stat %s in %s: %s", path, id, strings.TrimSpace(result.Stderr))
	}
	return parseStatOutput(result.Stdout, path)
}

func parseStatOutput(output, path string) (*runtime.FileInfo, error) {
	line := strings.TrimSpace(output)
	parts := strings.SplitN(line, "|", 4)
	if len(parts) < 4 {
		return nil, fmt.Errorf("unexpected stat output: %q", line)
	}

	var size int64
	_, _ = fmt.Sscanf(parts[1], "%d", &size)
	var epoch int64
	_, _ = fmt.Sscanf(parts[2], "%d", &epoch)

	return &runtime.FileInfo{
		Name:    filepath.Base(path),
		Path:    path,
		Size:    size,
		Mode:    parts[0],
		ModTime: time.Unix(epoch, 0).UTC(),
		IsDir:   strings.Contains(parts[3], "directory"),
	}, nil
}

// MkDir creates a directory in the container.
func (r *DockerRuntime) MkDir(ctx context.Context, id string, path string) error {
	result, err := r.Exec(ctx, id, runtime.ExecOpts{
		Cmd: []string{"mkdir", "-p", path},
	})
	if err != nil {
		return fmt.Errorf("mkdir %s in %s: %w", path, id, err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("mkdir %s in %s: %s", path, id, result.Stderr)
	}
	return nil
}

// RemoveFile removes a file or directory from the container.
func (r *DockerRuntime) RemoveFile(ctx context.Context, id string, path string) error {
	result, err := r.Exec(ctx, id, runtime.ExecOpts{
		Cmd: []string{"rm", "-rf", path},
	})
	if err != nil {
		return fmt.Errorf("remove %s in %s: %w", path, id, err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("remove %s in %s: %s", path, id, result.Stderr)
	}
	return nil
}

const maxReadFileSize = 100 * 1024 * 1024 // 100MB

// maxListOutput bounds the listing of one directory, about a million entries.
const maxListOutput = 100 << 20

// fileTimeout ends a file call that hangs, such as a read of a pipe nobody
// writes to.
const fileTimeout = 5 * time.Minute

// lsLine is one entry of ls -la --full-time: mode, links, owner, group, size (two
// numbers for a device), time, and one space before the name, which may itself
// hold any number of spaces.
var lsLine = regexp.MustCompile(`^(\S+)\s+\S+\s+\S+\s+\S+\s+(?:\d+,\s*)?(\d+)\s+(\S+ \S+ \S+) (.+)$`)

func parseLsOutput(output string, basePath string) []runtime.FileInfo {
	files := []runtime.FileInfo{} // an empty directory is [] in JSON, not null
	for line := range strings.SplitSeq(output, "\n") {
		m := lsLine.FindStringSubmatch(line)
		if m == nil || m[4] == "." || m[4] == ".." {
			continue
		}
		mode, name := m[1], m[4]
		if strings.HasPrefix(mode, "l") {
			name, _, _ = strings.Cut(name, " -> ")
		}
		path := filepath.Join(basePath, name)
		if strings.HasPrefix(name, "/") { // basePath is a file: ls prints it in full
			name, path = filepath.Base(name), name
		}
		size, _ := strconv.ParseInt(m[2], 10, 64)
		// The layout also accepts the fraction that GNU prints.
		modTime, _ := time.Parse("2006-01-02 15:04:05 -0700", m[3])

		files = append(files, runtime.FileInfo{
			Name:    name,
			Path:    path,
			Size:    size,
			Mode:    mode,
			ModTime: modTime.UTC(),
			IsDir:   strings.HasPrefix(mode, "d"),
		})
	}
	return files
}

// CopyFrom returns path as a tar stream through Docker's copy-from-container.
// Unlike ReadFile it needs no running process, so it reads a stopped container.
// Under gVisor this sees the sandbox's writes only when runsc runs with
// --overlay2=none; the default in-memory overlay keeps them inside the sandbox.
func (r *DockerRuntime) CopyFrom(ctx context.Context, id string, path string) (io.ReadCloser, error) {
	rc, _, err := r.cli.CopyFromContainer(ctx, r.containerName(id), path)
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil, fmt.Errorf("%s in %s: %w", path, id, runtime.ErrFileNotFound)
		}
		return nil, fmt.Errorf("copying %s from %s: %w", path, id, err)
	}
	return rc, nil
}

// CopyTo extracts a tar stream into dir through Docker's copy-to-container. It
// works on a created container that has not started yet.
func (r *DockerRuntime) CopyTo(ctx context.Context, id string, dir string, content io.Reader) error {
	if err := r.cli.CopyToContainer(ctx, r.containerName(id), dir, content, container.CopyToContainerOptions{}); err != nil {
		return fmt.Errorf("copying into %s:%s: %w", id, dir, err)
	}
	return nil
}
