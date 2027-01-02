package enginetest

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"path"
	"sync"
	"time"

	"github.com/tmls-ai/guino/internal/runtime"
)

// MockRuntime implements runtime.Runtime for testing.
type MockRuntime struct {
	mu      sync.Mutex
	Created map[string]runtime.SandboxConfig
	Started map[string]bool
	Stopped map[string]bool
	Removed map[string]bool
	ExecFn  func(ctx context.Context, id string, opts runtime.ExecOpts) (*runtime.ExecResult, error)
	// Listed is the answer of List.
	Listed []runtime.SandboxInfo
	// IP is reported by Info for every sandbox.
	IP           string
	ExecStreamFn func(ctx context.Context, id string, opts runtime.ExecOpts) (runtime.ExecStream, error)
	// RemoveFn, when set, decides each Remove (failure injection). A nil
	// error records the remove.
	RemoveFn func(ctx context.Context, id string) error
	// CopyFromFn, when set, serves CopyFrom. By default a path is a directory
	// holding one file, "state", whose content names the path.
	CopyFromFn func(id, path string) (io.ReadCloser, error)
	// CopiedTo records the tar stream each CopyTo received, by sandbox id.
	CopiedTo map[string][]byte
	// CopyToFn, when set, replaces CopyTo (it may return without reading).
	CopyToFn func(id string, content io.Reader) error
	// Paused is the pause state per sandbox; PauseCalls and UnpauseCalls count
	// calls. PauseFn, when set, decides each Pause.
	// MemoryLimitCalls records every UpdateMemoryLimit call, guarded by mu.
	// UpdateMemoryLimitFn, when set, decides each call's result.
	MemoryLimitCalls    []MemoryLimitCall
	UpdateMemoryLimitFn func(id string, memoryBytes int64) error
	Paused              map[string]bool
	// Exited marks a container whose process ended on its own: Info reports
	// it stopped and Exec refuses it until the next Start. StartFn, when set,
	// decides each Start.
	Exited  map[string]bool
	StartFn func(id string) error
	// FileFn, when set, runs during each file call.
	FileFn func(id string) error
	// StopFn, when set, decides each Stop.
	StopFn func(id string) error
	// InfoErr, when set, is the error of every Info.
	InfoErr      error
	PauseCalls   int
	UnpauseCalls int
	UnpauseFn    func(ctx context.Context, id string) error
	PauseFn      func(id string) error
	// SnapshotImageFn, when set, replaces SnapshotImage.
	SnapshotImageFn func(snapshotID string) (string, error)
	// RemovedSnapshots records each RemoveSnapshot call.
	RemovedSnapshots []string
}

// NewMockRuntime creates a new MockRuntime.
func NewMockRuntime() *MockRuntime {
	return &MockRuntime{
		Created:  make(map[string]runtime.SandboxConfig),
		Started:  make(map[string]bool),
		Stopped:  make(map[string]bool),
		Removed:  make(map[string]bool),
		CopiedTo: make(map[string][]byte),
		Paused:   make(map[string]bool),
		Exited:   make(map[string]bool),
	}
}

func (m *MockRuntime) Ping(_ context.Context) error { return nil }

func (m *MockRuntime) Create(_ context.Context, id string, cfg runtime.SandboxConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Created[id] = cfg
	return nil
}

