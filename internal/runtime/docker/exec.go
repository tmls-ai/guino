package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/tmls-ai/guino/internal/runtime"
)

// maxExecOutput bounds what Exec keeps of a command's output, both streams
// together.
const maxExecOutput = 16 << 20

const (
	// inspectTimeout bounds the question how a command has ended.
	inspectTimeout = time.Minute
	// lateInspectTimeout is the same after the command's own timeout, when the
	// caller should have an answer already.
	lateInspectTimeout = 10 * time.Second
	// drainTimeout is how long the last output of a command that has ended may
	// take. Docker closes the output about two seconds after the end, even when
	// a process left behind holds it open.
	drainTimeout = 5 * time.Second
)

// cutNote is the last line of stderr when the end of the output is missing
// because it did not arrive in time.
const cutNote = "\n[guino: the end of the output is missing]\n"

// Exec runs a command synchronously inside the container and returns the
// result with at most maxExecOutput bytes of output; more is dropped while the
// command runs on, and the result says so. When the timeout passes first it
// returns the output so far and runtime.ErrExecTimeout. The process then keeps
// running in the container, because Docker has no call to end it.
func (r *DockerRuntime) Exec(ctx context.Context, id string, opts runtime.ExecOpts) (*runtime.ExecResult, error) {
	out, err := r.exec(ctx, id, opts, maxExecOutput)
	if out == nil {
		return nil, err
	}
	res := &runtime.ExecResult{
		ExitCode:  out.exitCode,
		Stdout:    out.stdout.String(),
		Stderr:    out.stderr.String(),
		Truncated: out.truncated || out.cut,
	}
	if out.cut {
		res.Stderr += cutNote
	}
	if out.truncated {
		// Also in the output, for a caller that does not know the field.
		res.Stderr += fmt.Sprintf("\n[guino: output cut at %d MiB]\n", maxExecOutput>>20)
	}
	return res, err
}

// execOutput collects the output of one command up to a shared limit.
type execOutput struct {
	stdout, stderr bytes.Buffer
	left           int
	truncated      bool // over the limit
	cut            bool // the end did not arrive in time
	exitCode       int
}

// cappedWriter drops what is over the limit instead of failing, so the command
// can run to its end and its exit code is known.
type cappedWriter struct {
	out *execOutput
	buf *bytes.Buffer
}

func (w cappedWriter) Write(p []byte) (int, error) {
	keep := min(len(p), w.out.left)
	w.out.left -= keep
	w.out.truncated = w.out.truncated || keep < len(p)
	w.buf.Write(p[:keep])
	return len(p), nil
}

// exec is Exec with the caller's own limit, and the output as bytes. It
// returns what was read so far next to an error.
func (r *DockerRuntime) exec(ctx context.Context, id string, opts runtime.ExecOpts, maxOutput int) (*execOutput, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, opts.Timeout, runtime.ErrExecTimeout)
		defer cancel()
	}

	var env []string
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}

	execCfg := container.ExecOptions{
		Cmd:          opts.Cmd,
		Env:          env,
		WorkingDir:   opts.WorkDir,
		AttachStdout: true,
		AttachStderr: true,
		AttachStdin:  opts.Stdin != nil,
	}

	containerName := r.containerName(id)

	execResp, err := r.cli.ContainerExecCreate(ctx, containerName, execCfg)
	if err != nil {
		return nil, fmt.Errorf("creating exec in %s: %w", id, orCause(ctx, execCreateError(err)))
	}

	attachResp, err := r.cli.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("attaching to exec in %s: %w", id, orCause(ctx, err))
	}
	defer attachResp.Close()

	if opts.Stdin != nil {
		go func() {
			// A copy cut short must not look like the end of the input: closing
			// only the write side would let the command finish on a partial
			// stdin and exit 0. Closing the whole connection fails the read below.
			if _, err := io.Copy(attachResp.Conn, opts.Stdin); err != nil {
				attachResp.Close()
				return
			}
			_ = attachResp.CloseWrite()
		}()
	}

	out := &execOutput{left: maxOutput}
	read := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(cappedWriter{out, &out.stdout}, cappedWriter{out, &out.stderr}, attachResp.Reader)
		read <- err
	}()
	code, cut, err := r.finishExec(ctx, execResp.ID, read, attachResp.Close)
	out.exitCode, out.cut = code, cut
	if err != nil {
		return out, fmt.Errorf("exec in %s: %w", id, err)
	}
	return out, nil
}

// finishExec waits until the output of a command has been read, which read
// reports, and returns its exit code. The context does not reach the attached
// connection, so closeConn ends the read when ctx is done. The read has always
// ended when finishExec returns.
//
// When the command's own timeout passes, Docker is asked first and the
// connection closed after: a command that has ended has its result, and closing
// first could lose its last output or make Docker report a running command as
// failed. cut says that the end of the output did not arrive.
func (r *DockerRuntime) finishExec(ctx context.Context, execID string, read <-chan error, closeConn func()) (code int, cut bool, err error) {
	select {
	case err := <-read:
		if err != nil {
			return 0, false, fmt.Errorf("reading output: %w", orCause(ctx, err))
		}
		info, err := r.inspectExec(ctx, execID, inspectTimeout)
		if err != nil {
			return 0, false, fmt.Errorf("inspecting: %w", err)
		}
		return info.ExitCode, false, nil
	case <-ctx.Done():
	}

	if errors.Is(context.Cause(ctx), runtime.ErrExecTimeout) {
		info, err := r.inspectExec(ctx, execID, lateInspectTimeout)
		// Without a process and an exit code it has not started yet.
		if err == nil && !info.Running && (info.Pid != 0 || info.ExitCode != 0) {
			select {
			case err := <-read:
				return info.ExitCode, err != nil, nil
			case <-time.After(drainTimeout):
				closeConn()
				<-read //nolint:errcheck // only waits for the reader to end
				return info.ExitCode, true, nil
			}
		}
	}
	closeConn()
	<-read //nolint:errcheck // only waits for the reader to end
	return 0, false, context.Cause(ctx)
}

