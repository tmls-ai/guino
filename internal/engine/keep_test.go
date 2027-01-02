package engine

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

func keepConfig(name string) runtime.SandboxConfig {
	return runtime.SandboxConfig{Keep: true, Name: name}
}

func expire(sb *Sandbox) {
	sb.mu.Lock()
	sb.ExpiresAt = time.Now().Add(-time.Second)
	sb.mu.Unlock()
}

func reapNow(eng *Engine) {
	eng.reapExpired()
	eng.inflight.Wait()
}

// An idle kept sandbox is stopped once and stays; the next command starts it.
func TestKeep_IdleStopsAndCommandStarts(t *testing.T) {
	eng, mock := newTestEngine(t)
	ctx := context.Background()
	sb, err := eng.CreateSandbox(ctx, keepConfig("shop"))
	require.NoError(t, err)
	assert.Equal(t, keptIdleTimeout, sb.Timeout)

	stops := 0
	mock.StopFn = func(string) error { stops++; return nil }
	for range 3 {
		expire(sb)
		reapNow(eng)
	}
	assert.Equal(t, 1, stops)
	assert.Equal(t, runtime.StatusStopped, sb.GetStatus())
	assert.False(t, mock.Removed[sb.ID])

	mock.Exited[sb.ID] = true
	_, err = eng.Exec(ctx, sb.ID, runtime.ExecOpts{Cmd: []string{"true"}})
	require.NoError(t, err)
	assert.Equal(t, runtime.StatusRunning, sb.GetStatus())
	assert.True(t, sb.Expiry().After(time.Now()))

	// An explicit stop is undone by the next operation in the same way.
	require.NoError(t, eng.StopSandbox(ctx, sb.ID))
	require.NoError(t, eng.WriteFile(ctx, sb.ID, "/a", nil))
	assert.Equal(t, runtime.StatusRunning, sb.GetStatus())
}

// A start by hand gives a sandbox that was stopped for being idle its full idle
// time again.
func TestKeep_StartAfterIdleStop(t *testing.T) {
	eng, _ := newTestEngine(t)
	ctx := context.Background()
	sb, err := eng.CreateSandbox(ctx, keepConfig("shop"))
	require.NoError(t, err)
	expire(sb)
	reapNow(eng)
	require.Equal(t, runtime.StatusStopped, sb.GetStatus())
	require.NoError(t, eng.StartSandbox(ctx, sb.ID))
	reapNow(eng)
	assert.Equal(t, runtime.StatusRunning, sb.GetStatus())
}

// A file call holds the sandbox until it ends.
func TestKeep_FileCallHolds(t *testing.T) {
	eng, mock := newTestEngine(t)
	sb, err := eng.CreateSandbox(context.Background(), keepConfig("shop"))
	require.NoError(t, err)
	mock.FileFn = func(string) error {
		expire(sb)
		reapNow(eng)
		return nil
	}
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"read":   func() error { _, err := eng.ReadFile(ctx, sb.ID, "/a"); return err },
		"write":  func() error { return eng.WriteFile(ctx, sb.ID, "/a", nil) },
		"list":   func() error { _, err := eng.ListDir(ctx, sb.ID, "/"); return err },
		"stat":   func() error { _, err := eng.Stat(ctx, sb.ID, "/a"); return err },
		"mkdir":  func() error { return eng.MkDir(ctx, sb.ID, "/a") },
		"remove": func() error { return eng.RemoveFile(ctx, sb.ID, "/a") },
	} {
		require.NoError(t, call(), name)
		assert.Equal(t, runtime.StatusRunning, sb.GetStatus(), name)
	}
}

// A command that arrives while the idle stop runs waits for it, and then runs in
// the container that was started again.
func TestKeep_CommandDuringIdleStop(t *testing.T) {
	eng, mock := newTestEngine(t)
	sb, err := eng.CreateSandbox(context.Background(), keepConfig("race"))
	require.NoError(t, err)

	stopping, finish := make(chan struct{}), make(chan struct{})
	mock.StopFn = func(string) error { close(stopping); <-finish; return nil }
	var starts, execs atomic.Int32
	mock.StartFn = func(string) error { starts.Add(1); return nil }
	mock.ExecFn = func(context.Context, string, runtime.ExecOpts) (*runtime.ExecResult, error) {
		assert.EqualValues(t, 1, starts.Load(), "ran before the container was started again")
		execs.Add(1)
		return &runtime.ExecResult{}, nil
	}
	expire(sb)
	eng.reapExpired()
	<-stopping
	done := make(chan error, 1)
	go func() {
		_, err := eng.Exec(context.Background(), sb.ID, runtime.ExecOpts{Cmd: []string{"true"}})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, execs.Load(), "ran in a container about to be stopped")
	close(finish)
	require.NoError(t, <-done)
	assert.EqualValues(t, 1, execs.Load())
	mock.StopFn = nil
}

// The idle stop looks again under the lock: a command that began after the
// reaper picked the sandbox keeps it running.
func TestKeep_ClaimIdleRechecks(t *testing.T) {
	sb := &Sandbox{status: runtime.StatusRunning, Timeout: time.Minute, Config: keepConfig("a")}
	expire(sb)
	require.True(t, sb.due(time.Now()))
	release, err := sb.acquire()
	require.NoError(t, err)
	expire(sb) // it runs for longer than the idle time
	assert.False(t, sb.claimIdle(time.Now()))
	release()
	assert.False(t, sb.claimIdle(time.Now()), "its end counts as activity")
	expire(sb)
	assert.True(t, sb.claimIdle(time.Now()))
}

