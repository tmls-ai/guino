package engine

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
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

// failingStore refuses to save or read snapshots, or to save sandboxes, when told to.
type failingStore struct {
	store.Store
	save, get   error
	saveSandbox error
}

func (s *failingStore) SaveSandbox(r *store.SandboxRecord) error {
	if s.saveSandbox != nil {
		return s.saveSandbox
	}
	return s.Store.SaveSandbox(r)
}

func (s *failingStore) SaveSnapshot(r *store.SnapshotRecord) error {
	if s.save != nil {
		return s.save
	}
	return s.Store.SaveSnapshot(r)
}

func (s *failingStore) GetSnapshot(id string) (*store.SnapshotRecord, error) {
	if s.get != nil {
		return nil, s.get
	}
	return s.Store.GetSnapshot(id)
}

// snapshotEngine is a server with volumes on, over the given store.
func snapshotEngine(t *testing.T, st store.Store, mode runtime.NetworkMode) (*Engine, *enginetest.MockRuntime) {
	t.Helper()
	mock := enginetest.NewMockRuntime()
	eng := NewEngine(mock, st, config.SandboxConfig{
		DefaultImage:         "test:latest",
		DefaultTimeout:       10 * time.Minute,
		MaxSandboxes:         10,
		DefaultCPU:           1_000_000_000,
		DefaultMemory:        512 << 20,
		DefaultPidLimit:      256,
		AllowVolumes:         true,
		MaxVolumesPerSandbox: 5,
		DefaultTmpfs:         []config.TmpfsDefault{{Path: "/tmp", Size: "64m"}},
	}, config.S3Config{}, config.DefaultConfig().Resource,
		netpolicy.Policy{DefaultMode: mode}, slog.Default())
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	return eng, mock
}

func snapshotStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestEngine_RestoreSnapshot_KeepsSettings(t *testing.T) {
	st := snapshotStore(t)
	eng, mock := snapshotEngine(t, st, runtime.NetworkModeBridge)
	ctx := context.Background()

	orig, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{
		Image:          "app:1",
		NetworkMode:    runtime.NetworkModeNone,
		CPU:            500_000_000,
		Memory:         256 << 20,
		PidLimit:       64,
		Timeout:        5 * time.Minute,
		WorkDir:        "/work",
		WritableRootfs: true,
		Env:            map[string]string{"TOKEN": "s3cret"},
		Labels:         map[string]string{"team": "a"},
		Storage: &runtime.StorageConfig{
			Tmpfs:   []runtime.TmpfsMount{{Path: "/scratch", Size: "32m"}},
			Volumes: []runtime.VolumeMount{{Name: "data", MountPath: "/data"}},
		},
	})
	require.NoError(t, err)
	snap, err := eng.Snapshot(ctx, orig.ID, "s")
	require.NoError(t, err)

	rec, err := st.GetSnapshot(snap.ID)
	require.NoError(t, err)
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "s3cret", "environment values are not written to the store")

	sb, err := eng.RestoreSnapshot(ctx, snap.ID)
	require.NoError(t, err)
	got := mock.Created[sb.ID]
	assert.Equal(t, "den/snapshot:"+snap.ID, got.Image)
	assert.Equal(t, runtime.NetworkModeNone, got.NetworkMode)
	assert.Equal(t, int64(500_000_000), got.CPU)
	assert.Equal(t, int64(256<<20), got.Memory)
	assert.Equal(t, int64(64), got.PidLimit)
	assert.Equal(t, "/work", got.WorkDir)
	assert.True(t, got.WritableRootfs)
	assert.Empty(t, got.Labels, "labels name the original; Guino does not report them for the copy")
	assert.Contains(t, got.TmpfsMap, "/tmp")
	assert.Contains(t, got.TmpfsMap, "/scratch")
	assert.Empty(t, got.Storage.Volumes, "a live volume of the original is not shared")
	assert.Equal(t, 5*time.Minute, sb.Timeout)
	assert.False(t, sb.Expiry().IsZero())
	assert.True(t, mock.Started[sb.ID])

	// A snapshot of the restored sandbox is as closed as the first one.
	again, err := eng.Snapshot(ctx, sb.ID, "again")
	require.NoError(t, err)
	sb2, err := eng.RestoreSnapshot(ctx, again.ID)
	require.NoError(t, err)
	assert.Equal(t, runtime.NetworkModeNone, mock.Created[sb2.ID].NetworkMode)
}

