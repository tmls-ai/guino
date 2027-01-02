//go:build integration

package integration

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/docker"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

// The next start names a container that was made and never saved, which is what
// a Guino that ends in the middle of a create leaves behind.
func TestIntegration_AForgottenContainerIsNamed(t *testing.T) {
	ctx := context.Background()
	rt, err := docker.New()
	require.NoError(t, err)
	const id = "forgotten-by-a-test"
	require.NoError(t, rt.Create(ctx, id, runtime.SandboxConfig{Image: "alpine:latest", Cmd: []string{"sleep", "60"}}))
	t.Cleanup(func() { _ = rt.Remove(ctx, id) })

	st, err := store.NewBoltStore(t.TempDir() + "/test.db")
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	var log bytes.Buffer
	eng := engine.NewEngine(rt, st, config.SandboxConfig{}, config.S3Config{}, config.DefaultConfig().Resource,
		netpolicy.Policy{}, slog.New(slog.NewTextHandler(&log, nil)))
	eng.Shutdown(ctx)
	assert.Contains(t, log.String(), docker.ContainerName(id))
	_, err = rt.Info(ctx, id)
	assert.NoError(t, err, "it is only named")
}

// A sandbox leaves no volume behind when its image declares one.
func TestIntegration_NoUnnamedVolumeStays(t *testing.T) {
	ctx := context.Background()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	require.NoError(t, err)
	t.Cleanup(func() { cli.Close() })
	base, err := cli.ContainerCreate(ctx, &container.Config{Image: "alpine:latest"}, nil, nil, nil, "")
	require.NoError(t, err)
	const ref = "guino-test/declares-a-volume:latest"
	_, err = cli.ContainerCommit(ctx, base.ID, container.CommitOptions{Reference: ref, Changes: []string{"VOLUME /data"}})
	require.NoError(t, cli.ContainerRemove(ctx, base.ID, container.RemoveOptions{Force: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = cli.ImageRemove(ctx, ref, image.RemoveOptions{Force: true}) })

	eng := newIntegrationEngine(t)
	sb, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{Image: ref, Cmd: []string{"sleep", "60"}})
	require.NoError(t, err)
	info, err := cli.ContainerInspect(ctx, docker.ContainerName(sb.ID))
	require.NoError(t, err)
	require.Len(t, info.Mounts, 1)
	volume := info.Mounts[0].Name
	_, err = cli.VolumeInspect(ctx, volume)
	require.NoError(t, err)

	require.NoError(t, eng.DestroySandbox(ctx, sb.ID))
	_, err = cli.VolumeInspect(ctx, volume)
	assert.True(t, cerrdefs.IsNotFound(err), "the volume is still there: %v", err)
}
