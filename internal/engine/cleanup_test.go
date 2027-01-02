package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
)

// fileRuntime is the mock with files that a test can see and break by path.
type fileRuntime struct {
	*enginetest.MockRuntime
	dirs       map[string]bool
	failWrites map[string]bool
	removed    []string
	createErr  error
	onSnapshot func()
}

func (f *fileRuntime) Create(ctx context.Context, id string, cfg runtime.SandboxConfig) error {
	if err := f.MockRuntime.Create(ctx, id, cfg); err != nil {
		return err
	}
	return f.createErr
}

func (f *fileRuntime) WriteFile(_ context.Context, _, path string, _ []byte) error {
	if f.failWrites[path] {
		return errors.New("no space left on device")
	}
	return nil
}

func (f *fileRuntime) Stat(_ context.Context, _, path string) (*runtime.FileInfo, error) {
	return &runtime.FileInfo{Path: path, IsDir: f.dirs[path]}, nil
}

func (f *fileRuntime) RemoveFile(_ context.Context, _, path string) error {
	f.removed = append(f.removed, path)
	return nil
}

func (f *fileRuntime) Snapshot(ctx context.Context, id, name string) (*runtime.SnapshotInfo, error) {
	if f.onSnapshot != nil {
		f.onSnapshot()
	}
	return f.MockRuntime.Snapshot(ctx, id, name)
}

// newFileEngine is an engine on env's S3 and store with rt as its runtime.
func newFileEngine(t *testing.T, env *stateEnv) (*Engine, *fileRuntime) {
	t.Helper()
	rt := &fileRuntime{MockRuntime: env.mock}
	eng := NewEngine(rt, env.store, config.SandboxConfig{
		DefaultImage: "test:latest", DefaultTimeout: 10 * time.Minute, MaxSandboxes: 1, AllowS3: true,
	}, env.eng.s3Config, config.DefaultConfig().Resource, netpolicy.Policy{}, env.eng.logger)
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	return eng, rt
}

func hooksConfig() runtime.SandboxConfig {
	return runtime.SandboxConfig{Storage: &runtime.StorageConfig{
		S3: &runtime.S3SyncConfig{Mode: runtime.S3SyncModeHooks, Bucket: "machines"},
	}}
}

// The upload of a delete has its own time and may outlive the caller's.
func TestDestroy_RemovesAfterAnUploadLongerThanTheCall(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, _ := newFileEngine(t, env)
	sb, err := eng.CreateSandbox(context.Background(), hooksConfig())
	require.NoError(t, err)
	env.mock.RemoveFn = func(ctx context.Context, _ string) error { return ctx.Err() }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, eng.DestroySandbox(ctx, sb.ID))
	assert.Empty(t, eng.ListSandboxes())
}

// A partly written download must not go back over the whole object in S3.
func TestS3HookInit_RemovesAPartlyWrittenFile(t *testing.T) {
	env := newStateEnv(t, 1)
	env.s3.set(func(f *fakeS3) {
		f.objects["machines/big.bin"] = []byte("whole")
		f.objects["machines/folder"] = []byte("a file named like a directory")
		f.objects["machines/good.txt"] = []byte("good")
	})
	eng, rt := newFileEngine(t, env)
	rt.failWrites = map[string]bool{"/home/sandbox/big.bin": true, "/home/sandbox/folder": true}
	rt.dirs = map[string]bool{"/home/sandbox/folder": true}

	_, err := eng.CreateSandbox(context.Background(), hooksConfig())
	require.NoError(t, err)
	assert.Equal(t, []string{"/home/sandbox/big.bin"}, rt.removed)
}

// Docker may have made the container although the create failed.
func TestCreate_FailedCreateLeavesNoContainer(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, rt := newFileEngine(t, env)
	rt.createErr = context.Canceled

	_, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, env.mock.Created, 1)
	for id := range env.mock.Created {
		assert.True(t, env.mock.Removed[id])
	}

	// A remove that fails as well, with Docker away, must not cost the slot.
	env.mock.RemoveFn = func(context.Context, string) error { return errors.New("docker is away") }
	_, err = eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.ErrorIs(t, err, context.Canceled)
	rt.createErr, env.mock.RemoveFn = nil, nil
	_, err = eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
}

// The commit of a large sandbox can take longer than its idle time has left.
func TestSnapshot_KeepsTheSandboxFromTheReaper(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, rt := newFileEngine(t, env)
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	rt.onSnapshot = func() {
		expire(sb)
		reapNow(eng)
	}

	_, err = eng.Snapshot(context.Background(), sb.ID, "s")
	require.NoError(t, err)
	_, err = eng.GetSandbox(sb.ID)
	require.NoError(t, err)
	assert.False(t, sb.IsExpired(), "a snapshot is activity")
}

// The API answers a little longer than the engine runs.
func TestShutdown_RefusesNewSandboxes(t *testing.T) {
	eng, mock := newTestEngine(t)
	eng.Shutdown(context.Background())
	_, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.ErrorIs(t, err, ErrDraining)
	assert.Empty(t, mock.Created)
}