// The network of a restored sandbox is the server's default of today, unless
// that is more open than what the original had.
func TestEngine_RestoreSnapshot_NetworkNeverOpensUp(t *testing.T) {
	const internal, bridge, none = runtime.NetworkModeInternal, runtime.NetworkModeBridge, runtime.NetworkModeNone
	for _, tc := range []struct{ before, after, want runtime.NetworkMode }{
		{internal, internal, internal},
		{internal, bridge, none},
		{internal, none, none},
		{bridge, bridge, bridge},
		{bridge, internal, internal},
		{bridge, none, none},
		{none, bridge, none},
		{none, internal, none},
	} {
		t.Run(string(tc.before)+"_to_"+string(tc.after), func(t *testing.T) {
			ctx, st := context.Background(), snapshotStore(t)
			eng, _ := snapshotEngine(t, st, tc.before)
			orig, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{})
			require.NoError(t, err)
			snap, err := eng.Snapshot(ctx, orig.ID, "s")
			require.NoError(t, err)
			eng.Shutdown(ctx)

			eng, mock := snapshotEngine(t, st, tc.after)
			sb, err := eng.RestoreSnapshot(ctx, snap.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.want, mock.Created[sb.ID].NetworkMode)
			assert.Equal(t, 10*time.Minute, sb.Timeout)
		})
	}
}

// Nothing that belongs to the original alone, and no secret, is remembered.
func TestSandbox_SnapshotSettings_LeavesOut(t *testing.T) {
	sb := &Sandbox{Timeout: time.Minute, Config: runtime.SandboxConfig{
		NetworkMode: runtime.NetworkModeBridge,
		Env:         map[string]string{"TOKEN": "s3cret"},
		Labels:      map[string]string{"a": "b"},
		Ports:       []runtime.PortMapping{{SandboxPort: 80, HostPort: 8080}},
		HostBinds:   []runtime.HostBind{{HostPath: "/srv", MountPath: "/srv"}},
		State:       &runtime.StateTarget{Bucket: "b", ArchiveKey: "k"},
		Timeout:     time.Minute,
		Keep:        true,
		Name:        "a",
		Storage: &runtime.StorageConfig{
			Volumes: []runtime.VolumeMount{{Name: "v", MountPath: "/v"}},
			Tmpfs:   []runtime.TmpfsMount{{Path: "/t", Size: "1m"}},
			S3:      &runtime.S3SyncConfig{Bucket: "b", AccessKey: "s3cret", SecretKey: "s3cret"},
		},
	}}
	var got runtime.SandboxConfig
	require.NoError(t, json.Unmarshal(sb.snapshotSettings(), &got))
	assert.Equal(t, runtime.SandboxConfig{
		NetworkMode: runtime.NetworkModeBridge,
		Timeout:     time.Minute,
		Storage:     &runtime.StorageConfig{Tmpfs: []runtime.TmpfsMount{{Path: "/t", Size: "1m"}}},
	}, got)
	assert.NotEmpty(t, sb.Config.Labels, "the running sandbox keeps its own settings")
	assert.NotNil(t, sb.Config.Storage.S3)
}

// A server that restarted knows the settings of the sandboxes it took over.
func TestEngine_Snapshot_AfterRestart(t *testing.T) {
	st := snapshotStore(t)
	ctx := context.Background()
	before, _ := snapshotEngine(t, st, runtime.NetworkModeBridge)
	orig, err := before.CreateSandbox(ctx, runtime.SandboxConfig{NetworkMode: runtime.NetworkModeNone, Memory: 64 << 20})
	require.NoError(t, err)

	eng, mock := snapshotEngine(t, st, runtime.NetworkModeBridge)
	snap, err := eng.Snapshot(ctx, orig.ID, "s")
	require.NoError(t, err)
	sb, err := eng.RestoreSnapshot(ctx, snap.ID)
	require.NoError(t, err)
	assert.Equal(t, runtime.NetworkModeNone, mock.Created[sb.ID].NetworkMode)
	assert.Equal(t, int64(64<<20), mock.Created[sb.ID].Memory)
	assert.Equal(t, 10*time.Minute, sb.Timeout)
}

