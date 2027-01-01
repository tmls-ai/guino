//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// TestIntegration_SnapshotRestoreKeepsSettings reads the restored container
// from Docker itself: network, limits, mounts and expiry are the original's.
func TestIntegration_SnapshotRestoreKeepsSettings(t *testing.T) {
	eng := newIntegrationEngine(t)
	ctx := context.Background()

	orig, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{
		NetworkMode:    runtime.NetworkModeNone,
		Memory:         64 << 20,
		CPU:            500_000_000,
		PidLimit:       32,
		Timeout:        2 * time.Minute,
		WritableRootfs: true,
	})
	require.NoError(t, err)
	res, err := eng.Exec(ctx, orig.ID, runtime.ExecOpts{Cmd: []string{"sh", "-c", "echo kept > /marker"}})
	require.NoError(t, err)
	require.Zero(t, res.ExitCode, res.Stderr)

	snap, err := eng.Snapshot(ctx, orig.ID, "settings")
	require.NoError(t, err)
	sb, err := eng.RestoreSnapshot(ctx, snap.ID)
	if err != nil {
		_ = eng.DeleteSnapshot(ctx, snap.ID)
	}
	require.NoError(t, err)
	t.Cleanup(func() {
		// Docker keeps an image while a container runs from it.
		assert.NoError(t, eng.DestroySandbox(context.Background(), sb.ID))
		assert.NoError(t, eng.DeleteSnapshot(context.Background(), snap.ID))
	})

	res, err = eng.Exec(ctx, sb.ID, runtime.ExecOpts{Cmd: []string{"sh", "-c", "cat /marker; ls /sys/class/net"}})
	require.NoError(t, err)
	assert.Contains(t, res.Stdout, "kept")
	assert.NotContains(t, res.Stdout, "eth0")

	out, err := migrationDocker("inspect", "den-"+sb.ID)
	require.NoError(t, err, "%s", out)
	var got []struct {
		HostConfig struct {
			NetworkMode      string
			Memory, NanoCpus int64
			PidsLimit        int64
			ReadonlyRootfs   bool
			Tmpfs            map[string]string
		}
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got, 1)
	hc := got[0].HostConfig
	assert.Equal(t, "none", hc.NetworkMode)
	assert.Equal(t, int64(64<<20), hc.Memory)
	assert.Equal(t, int64(500_000_000), hc.NanoCpus)
	assert.Equal(t, int64(32), hc.PidsLimit)
	assert.False(t, hc.ReadonlyRootfs)
	assert.Contains(t, hc.Tmpfs, "/tmp")
	assert.Equal(t, 2*time.Minute, sb.Timeout)
	assert.False(t, sb.Expiry().IsZero())
}
