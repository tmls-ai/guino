//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
)

// TestIntegration_KeptSandbox stops a kept sandbox, lets a command start it
// again, and then loses its container.
func TestIntegration_KeptSandbox(t *testing.T) {
	eng := newIntegrationEngine(t)
	ctx := context.Background()
	sb, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{Keep: true, Name: "kept", WritableRootfs: true})
	require.NoError(t, err)
	sh := func(script string) (*runtime.ExecResult, error) {
		return eng.Exec(ctx, sb.ID, runtime.ExecOpts{Cmd: []string{"sh", "-c", script}})
	}

	res, err := sh("echo here > /opt/file")
	require.NoError(t, err)
	require.Zero(t, res.ExitCode, res.Stderr)
	require.NoError(t, eng.StopSandbox(ctx, sb.ID))
	// Root can also end a process of another user.
	res, err = sh("cat /opt/file && { su nobody -s /bin/sh -c 'exec sleep 60' & sleep 1; pkill -u nobody sleep; }")
	require.NoError(t, err)
	assert.Zero(t, res.ExitCode, res.Stderr)
	assert.Contains(t, res.Stdout, "here")

	out, err := migrationDocker("rm", "-f", "den-"+sb.ID)
	require.NoError(t, err, "%s", out)
	_, err = sh("true")
	require.ErrorIs(t, err, engine.ErrContainerMissing)
	got, err := eng.GetSandbox(sb.ID)
	require.NoError(t, err)
	assert.Equal(t, runtime.StatusMissing, got.GetStatus())
	require.NoError(t, eng.DestroySandbox(ctx, sb.ID))
}