func TestKeep_NameIsUniqueAndFreedByDestroy(t *testing.T) {
	eng, mock := newTestEngine(t)
	ctx := context.Background()

	var made atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := eng.CreateSandbox(ctx, keepConfig("one")); err == nil {
				made.Add(1)
			} else {
				assert.ErrorIs(t, err, ErrNameTaken)
			}
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, made.Load())

	require.NoError(t, eng.DestroySandbox(ctx, eng.ListSandboxes()[0].ID))
	// A create that fails gives its name back.
	mock.StartFn = func(string) error { return errors.New("no start") }
	_, err := eng.CreateSandbox(ctx, keepConfig("one"))
	require.Error(t, err)
	mock.StartFn = nil
	_, err = eng.CreateSandbox(ctx, keepConfig("one"))
	require.NoError(t, err)
}

func TestKeep_InvalidSettings(t *testing.T) {
	eng, _ := newTestEngine(t)
	for name, cfg := range map[string]runtime.SandboxConfig{
		"name without keep": {Name: "a"},
		"keep without name": {Keep: true},
		"bad name":          keepConfig("../a"),
		"with S3 hooks": {Keep: true, Name: "a", Storage: &runtime.StorageConfig{
			S3: &runtime.S3SyncConfig{Mode: runtime.S3SyncModeHooks}}},
	} {
		_, err := eng.CreateSandbox(context.Background(), cfg)
		assert.ErrorIs(t, err, ErrInvalidKeep, name)
	}

	// An archived sandbox is removed, so state is refused where a server has it.
	cfg := stateCfg("p1/a")
	cfg.Keep, cfg.Name = true, "a"
	_, err := newStateEnv(t, 5).eng.CreateSandbox(context.Background(), cfg)
	assert.ErrorIs(t, err, ErrInvalidKeep)
}

// A kept sandbox that cannot be recorded is not left behind: the next start of
// Guino would not know it.
func TestKeep_UnsavedIsRemoved(t *testing.T) {
	bolt, err := store.NewBoltStore(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = bolt.Close() })
	st := &failingStore{Store: bolt}
	eng, mock := snapshotEngine(t, st, runtime.NetworkModeNone)

	st.saveSandbox = errors.New("disk full")
	_, err = eng.CreateSandbox(context.Background(), keepConfig("shop"))
	require.ErrorIs(t, err, st.saveSandbox)
	assert.Empty(t, eng.ListSandboxes())
	assert.Len(t, mock.Removed, 1)

	st.saveSandbox = nil
	_, err = eng.CreateSandbox(context.Background(), keepConfig("shop"))
	require.NoError(t, err, "its name is free again")
}

// A container removed behind Guino's back is reported, and only a destroy
// forgets the sandbox.
func TestKeep_MissingContainer(t *testing.T) {
	eng, mock := newTestEngine(t)
	ctx := context.Background()
	sb, err := eng.CreateSandbox(ctx, keepConfig("lost"))
	require.NoError(t, err)

	mock.InfoErr = runtime.ErrContainerNotFound
	mock.ExecFn = func(context.Context, string, runtime.ExecOpts) (*runtime.ExecResult, error) {
		return nil, errors.New("no such container")
	}
	_, err = eng.Exec(ctx, sb.ID, runtime.ExecOpts{Cmd: []string{"true"}})
	require.ErrorIs(t, err, ErrContainerMissing)
	assert.Equal(t, runtime.StatusMissing, sb.GetStatus())
	expire(sb)
	reapNow(eng)
	_, err = eng.GetSandbox(sb.ID)
	require.NoError(t, err)

	require.NoError(t, eng.DestroySandbox(ctx, sb.ID))
	assert.Empty(t, eng.ListSandboxes())
}

// Shutdown destroys an ordinary sandbox and leaves a kept one; the next engine
// knows it with its name, also when its container is gone by then.
func TestKeep_SurvivesRestart(t *testing.T) {
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	defer st.Close()
	mock := enginetest.NewMockRuntime()
	open := func() *Engine {
		return NewEngine(mock, st, config.SandboxConfig{DefaultImage: "i", DefaultTimeout: time.Minute, MaxSandboxes: 5},
			config.S3Config{}, config.DefaultConfig().Resource, netpolicy.Policy{}, slog.Default())
	}
	ctx := context.Background()
	eng := open()
	labelled := keepConfig("shop")
	labelled.Labels = map[string]string{"app": "shop"}
	kept, err := eng.CreateSandbox(ctx, labelled)
	require.NoError(t, err)
	plain, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{})
	require.NoError(t, err)
	eng.Shutdown(ctx)
	assert.False(t, mock.Stopped[kept.ID], "an update must not end its programs")
	assert.False(t, mock.Removed[kept.ID])
	assert.True(t, mock.Removed[plain.ID])

	mock.Exited[kept.ID] = true // the host was restarted
	eng = open()
	got, err := eng.GetSandbox(kept.ID)
	require.NoError(t, err)
	assert.Equal(t, "shop", got.Config.Name)
	assert.Equal(t, map[string]string{"app": "shop"}, got.Config.Labels)
	_, err = eng.Exec(ctx, kept.ID, runtime.ExecOpts{Cmd: []string{"true"}})
	require.NoError(t, err)
	_, err = eng.CreateSandbox(ctx, keepConfig("shop"))
	require.ErrorIs(t, err, ErrNameTaken)
	eng.Shutdown(ctx)

	mock.InfoErr = runtime.ErrContainerNotFound
	eng = open()
	defer eng.Shutdown(ctx)
	got, err = eng.GetSandbox(kept.ID)
	require.NoError(t, err)
	assert.Equal(t, runtime.StatusMissing, got.GetStatus())
}
