//go:build integration

package integration

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
)

const defaultImage = "guino/default:latest"

// newDefaultImageSandbox makes a sandbox of the image built from images/default.
// CI builds it, so only a machine without it skips.
func newDefaultImageSandbox(t *testing.T, eng *engine.Engine) *engine.Sandbox {
	t.Helper()
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{Image: defaultImage})
	if errors.Is(err, runtime.ErrImageNotFound) && os.Getenv("CI") == "" {
		t.Skipf("%s is not here: run make docker-image", defaultImage)
	}
	require.NoError(t, err)
	return sb
}

func sh(t *testing.T, eng *engine.Engine, id, script string) *runtime.ExecResult {
	t.Helper()
	res, err := eng.Exec(context.Background(), id, runtime.ExecOpts{Cmd: []string{"sh", "-c", script}})
	require.NoError(t, err)
	return res
}

// More processes than the PID limit are orphaned and end. Unless PID 1 collects
// them, no new command can start.
func TestIntegration_OrphansDoNotUseUpThePidLimit(t *testing.T) {
	const orphan = `i=0; while [ $i -lt 300 ]; do (sleep 0 &) || exit 1; i=$((i+1)); done`
	check := func(t *testing.T, eng *engine.Engine, id string) {
		res := sh(t, eng, id, orphan)
		require.Equal(t, 0, res.ExitCode, res.Stderr)
		res = sh(t, eng, id, "echo still running")
		assert.Equal(t, "still running\n", res.Stdout, res.Stderr)
	}
	t.Run("default command", func(t *testing.T) {
		eng := newIntegrationEngine(t)
		check(t, eng, newDefaultImageSandbox(t, eng).ID)
	})
	t.Run("own command", func(t *testing.T) {
		eng := newIntegrationEngine(t)
		sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{Cmd: []string{"sleep", "600"}})
		require.NoError(t, err)
		check(t, eng, sb.ID)
	})
}

// With the default tmpfs settings a user other than root writes to the home.
func TestIntegration_NonRootUserWritesHome(t *testing.T) {
	eng := newIntegrationEngine(t)
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	res := sh(t, eng, sb.ID, `su nobody -s /bin/sh -c 'echo mine > /home/sandbox/f && cat /home/sandbox/f'`)
	assert.Equal(t, "mine\n", res.Stdout, res.Stderr)
}

// The default image has tmux, and its user works in its home in a session.
func TestIntegration_Sessions_DefaultImage(t *testing.T) {
	eng := newIntegrationEngine(t)
	sb := newDefaultImageSandbox(t, eng)
	ctx := context.Background()

	require.NoError(t, eng.CreateSession(ctx, sb.ID, "web"))
	require.NoError(t, eng.SessionExec(ctx, sb.ID, "web", "echo $((6*7)) > ~/f && echo answer=$(cat ~/f)"))
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		logs, err := eng.SessionLogs(ctx, sb.ID, "web", 50)
		assert.NoError(c, err)
		assert.Contains(c, logs, "answer=42")
	}, 10*time.Second, 200*time.Millisecond)

	require.NoError(t, eng.CreateSession(ctx, sb.ID, "other"))
	require.NoError(t, eng.DeleteSession(ctx, sb.ID, "web"))
	left, err := eng.ListSessions(ctx, sb.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"other"}, left)
	require.ErrorIs(t, eng.SessionExec(ctx, sb.ID, "web", "true"), engine.ErrSessionNotFound)
}

// With KillOnTimeout a command out of time is gone together with its children,
// without it what a command left running lives on, on BusyBox (Alpine) and in
// the default image.
func TestIntegration_KillOnTimeout(t *testing.T) {
	const count = `for f in /proc/[0-9]*/cmdline; do tr '\0' ' ' <$f; echo; done 2>/dev/null | grep -c '^sleep 100 '`
	for _, image := range []string{"", defaultImage} {
		t.Run("image "+image, func(t *testing.T) {
			eng := newIntegrationEngine(t)
			sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{Image: image, Cmd: []string{"sleep", "600"}})
			if errors.Is(err, runtime.ErrImageNotFound) && os.Getenv("CI") == "" {
				t.Skipf("%s is not here", image)
			}
			require.NoError(t, err)
			run := func(kill bool) *runtime.ExecResult {
				res, err := eng.Exec(context.Background(), sb.ID, runtime.ExecOpts{
					Cmd:           []string{"sh", "-c", "sleep 100 & sleep 100 & sleep 100"},
					Timeout:       2 * time.Second,
					KillOnTimeout: kill,
				})
				require.ErrorIs(t, err, runtime.ErrExecTimeout)
				return res
			}
			res := run(true)
			require.NotNil(t, res.Killed)
			assert.True(t, *res.Killed)
			assert.Equal(t, "0", strings.TrimSpace(sh(t, eng, sb.ID, count).Stdout))

			assert.Nil(t, run(false).Killed)
			assert.NotEqual(t, "0", strings.TrimSpace(sh(t, eng, sb.ID, count).Stdout))
		})
	}
}
