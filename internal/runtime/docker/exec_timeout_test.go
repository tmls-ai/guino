package docker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// fakeExec is a Docker daemon whose every exec prints "first", then mib MiB of
// zeros, and keeps the connection open for hold.
type fakeExec struct {
	mib          int
	hold         time.Duration
	exit         int
	tail         string        // printed after hold
	stillRunning bool          // what inspect says
	notStarted   bool          // inspect knows no process and no exit code yet
	inspectTakes time.Duration // how long it takes to say it
	stdin        *atomic.Int64 // counts the input of an exec that has one, read slowly
	creates      chan string   // gets the body of every exec create
	killOutput   string        // what the exec that ends a command prints
	killsMissed  int32         // so many of them leave the command as it is
}

func (f fakeExec) runtime(t *testing.T) *DockerRuntime {
	t.Helper()
	var kills atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body) // unread input would reset the connection on close
		switch {
		case strings.HasSuffix(r.URL.Path, "/start"):
			c, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			_, _ = io.WriteString(c, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			if strings.Contains(r.URL.Path, "/exec/with-stdin/") {
				buf := make([]byte, 64<<10)
				for {
					n, err := rw.Read(buf)
					f.stdin.Add(int64(n))
					if err != nil {
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
			out := stdcopy.NewStdWriter(c, stdcopy.Stdout)
			if strings.Contains(r.URL.Path, "/exec/kill/") {
				kills.Add(1)
				_, _ = io.WriteString(out, f.killOutput)
				return
			}
			_, _ = io.WriteString(out, "first\n")
			chunk := make([]byte, 1<<20)
			for range f.mib {
				_, _ = out.Write(chunk)
			}
			time.Sleep(f.hold)
			_, _ = io.WriteString(out, f.tail)
		case strings.HasSuffix(r.URL.Path, "/json"):
			time.Sleep(f.inspectTakes)
			answer := map[string]any{"ExitCode": f.exit, "Running": f.stillRunning, "Pid": 42}
			if f.notStarted {
				answer = map[string]any{"ExitCode": nil, "Running": false, "Pid": 0}
			}
			if kills.Load() > f.killsMissed {
				answer = map[string]any{"ExitCode": 137, "Running": false, "Pid": 42}
			}
			_ = json.NewEncoder(w).Encode(answer)
		default:
			id := "x"
			if strings.Contains(string(body), `"AttachStdin":true`) {
				id = "with-stdin"
			}
			if strings.Contains(string(body), "echo ended") {
				id = "kill"
			}
			if f.creates != nil {
				f.creates <- string(body)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id})
		}
	}))
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.48"))
	require.NoError(t, err)
	return &DockerRuntime{cli: cli, logger: slog.Default()}
}

var cmdX = []string{"x"}

func TestExec_TimeoutEndsTheWait(t *testing.T) {
	t.Parallel()
	rt := fakeExec{hold: 6 * time.Second, stillRunning: true}.runtime(t)
	start := time.Now()
	res, err := rt.Exec(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX, Timeout: time.Second})
	require.Less(t, time.Since(start), 5*time.Second)
	require.ErrorIs(t, err, runtime.ErrExecTimeout)
	require.NotNil(t, res)
	require.Equal(t, "first\n", res.Stdout)
}

func TestExec_CallerThatLeavesEndsTheWait(t *testing.T) {
	t.Parallel()
	rt := fakeExec{hold: 6 * time.Second, stillRunning: true}.runtime(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(time.Second, cancel)
	start := time.Now()
	_, err := rt.Exec(ctx, "a", runtime.ExecOpts{Cmd: cmdX, Timeout: time.Minute})
	require.Less(t, time.Since(start), 5*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, runtime.ErrExecTimeout)
}

// A command that ended in time has its result, with the output that is still on
// its way.
func TestExec_EndedInTimeIsNotATimeout(t *testing.T) {
	t.Parallel()
	for name, f := range map[string]fakeExec{
		"slow inspect": {exit: 7, tail: "last\n", inspectTakes: 1500 * time.Millisecond},
		"late output":  {exit: 7, tail: "last\n", hold: 2 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res, err := f.runtime(t).Exec(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX, Timeout: time.Second})
			require.NoError(t, err)
			require.Equal(t, &runtime.ExecResult{ExitCode: 7, Stdout: "first\nlast\n"}, res)
		})
	}
}

// When the end of the output never comes, the result says that it is missing,
// and a file or a listing is an error.
func TestExec_MissingEndOfOutputIsSaid(t *testing.T) {
	t.Parallel()
	f := fakeExec{exit: 7, hold: 12 * time.Second}
	res, err := f.runtime(t).Exec(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX, Timeout: time.Second})
	require.NoError(t, err)
	require.Equal(t, &runtime.ExecResult{ExitCode: 7, Stdout: "first\n", Stderr: cutNote, Truncated: true}, res)
}

