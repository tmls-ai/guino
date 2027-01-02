package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
)

// hookRuntime is the mock with calls a test can fail or act in.
type hookRuntime struct {
	*enginetest.MockRuntime
	onCreate   func()
	createErr  error
	onSnapshot func()
	listing    []runtime.FileInfo
	listErr    error
	subErr     error // listing any folder below the sync path
	readErr    error
	statErr    error
	info       *runtime.SandboxInfo
}

func (f *hookRuntime) Create(ctx context.Context, id string, cfg runtime.SandboxConfig) error {
	if f.onCreate != nil {
		f.onCreate()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.MockRuntime.Create(ctx, id, cfg); err != nil {
		return err
	}
	return f.createErr
}

func (f *hookRuntime) ListDir(_ context.Context, _, path string) ([]runtime.FileInfo, error) {
	if f.subErr != nil {
		if path == "/home/sandbox" {
			return []runtime.FileInfo{{Name: "sub", Path: path + "/sub", IsDir: true}}, nil
		}
		return nil, f.subErr
	}
	return f.listing, f.listErr
}

func (f *hookRuntime) ReadFile(ctx context.Context, id, path string) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.MockRuntime.ReadFile(ctx, id, path)
}

func (f *hookRuntime) Stat(ctx context.Context, id, path string) (*runtime.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	return f.MockRuntime.Stat(ctx, id, path)
}

func (f *hookRuntime) Info(ctx context.Context, id string) (*runtime.SandboxInfo, error) {
	if f.info != nil {
		return f.info, nil
	}
	return f.MockRuntime.Info(ctx, id)
}

func (f *hookRuntime) Snapshot(ctx context.Context, id, name string) (*runtime.SnapshotInfo, error) {
	if f.onSnapshot != nil {
		f.onSnapshot()
	}
	return f.MockRuntime.Snapshot(ctx, id, name)
}

// newHookEngine is an engine on env's S3 and store with rt as its runtime.
func newHookEngine(t *testing.T, env *stateEnv) (*Engine, *hookRuntime) {
	t.Helper()
	rt := &hookRuntime{MockRuntime: env.mock}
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
	eng, _ := newHookEngine(t, env)
	sb, err := eng.CreateSandbox(context.Background(), hooksConfig())
	require.NoError(t, err)
	env.mock.RemoveFn = func(ctx context.Context, _ string) error { return ctx.Err() }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, eng.DestroySandbox(ctx, sb.ID))
	assert.Empty(t, eng.ListSandboxes())
}

// Docker may have made the container although the create failed.
func TestCreate_FailedCreateLeavesNoContainer(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, rt := newHookEngine(t, env)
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

// Docker finishes a create whose caller left, so Guino waits for it and removes
// the container.
func TestCreate_CallerThatLeavesLeavesNoContainer(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, rt := newHookEngine(t, env)
	ctx, cancel := context.WithCancel(context.Background())
	rt.onCreate = cancel

	_, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, env.mock.Created, 1, "the create went through")
	for id := range env.mock.Created {
		assert.True(t, env.mock.Removed[id])
	}
}

// A create let in just before the shutdown is destroyed like the others.
func TestShutdown_WaitsForACreateUnderWay(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, rt := newHookEngine(t, env)
	entered, shutdown := make(chan struct{}), make(chan struct{})
	rt.onCreate = func() {
		close(entered)
		for draining := false; !draining; time.Sleep(time.Millisecond) {
			eng.mu.Lock()
			draining = eng.draining
			eng.mu.Unlock()
		}
		time.Sleep(50 * time.Millisecond)
	}
	go func() {
		<-entered
		eng.Shutdown(context.Background())
		close(shutdown)
	}()

	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	<-shutdown
	assert.True(t, env.mock.Removed[sb.ID])
}

// The reaper takes a sandbox off the list before its container is gone. The
// process must not end in between.
func TestShutdown_WaitsForTheReaper(t *testing.T) {
	eng, mock := newTestEngine(t)
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	removing := make(chan struct{})
	mock.RemoveFn = func(context.Context, string) error {
		close(removing)
		time.Sleep(50 * time.Millisecond)
		return nil
	}
	expire(sb)
	eng.reapExpired()
	<-removing

	eng.Shutdown(context.Background())
	assert.True(t, mock.Removed[sb.ID])
}