// The timeout in effect is kept, also when it came from the server's default.
func TestEngine_Snapshot_StoresEffectiveTimeout(t *testing.T) {
	st := snapshotStore(t)
	eng, _ := snapshotEngine(t, st, runtime.NetworkModeInternal)
	ctx := context.Background()
	orig, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{})
	require.NoError(t, err)
	snap, err := eng.Snapshot(ctx, orig.ID, "s")
	require.NoError(t, err)
	eng.config.DefaultTimeout = 24 * time.Hour
	sb, err := eng.RestoreSnapshot(ctx, snap.ID)
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, sb.Timeout)
}

func TestEngine_Snapshot_StoreFailures(t *testing.T) {
	st := &failingStore{Store: snapshotStore(t)}
	eng, mock := snapshotEngine(t, st, runtime.NetworkModeBridge)
	ctx := context.Background()
	orig, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{})
	require.NoError(t, err)

	st.save = errors.New("disk full")
	_, err = eng.Snapshot(ctx, orig.ID, "s")
	require.ErrorIs(t, err, st.save, "a snapshot without its settings is not reported as taken")
	assert.Equal(t, []string{"snap-1"}, mock.RemovedSnapshots)

	st.get = errors.New("read error")
	_, err = eng.RestoreSnapshot(ctx, "snap-1")
	require.ErrorIs(t, err, st.get)
	assert.Equal(t, 1, eng.HostStats().Count)
}

// A sandbox recorded before settings were stored has none to give a snapshot.
func TestEngine_Snapshot_OfSandboxWithUnknownSettings(t *testing.T) {
	st := snapshotStore(t)
	require.NoError(t, st.SaveSandbox(&store.SandboxRecord{ID: "old", CreatedAt: time.Now()}))
	eng, mock := snapshotEngine(t, st, runtime.NetworkModeBridge)
	ctx := context.Background()
	snap, err := eng.Snapshot(ctx, "old", "s")
	require.NoError(t, err)
	sb, err := eng.RestoreSnapshot(ctx, snap.ID)
	require.NoError(t, err)
	assert.Equal(t, runtime.NetworkModeNone, mock.Created[sb.ID].NetworkMode)
}

func TestEngine_RestoreSnapshot_TakesOneSlot(t *testing.T) {
	st := snapshotStore(t)
	eng, mock := snapshotEngine(t, st, runtime.NetworkModeBridge)
	ctx := context.Background()
	sb, err := eng.RestoreSnapshot(ctx, "snap-old")
	require.NoError(t, err)
	assert.Equal(t, 1, eng.HostStats().Count)
	_, err = st.GetSandbox(sb.ID)
	require.NoError(t, err, "a restart must find the restored sandbox")

	mock.SnapshotImageFn = func(string) (string, error) { return "", errors.New("snapshot not found") }
	_, err = eng.RestoreSnapshot(ctx, "snap-missing")
	require.Error(t, err)
	assert.Equal(t, 1, eng.HostStats().Count)
	assert.Zero(t, eng.HostStats().Creating)
}

// A snapshot taken by an older version, or one missing from the store, has no
// settings. It gets no network and the limits of the server.
func TestEngine_RestoreSnapshot_UnknownSettings(t *testing.T) {
	st := snapshotStore(t)
	eng, mock := snapshotEngine(t, st, runtime.NetworkModeBridge)
	ctx := context.Background()
	require.NoError(t, st.SaveSnapshot(&store.SnapshotRecord{ID: "snap-old", SandboxID: "gone"}))
	require.NoError(t, st.SaveSnapshot(&store.SnapshotRecord{ID: "snap-broken", Config: json.RawMessage(`{"memory":1,"cpu":"x"}`)}))
	_, err := eng.RestoreSnapshot(ctx, "snap-broken")
	require.Error(t, err, "settings that cannot be read are not replaced by looser ones")

	for _, id := range []string{"snap-old", "snap-not-in-store"} {
		sb, err := eng.RestoreSnapshot(ctx, id)
		require.NoError(t, err, id)
		got := mock.Created[sb.ID]
		assert.Equal(t, runtime.NetworkModeNone, got.NetworkMode, id)
		assert.Equal(t, int64(512<<20), got.Memory, id)
		assert.Equal(t, int64(1_000_000_000), got.CPU, id)
		assert.Equal(t, 10*time.Minute, sb.Timeout, id)
		assert.Contains(t, got.TmpfsMap, "/tmp", id)
	}
}
