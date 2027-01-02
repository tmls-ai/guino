package docker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

func created(t *testing.T, creates chan string) (cfg container.ExecOptions) {
	t.Helper()
	select {
	case body := <-creates:
		require.NoError(t, json.Unmarshal([]byte(body), &cfg))
	case <-time.After(3 * time.Second):
		t.Fatal("no exec was created")
	}
	return cfg
}

// killedBy checks that the second exec ends what the first one marked.
func killedBy(t *testing.T, creates chan string) {
	t.Helper()
	command, kill := created(t, creates), created(t, creates)
	require.Len(t, command.Env, 1)
	marker, ok := strings.CutPrefix(command.Env[0], killMarker+"=")
	require.True(t, ok)
	require.GreaterOrEqual(t, len(marker), 26)
	require.Equal(t, []string{"sh", "-c", killScript, "sh", marker}, kill.Cmd)
	require.Empty(t, kill.Env, "the script must not find itself")
}

// The script runs only in a sandbox, see the integration test. Here its text is
// held to what makes it safe and honest.
func TestKillScript_Text(t *testing.T) {
	require.Contains(t, killScript, `grep -l "GUINO_EXEC_ID=$1" /proc/[0-9]*/environ`)
	require.Contains(t, killScript, "command -v grep >/dev/null || exit 1")
	require.Equal(t, 1, strings.Count(killScript, "kill -9"))
}

func TestExec_KillOnTimeout(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{"ended\n": true, "": false} {
		t.Run(map[bool]string{true: "ended", false: "failed"}[want], func(t *testing.T) {
			t.Parallel()
			f := fakeExec{hold: 3 * time.Second, stillRunning: true, creates: make(chan string, 4), killOutput: name}
			res, err := f.runtime(t).Exec(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX, Timeout: time.Second, KillOnTimeout: true})
			require.ErrorIs(t, err, runtime.ErrExecTimeout)
			require.Equal(t, &want, res.Killed)
			killedBy(t, f.creates)
		})
	}
}

// Docker may answer before it has started the command: nothing is found then, and
// the command would run on. One that hides from the search is not reported as ended.
func TestExec_KilledOnlyWhenDockerSawTheEnd(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		f    fakeExec
		want bool
	}{
		"not started yet": {fakeExec{notStarted: true, killsMissed: 2}, true},
		"never found":     {fakeExec{stillRunning: true, killsMissed: 1000}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c.f.hold, c.f.killOutput = 15*time.Second, "ended\n"
			start := time.Now()
			res, err := c.f.runtime(t).Exec(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX, Timeout: time.Second, KillOnTimeout: true})
			require.ErrorIs(t, err, runtime.ErrExecTimeout)
			require.Equal(t, &c.want, res.Killed)
			require.Less(t, time.Since(start), 9*time.Second)
		})
	}
}

func TestExec_KillOnlyWhenAskedAndOutOfTime(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		f    fakeExec
		kill bool
	}{
		"ended in time": {fakeExec{}, true},
		"not asked":     {fakeExec{hold: 3 * time.Second, stillRunning: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c.f.creates = make(chan string, 4)
			res, _ := c.f.runtime(t).Exec(context.Background(), "a", runtime.ExecOpts{Cmd: cmdX, Timeout: time.Second, KillOnTimeout: c.kill})
			require.Nil(t, res.Killed)
			require.Equal(t, c.kill, len(created(t, c.f.creates).Env) == 1)
			require.Empty(t, c.f.creates, "a second exec")
		})
	}
}

func TestExec_KillWhenTheCallerLeaves(t *testing.T) {
	t.Parallel()
	f := fakeExec{hold: 3 * time.Second, stillRunning: true, creates: make(chan string, 4), killOutput: "ended\n"}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(time.Second, cancel)
	_, err := f.runtime(t).Exec(ctx, "a", runtime.ExecOpts{Cmd: cmdX, KillOnTimeout: true})
	require.ErrorIs(t, err, context.Canceled)
	killedBy(t, f.creates)
}

func TestExecStream_Kill(t *testing.T) {
	t.Parallel()
	opts := runtime.ExecOpts{Cmd: cmdX, Timeout: time.Second, KillOnTimeout: true}
	f := fakeExec{hold: 3 * time.Second, stillRunning: true, creates: make(chan string, 4), killOutput: "ended\n"}
	st, err := f.runtime(t).ExecStream(context.Background(), "a", opts)
	require.NoError(t, err)
	_, err = st.Recv()
	require.NoError(t, err)
	last, err := st.Recv()
	require.NoError(t, err)
	yes := true
	require.Equal(t, runtime.ExecStreamMessage{Type: "error", Data: runtime.TimeoutMessage(&yes), Killed: &yes}, last)
	_ = st.Close()
	killedBy(t, f.creates)

	// A caller that closes the stream, also one without a timeout.
	opts.Timeout = 0
	f.creates = make(chan string, 4)
	st, err = f.runtime(t).ExecStream(context.Background(), "a", opts)
	require.NoError(t, err)
	_, err = st.Recv()
	require.NoError(t, err)
	_ = st.Close()
	killedBy(t, f.creates)
}