// A cleanup that hangs does not hold the shutdown.
func TestWaitForReaper_HasALimit(t *testing.T) {
	eng, _ := newTestEngine(t)
	eng.reapSem <- struct{}{}
	defer func() { <-eng.reapSem }()

	start := time.Now()
	eng.waitForReaper(20 * time.Millisecond)
	assert.Less(t, time.Since(start), time.Second)
}

// The commit of a large sandbox can take longer than its idle time has left.
func TestSnapshot_KeepsTheSandboxFromTheReaper(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, rt := newHookEngine(t, env)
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

// The sync path may be a single file. It keeps its name in the bucket: a key that
// ends in a slash would not come back.
func TestS3HookCleanup_SyncPathIsAFile(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, rt := newHookEngine(t, env)
	rt.listing = []runtime.FileInfo{{Name: "a.txt", Path: "/home/sandbox/a.txt", Size: 7}}
	cfg := hooksConfig()
	cfg.Storage.S3.Prefix, cfg.Storage.S3.SyncPath = "p", "/home/sandbox/a.txt"
	sb, err := eng.CreateSandbox(context.Background(), cfg)
	require.NoError(t, err)

	require.NoError(t, eng.DestroySandbox(context.Background(), sb.ID))
	env.s3.set(func(f *fakeS3) {
		assert.Contains(t, f.objects, "machines/p/a.txt")
		assert.NotContains(t, f.objects, "machines/p/")
	})
}

// A stop uploads before it stops, and does not stop when S3 refuses a file.
func TestStop_UploadsFirst(t *testing.T) {
	env := newStateEnv(t, 1)
	eng, rt := newHookEngine(t, env)
	ctx := context.Background()
	sb, err := eng.CreateSandbox(ctx, hooksConfig())
	require.NoError(t, err)
	rt.listing = []runtime.FileInfo{{Path: "/home/sandbox/a.txt"}}

	env.s3.set(func(f *fakeS3) { f.putStatus = 403 })
	require.ErrorIs(t, eng.StopSandbox(ctx, sb.ID), ErrNotUploaded)
	assert.False(t, env.mock.Stopped[sb.ID])

	env.s3.set(func(f *fakeS3) { f.putStatus = 0 })
	env.mock.StopFn = func(string) error {
		_, uploaded := env.s3.object("machines/a.txt")
		assert.True(t, uploaded, "stopped before the upload")
		return nil
	}
	require.NoError(t, eng.StopSandbox(ctx, sb.ID))
	assert.True(t, env.mock.Stopped[sb.ID])
}

// What the upload could not do decides whether the stop goes on.
func TestStop_WhenAnUploadFails(t *testing.T) {
	changing := fmt.Errorf("ls: %w", runtime.ErrFileNotFound)
	for name, c := range map[string]struct {
		listErr, readErr, statErr error
		subErr                    error
		info                      runtime.SandboxInfo
		mode                      string
		refused                   bool
	}{
		"a read that ran out of time":   {readErr: context.DeadlineExceeded, refused: true},
		"a file nobody may read":        {readErr: runtime.ErrUnreadable},
		"a file that went away":         {readErr: runtime.ErrFileNotFound},
		"a pipe is not read":            {readErr: context.DeadlineExceeded, mode: "prw-r--r--"},
		"a folder that keeps changing":  {listErr: changing, refused: true},
		"a changing folder in it":       {subErr: changing, refused: true},
		"a folder in it that went":      {subErr: changing, statErr: runtime.ErrFileNotFound},
		"no folder":                     {listErr: changing, statErr: runtime.ErrFileNotFound},
		"a program that ended":          {listErr: runtime.ErrContainerNotRunning, info: runtime.SandboxInfo{Status: runtime.StatusStopped}},
		"a container paused by someone": {listErr: runtime.ErrContainerNotRunning, info: runtime.SandboxInfo{Status: runtime.StatusStopped, Paused: true}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			env := newStateEnv(t, 1)
			eng, rt := newHookEngine(t, env)
			sb, err := eng.CreateSandbox(context.Background(), hooksConfig())
			require.NoError(t, err)
			rt.listing = []runtime.FileInfo{{Path: "/home/sandbox/a", Mode: c.mode}}
			rt.listErr, rt.readErr, rt.statErr, rt.subErr = c.listErr, c.readErr, c.statErr, c.subErr
			if c.info.Status != "" {
				rt.info = &c.info
			}
			err = eng.StopSandbox(context.Background(), sb.ID)
			if c.refused {
				require.ErrorIs(t, err, ErrNotUploaded)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, !c.refused, env.mock.Stopped[sb.ID])
		})
	}
}