func (m *MockRuntime) Start(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err // a cancelled request never reaches Docker
	}
	if m.StartFn != nil {
		if err := m.StartFn(id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Started[id] = true
	delete(m.Exited, id)
	return nil
}

func (m *MockRuntime) Stop(_ context.Context, id string, _ time.Duration) error {
	if m.StopFn != nil {
		if err := m.StopFn(id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Stopped[id] = true
	return nil
}

func (m *MockRuntime) Remove(ctx context.Context, id string) error {
	if m.RemoveFn != nil {
		if err := m.RemoveFn(ctx, id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Removed[id] = true
	return nil
}

func (m *MockRuntime) Pause(_ context.Context, id string) error {
	if m.PauseFn != nil {
		if err := m.PauseFn(id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.PauseCalls++
	m.Paused[id] = true
	return nil
}

func (m *MockRuntime) Unpause(ctx context.Context, id string) error {
	if m.UnpauseFn != nil {
		if err := m.UnpauseFn(ctx, id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.UnpauseCalls++
	m.Paused[id] = false
	return nil
}

// IsPaused reports the pause state (thread-safe).
func (m *MockRuntime) IsPaused(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Paused[id]
}

// Info reports running, or stopped while paused (as Docker's mapping does) or exited.
func (m *MockRuntime) Info(_ context.Context, id string) (*runtime.SandboxInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.InfoErr != nil {
		return nil, m.InfoErr
	}
	status := runtime.StatusRunning
	if m.Paused[id] || m.Exited[id] {
		status = runtime.StatusStopped
	}
	return &runtime.SandboxInfo{ID: id, Status: status, IP: m.IP, Paused: m.Paused[id]}, nil
}

func (m *MockRuntime) List(_ context.Context) ([]runtime.SandboxInfo, error) {
	return m.Listed, nil
}

func (m *MockRuntime) Exec(ctx context.Context, id string, opts runtime.ExecOpts) (*runtime.ExecResult, error) {
	if err := m.refuse(id); err != nil {
		return nil, err
	}
	if m.ExecFn != nil {
		return m.ExecFn(ctx, id, opts)
	}
	return &runtime.ExecResult{ExitCode: 0, Stdout: "ok\n"}, nil
}

// refuse is Docker's answer to an exec in a container that has exited; every
// exec-backed call (exec, streams, the file calls) gets it.
func (m *MockRuntime) refuse(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Exited[id] {
		return runtime.ErrContainerNotRunning
	}
	return nil
}

func (m *MockRuntime) ExecStream(ctx context.Context, id string, opts runtime.ExecOpts) (runtime.ExecStream, error) {
	if err := m.refuse(id); err != nil {
		return nil, err
	}
	if m.ExecStreamFn != nil {
		return m.ExecStreamFn(ctx, id, opts)
	}
	return nil, nil
}

// file is what every file call does before it answers.
func (m *MockRuntime) file(id string) error {
	if m.FileFn != nil {
		if err := m.FileFn(id); err != nil {
			return err
		}
	}
	return m.refuse(id)
}

func (m *MockRuntime) ReadFile(_ context.Context, id string, _ string) ([]byte, error) {
	if err := m.file(id); err != nil {
		return nil, err
	}
	return []byte("content"), nil
}

func (m *MockRuntime) WriteFile(_ context.Context, id string, _ string, _ []byte) error {
	return m.file(id)
}

func (m *MockRuntime) ListDir(_ context.Context, id string, _ string) ([]runtime.FileInfo, error) {
	return nil, m.file(id)
}

func (m *MockRuntime) Stat(_ context.Context, id string, _ string) (*runtime.FileInfo, error) {
	if err := m.file(id); err != nil {
		return nil, err
	}
	return &runtime.FileInfo{}, nil
}

func (m *MockRuntime) MkDir(_ context.Context, id string, _ string) error {
	return m.file(id)
}

func (m *MockRuntime) RemoveFile(_ context.Context, id string, _ string) error {
	return m.file(id)
}

func (m *MockRuntime) Snapshot(_ context.Context, id string, name string) (*runtime.SnapshotInfo, error) {
	if m.InfoErr != nil {
		return nil, m.InfoErr
	}
	return &runtime.SnapshotInfo{ID: "snap-1", SandboxID: id, Name: name}, nil
}

func (m *MockRuntime) SnapshotImage(_ context.Context, snapshotID string) (string, error) {
	if m.SnapshotImageFn != nil {
		return m.SnapshotImageFn(snapshotID)
	}
	return "den/snapshot:" + snapshotID, nil
}

func (m *MockRuntime) ListSnapshots(_ context.Context, _ string) ([]runtime.SnapshotInfo, error) {
	return nil, nil
}

func (m *MockRuntime) RemoveSnapshot(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.RemovedSnapshots = append(m.RemovedSnapshots, id)
	return nil
}

func (m *MockRuntime) Stats(_ context.Context, _ string) (*runtime.SandboxStats, error) {
	if m.InfoErr != nil {
		return nil, m.InfoErr
	}
	return &runtime.SandboxStats{CPUPercent: 5.0, MemoryUsage: 1024}, nil
}

// MemoryLimitCall is one UpdateMemoryLimit call the mock received.
type MemoryLimitCall struct {
	ID    string
	Bytes int64
}

func (m *MockRuntime) UpdateMemoryLimit(_ context.Context, id string, memoryBytes int64) error {
	m.mu.Lock()
	m.MemoryLimitCalls = append(m.MemoryLimitCalls, MemoryLimitCall{ID: id, Bytes: memoryBytes})
	fn := m.UpdateMemoryLimitFn
	m.mu.Unlock()
	if fn != nil {
		return fn(id, memoryBytes)
	}
	return nil
}

// MemoryLimits returns a copy of the UpdateMemoryLimit calls so far.
func (m *MockRuntime) MemoryLimits() []MemoryLimitCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]MemoryLimitCall(nil), m.MemoryLimitCalls...)
}

func (m *MockRuntime) CopyFrom(_ context.Context, id string, p string) (io.ReadCloser, error) {
	if m.CopyFromFn != nil {
		return m.CopyFromFn(id, p)
	}
	return TarOf(map[string]string{path.Base(p) + "/state": "state of " + p}), nil
}

func (m *MockRuntime) CopyTo(_ context.Context, id string, _ string, content io.Reader) error {
	if m.CopyToFn != nil {
		return m.CopyToFn(id, content)
	}
	data, err := io.ReadAll(content)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.CopiedTo[id] = data
	return nil
}

// TarOf builds a tar stream of regular files, name to content.
func TarOf(files map[string]string) io.ReadCloser {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(content))
	}
	_ = tw.Close()
	return io.NopCloser(&buf)
}
