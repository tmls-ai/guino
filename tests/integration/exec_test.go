//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// TestIntegration_ExecIsBounded covers what only a real daemon shows: a command
// that never ends returns at its timeout, output that never ends is cut, and a
// file that never ends is refused and its reader is gone.
func TestIntegration_ExecIsBounded(t *testing.T) {
	eng := newIntegrationEngine(t)
	ctx := context.Background()
	sb, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{NetworkMode: runtime.NetworkModeNone})
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.DestroySandbox(context.Background(), sb.ID) })

	start := time.Now()
	res, err := eng.Exec(ctx, sb.ID, runtime.ExecOpts{
		Cmd: []string{"sh", "-c", "echo first; sleep 30"}, Timeout: 2 * time.Second})
	require.ErrorIs(t, err, runtime.ErrExecTimeout)
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.Equal(t, "first\n", res.Stdout)

	// A command that writes to both streams when its time is up is a timeout,
	// not a command that failed.
	_, err = eng.Exec(ctx, sb.ID, runtime.ExecOpts{
		Cmd: []string{"timeout", "6", "sh", "-c", "yes & yes >&2"}, Timeout: 2 * time.Second})
	require.ErrorIs(t, err, runtime.ErrExecTimeout)

	// A command that has ended is not a timeout because of what it left behind.
	res, err = eng.Exec(ctx, sb.ID, runtime.ExecOpts{
		Cmd: []string{"sh", "-c", "sleep 20 & echo started; exit 4"}, Timeout: time.Second})
	require.NoError(t, err)
	assert.Equal(t, 4, res.ExitCode)
	assert.Equal(t, "started\n", res.Stdout)

	res, err = eng.Exec(ctx, sb.ID, runtime.ExecOpts{
		Cmd: []string{"sh", "-c", "head -c 20000000 /dev/zero; exit 3"}})
	require.NoError(t, err)
	assert.Equal(t, 3, res.ExitCode)
	assert.Len(t, res.Stdout, 16<<20)
	assert.True(t, res.Truncated)

	res, err = eng.Exec(ctx, sb.ID, runtime.ExecOpts{Cmd: []string{"ln", "-s", "/dev/zero", "/tmp/endless"}})
	require.NoError(t, err)
	require.Zero(t, res.ExitCode, res.Stderr)
	_, err = eng.ReadFile(ctx, sb.ID, "/tmp/endless")
	require.ErrorContains(t, err, "file too large")
	res, err = eng.Exec(ctx, sb.ID, runtime.ExecOpts{Cmd: []string{"ps"}})
	require.NoError(t, err)
	assert.NotContains(t, res.Stdout, "/tmp/endless")
}