// inspectExec asks Docker about a command, also after ctx has ended.
func (r *DockerRuntime) inspectExec(ctx context.Context, execID string, timeout time.Duration) (container.ExecInspect, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return r.cli.ContainerExecInspect(ctx, execID)
}

// orCause is the reason ctx ended, when it has: runtime.ErrExecTimeout for an
// exec's own timeout, the caller's reason otherwise. Else it is err.
func orCause(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

// dockerExecStream implements runtime.ExecStream.
type dockerExecStream struct {
	ch     chan runtime.ExecStreamMessage
	done   chan struct{}
	closer io.Closer
	cancel context.CancelFunc
	once   sync.Once
	pipes  []io.Closer // pipe readers to close on Close()
}

func (s *dockerExecStream) Recv() (runtime.ExecStreamMessage, error) {
	select {
	case msg, ok := <-s.ch:
		if !ok {
			return runtime.ExecStreamMessage{}, io.EOF
		}
		return msg, nil
	case <-s.done:
		return runtime.ExecStreamMessage{}, io.EOF
	}
}

func (s *dockerExecStream) Close() error {
	s.once.Do(func() {
		close(s.done)
		for _, p := range s.pipes {
			_ = p.Close()
		}
		if s.cancel != nil {
			s.cancel()
		}
	})
	if s.closer != nil {
		return s.closer.Close()
	}
	return nil
}

// pump sends what r delivers until it ends or the stream is closed. A character
// whose bytes arrive in two reads is sent whole: each message becomes JSON text,
// which would replace both halves.
func (s *dockerExecStream) pump(kind string, r io.Reader) {
	buf, held := make([]byte, 4096), 0
	for {
		n, err := r.Read(buf[held:])
		n += held
		end := n
		if err == nil {
			end = wholeRunes(buf[:n])
		}
		if end > 0 {
			select {
			case s.ch <- runtime.ExecStreamMessage{Type: kind, Data: string(buf[:end])}:
			case <-s.done:
				return
			}
		}
		if err != nil {
			return
		}
		held = copy(buf, buf[end:n])
	}
}

// wholeRunes is the length of b without a character cut off at its end.
func wholeRunes(b []byte) int {
	for i := len(b) - 1; i >= 0 && i > len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return i
			}
			break
		}
	}
	return len(b)
}

// ExecStream runs a command inside the container and returns a streaming interface.
func (r *DockerRuntime) ExecStream(ctx context.Context, id string, opts runtime.ExecOpts) (runtime.ExecStream, error) {
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		ctx, cancel = context.WithTimeoutCause(ctx, opts.Timeout, runtime.ErrExecTimeout)
	}
	// NOTE: cancel is stored in the stream and called on stream.Close(),
	// not deferred here, so the context lives as long as the stream.

	var env []string
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}

	execCfg := container.ExecOptions{
		Cmd:          opts.Cmd,
		Env:          env,
		WorkingDir:   opts.WorkDir,
		AttachStdout: true,
		AttachStderr: true,
	}

	containerName := r.containerName(id)

	execResp, err := r.cli.ContainerExecCreate(ctx, containerName, execCfg)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("creating exec stream in %s: %w", id, execCreateError(err))
	}

	attachResp, err := r.cli.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, fmt.Errorf("attaching exec stream in %s: %w", id, err)
	}

	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()

	stream := &dockerExecStream{
		ch:     make(chan runtime.ExecStreamMessage, 64),
		done:   make(chan struct{}),
		closer: attachResp.Conn,
		cancel: cancel,
		pipes:  []io.Closer{stdoutR, stderrR},
	}

	go func() {
		defer close(stream.ch)

		read := make(chan error, 1)
		go func() {
			_, err := stdcopy.StdCopy(stdoutW, stderrW, attachResp.Reader)
			read <- err
			_ = stdoutW.Close()
			_ = stderrW.Close()
		}()

		var wg sync.WaitGroup
		wg.Add(2)

		go func() { defer wg.Done(); stream.pump("stdout", stdoutR) }()
		go func() { defer wg.Done(); stream.pump("stderr", stderrR) }()

		code, cut, err := r.finishExec(ctx, execResp.ID, read, attachResp.Close)
		wg.Wait()

		select {
		case <-stream.done:
			return
		default:
		}

		last := runtime.ExecStreamMessage{Type: "exit"}
		if cut {
			select {
			case stream.ch <- runtime.ExecStreamMessage{Type: "stderr", Data: cutNote}:
			case <-stream.done:
				return
			}
		}
		if err != nil {
			last = runtime.ExecStreamMessage{Type: "error", Data: "execution failed"}
			if errors.Is(err, runtime.ErrExecTimeout) {
				last.Data = runtime.ErrExecTimeout.Error()
			} else {
				r.logger.Warn("exec stream failed", "id", id, "error", err)
			}
		} else {
			last.Data = strconv.Itoa(code)
		}
		select {
		case stream.ch <- last:
		case <-stream.done:
		}
	}()

	return stream, nil
}

// execCreateError marks an exec refused because the container is not running,
// so the engine can tell it from a failure of the command itself.
func execCreateError(err error) error {
	if cerrdefs.IsConflict(err) {
		return fmt.Errorf("%w: %w", runtime.ErrContainerNotRunning, err)
	}
	return err
}