func TestExec_NotStartedIsATimeout(t *testing.T) {
	t.Parallel()
	_, err := fakeExec{notStarted: true, hold: 6 * time.Second}.runtime(t).
		Exec(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX, Timeout: time.Second})
	require.ErrorIs(t, err, runtime.ErrExecTimeout)
}

func TestExec_OutputIsCutAndExitCodeKept(t *testing.T) {
	t.Parallel()
	res, err := fakeExec{mib: 64, exit: 7}.runtime(t).Exec(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX})
	require.NoError(t, err)
	require.Len(t, res.Stdout, maxExecOutput)
	require.True(t, res.Truncated)
	require.Contains(t, res.Stderr, "output cut at 16 MiB")
	require.Equal(t, 7, res.ExitCode)
}

// A file read has a larger limit than a command, and fails over it instead of
// returning a part of the file.
func TestReadFile_HasItsOwnLimit(t *testing.T) {
	data, err := fakeExec{mib: 20}.runtime(t).ReadFile(context.Background(), "a", "/f")
	require.NoError(t, err)
	require.Len(t, data, 20<<20+len("first\n"))

	_, err = fakeExec{mib: 100}.runtime(t).ReadFile(context.Background(), "a", "/f")
	require.ErrorContains(t, err, "file too large")
}

func TestListDir_FailsOnCutOutput(t *testing.T) {
	_, err := fakeExec{mib: 101}.runtime(t).ListDir(context.Background(), "a", "/d")
	require.ErrorContains(t, err, "too long")
}

// A caller that leaves during a write must not leave a part of the file: the
// container cannot tell a cut connection from the end of the content.
func TestWriteFile_FinishesWhenTheCallerLeaves(t *testing.T) {
	var got atomic.Int64
	rt := fakeExec{stdin: &got}.runtime(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	require.NoError(t, rt.WriteFile(ctx, "a", "/f", make([]byte, 30<<20)))
	require.EqualValues(t, 30<<20, got.Load())
}

func streamTypes(t *testing.T, f fakeExec, timeout time.Duration) (msgs []runtime.ExecStreamMessage) {
	t.Helper()
	start := time.Now()
	st, err := f.runtime(t).ExecStream(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX, Timeout: timeout})
	require.NoError(t, err)
	defer func() { _ = st.Close() }()
	for {
		m, err := st.Recv()
		if err != nil {
			require.Less(t, time.Since(start), 5*time.Second)
			return msgs
		}
		msgs = append(msgs, m)
	}
}

func TestExecStream_SaysHowTheCommandEnded(t *testing.T) {
	t.Parallel()
	first := runtime.ExecStreamMessage{Type: "stdout", Data: "first\n"}
	require.Equal(t, []runtime.ExecStreamMessage{first, {Type: "error", Data: runtime.ErrExecTimeout.Error()}},
		streamTypes(t, fakeExec{hold: 6 * time.Second, stillRunning: true}, time.Second))
	require.Equal(t, []runtime.ExecStreamMessage{first, {Type: "exit", Data: "7"}},
		streamTypes(t, fakeExec{exit: 7, inspectTakes: 1500 * time.Millisecond}, time.Second))
}

// A stream that its caller closes leaves nothing behind that waits.
func TestExecStream_CloseEndsTheGoroutine(t *testing.T) {
	t.Parallel()
	st, err := fakeExec{mib: 1, hold: 6 * time.Second}.runtime(t).ExecStream(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX})
	require.NoError(t, err)
	require.NoError(t, st.Close())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for range st.(*dockerExecStream).ch { //nolint:revive // drain until the sender closes it
		}
	}()
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("the stream's goroutine is still waiting")
	}
}

// A character whose bytes arrive in two reads stays one character, whatever its
// length, and bytes that are no text still arrive.
func TestExecStream_KeepsCharactersWhole(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"a" + strings.Repeat("é", 5000), strings.Repeat("a€😀", 3000), "\xff\xfe\xe2\x82"} {
		s := &dockerExecStream{ch: make(chan runtime.ExecStreamMessage, 1000), done: make(chan struct{})}
		s.pump("stdout", iotest.HalfReader(strings.NewReader(want)))
		close(s.ch)
		var got strings.Builder
		for m := range s.ch {
			require.True(t, utf8.ValidString(m.Data) || !utf8.ValidString(want), "a cut character")
			got.WriteString(m.Data)
		}
		require.Equal(t, want, got.String())
	}
}

// The same through ExecStream itself, which has to send its output by way of pump.
func TestExecStream_SendsWholeCharacters(t *testing.T) {
	t.Parallel()
	want := "a" + strings.Repeat("é", 5000)
	var got strings.Builder
	for _, m := range streamTypes(t, fakeExec{tail: want}, 4*time.Second) {
		require.True(t, utf8.ValidString(m.Data), "a cut character")
		if m.Type == "stdout" {
			got.WriteString(m.Data)
		}
	}
	require.Equal(t, "first\n"+want, got.String())
}
