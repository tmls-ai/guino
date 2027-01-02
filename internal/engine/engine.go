package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/xid"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/storage"
	"github.com/tmls-ai/guino/internal/store"
)

var (
	ErrNotFound        = errors.New("sandbox not found")
	ErrNotRunning      = errors.New("sandbox is not running")
	ErrLimitReached    = errors.New("maximum sandbox limit reached")
	ErrPressureTooHigh = errors.New("host under critical memory pressure")
	// ErrHostBindRejected is a host bind the server refuses: disabled, or outside
	// every allowed root. The caller's to fix, so the API answers 422.
	ErrHostBindRejected = errors.New("host bind rejected")
	// ErrDraining refuses new placements on a host being emptied for removal.
	ErrDraining = errors.New("host is draining")
	// ErrArchiving is a sandbox whose state is being saved; it never runs again.
	// It wraps ErrNotRunning, so every "not running" answer (409) covers it.
	ErrArchiving = fmt.Errorf("%w: sandbox is archiving", ErrNotRunning)
	// ErrInUse refuses an unforced archive of a leased or held sandbox.
	ErrInUse = errors.New("sandbox is in use")
	// ErrBusy is a lifecycle call while another (stop, start, destroy) runs.
	ErrBusy = errors.New("sandbox is busy with another operation")
	// ErrNoState is an archive of a sandbox created without a state target.
	ErrNoState = errors.New("sandbox has no state target")
	// ErrInvalidState is a create request with an unusable state target (400).
	ErrInvalidState = errors.New("invalid state target")
	// ErrRestoreKeyNotFound is a create whose restore_key does not exist (422).
	ErrRestoreKeyNotFound = errors.New("restore_key not found")
	// ErrInvalidKeep is a create request with unusable keep settings (400).
	ErrInvalidKeep = errors.New("invalid keep settings")
	// ErrInvalidStorage is a create request with storage settings that are
	// malformed, unsupported or not allowed by the server (400).
	ErrInvalidStorage = errors.New("invalid storage config")
	// ErrNameTaken is a create with the name of another kept sandbox (409).
	ErrNameTaken = errors.New("a sandbox with this name exists")
	// ErrNotUploaded is a stop that would lose files of S3 mode hooks: their
	// upload failed, so the sandbox was not stopped (502).
	ErrNotUploaded = errors.New("files were not uploaded to S3, so the sandbox was not stopped; try again, or delete it and lose them")
	// ErrContainerMissing is an operation on a kept sandbox whose container was
	// removed behind Guino's back. It wraps ErrNotRunning (409).
	ErrContainerMissing = fmt.Errorf("%w: its container is gone, and its files with it; delete the sandbox to free its name", ErrNotRunning)
)

// keptIdleTimeout is when a kept sandbox without a timeout of its own is
// stopped. Long, since a stop ends its programs.
const keptIdleTimeout = 24 * time.Hour

// Engine orchestrates sandbox lifecycle.
type Engine struct {
	runtime        runtime.Runtime
	store          store.Store
	config         config.SandboxConfig
	s3Config       config.S3Config
	resourceConfig config.ResourceConfig
	netPolicy      netpolicy.Policy
	sandboxes      sync.Map // map[string]*Sandbox
	mu             sync.Mutex
	count          int
	// creating and draining are admission state, guarded by mu with count.
	creating int
	draining bool
	// creatingVolumes are the volumes of creates not yet in sandboxes.
	creatingVolumes map[string]struct{}
	// names maps the name of each kept sandbox to its ID, taken before its
	// container is created. Guarded by mu.
	names map[string]string
	// reapSem bounds the reaper's workers; inflight lets tests wait for them.
	reapSem         chan struct{}
	inflight        sync.WaitGroup
	logger          *slog.Logger
	stopCh          chan struct{}
	shutdownOnce    sync.Once
	pressureMonitor *PressureMonitor
	pressureCh      chan PressureEvent
	// throttleUnsupported is set once the runtime reports that this host has
	// no soft memory limit; pressure throttling then stops for good.
	throttleUnsupported atomic.Bool
	// throttled holds the IDs of sandboxes that have a pressure soft limit
	// set (map[string]struct{}), so release reaches exactly those.
	throttled sync.Map
}

// NewEngine creates a new Engine.
func NewEngine(rt runtime.Runtime, st store.Store, cfg config.SandboxConfig, s3Cfg config.S3Config, resCfg config.ResourceConfig, policy netpolicy.Policy, logger *slog.Logger) *Engine {
	e := &Engine{
		runtime:        rt,
		store:          st,
		config:         cfg,
		s3Config:       s3Cfg,
		resourceConfig: resCfg,
		netPolicy:      policy,
		logger:         logger,
		stopCh:         make(chan struct{}),
		pressureCh:     make(chan PressureEvent, 16),
		names:          make(map[string]string),
	}
	e.reapSem = make(chan struct{}, reapWorkers)
	e.sweepStateTemp()

	// Start pressure monitor with config-driven thresholds
	backend := NewPlatformMemoryBackend()
	thresholds := PressureThresholds{
		Warning:   resCfg.PressureThreshold - 0.10, // One level below pressure threshold
		High:      resCfg.PressureThreshold,
		Critical:  resCfg.CriticalThreshold,
		Emergency: resCfg.CriticalThreshold + 0.05,
	}
	e.pressureMonitor = NewPressureMonitor(backend, resCfg.MonitorInterval, thresholds, logger)
	e.pressureMonitor.Subscribe(e.pressureCh)
	e.pressureMonitor.Start()
	go e.handlePressureEvents()

	// Restore sandboxes from store
	e.restoreFromStore()

	// One reaper pass at once, so an archive a restart cut off is finished
	// without waiting for the first tick. It only hands work to goroutines.
	e.reapExpired()
	go e.reaper()

	return e
}

// SandboxCount returns total and running sandbox counts without allocating a slice.
func (e *Engine) SandboxCount() (total, running int) {
	e.sandboxes.Range(func(_, v any) bool {
		total++
		if v.(*Sandbox).GetStatus() == runtime.StatusRunning {
			running++
		}
		return true
	})
	return
}

// CurrentPressure returns the current pressure event.
func (e *Engine) CurrentPressure() PressureEvent {
	return e.pressureMonitor.CurrentEvent()
}

// PressureThresholds returns the configured pressure thresholds.
func (e *Engine) PressureThresholds() PressureThresholds {
	return e.pressureMonitor.thresholds
}

// handlePressureEvents processes pressure level changes from the monitor.
func (e *Engine) handlePressureEvents() {
	for {
		select {
		case evt, ok := <-e.pressureCh:
			if !ok {
				return
			}
			e.onPressureChange(evt)
		case <-e.stopCh:
			return
		}
	}
}

func (e *Engine) onPressureChange(evt PressureEvent) {
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("panic in pressure handler, recovered", "panic", r)
		}
	}()

	switch evt.Level {
	case PressureNormal, PressureWarning:
		if e.resourceConfig.EnableAutoThrottle {
			e.logger.Info("memory pressure eased, removing container memory limits",
				"level", evt.Level.String(), "score", evt.Score)
			e.removeContainerMemoryLimits()
		}
	case PressureHigh:
		if e.resourceConfig.EnableAutoThrottle {
			e.logger.Warn("high memory pressure, updating container memory limits",
				"score", evt.Score)
			e.updateContainerMemoryLimits(evt)
		}
	case PressureCritical, PressureEmergency:
		e.logger.Error("critical memory pressure",
			"level", evt.Level.String(),
			"score", evt.Score,
		)
		if e.resourceConfig.EnableAutoThrottle {
			e.updateContainerMemoryLimits(evt)
		}
	}
}

// removeContainerMemoryLimits removes the pressure soft limit (memory.high)
// from every sandbox that has one. The hard limit each sandbox requested
// stays. It runs even after throttling was found unsupported, so a sandbox
// throttled before that point is not left throttled.
func (e *Engine) removeContainerMemoryLimits() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.throttled.Range(func(k, _ any) bool {
		id := k.(string)
		v, ok := e.sandboxes.Load(id)
		if !ok || v.(*Sandbox).GetStatus() != runtime.StatusRunning {
			e.throttled.Delete(id)
			return true
		}
		// 0 removes the soft limit only (memory.high = max).
		if err := e.runtime.UpdateMemoryLimit(ctx, id, 0); err != nil {
			e.logger.Warn("failed to remove memory limit", "id", id, "error", err)
			return true
		}
		e.throttled.Delete(id)
		return true
	})
}

// memoryHighSafetyFactor is the fraction of free memory to distribute among containers.
// 0.8 means retain 20% headroom for host/system processes.
const memoryHighSafetyFactor = 0.8

func (e *Engine) updateContainerMemoryLimits(evt PressureEvent) {
	if e.throttleUnsupported.Load() {
		return
	}

	// Single Range pass: collect running sandboxes for a consistent snapshot.
	type target struct {
		id        string
		requested int64
	}
	var targets []target
	e.sandboxes.Range(func(_, v any) bool {
		sb := v.(*Sandbox)
		if sb.GetStatus() == runtime.StatusRunning {
			targets = append(targets, target{id: sb.ID, requested: sb.Config.Memory})
		}
		return true
	})

	if len(targets) == 0 {
		return
	}

	// Calculate the shared memory.high per container with underflow guard
	var freeMemory uint64
	if evt.MemoryTotal > evt.MemoryUsed {
		freeMemory = evt.MemoryTotal - evt.MemoryUsed
	}
	shared := int64(float64(freeMemory)*memoryHighSafetyFactor) / int64(len(targets))

	e.logger.Info("adjusting container memory limits",
		"memory_high", shared,
		"active_containers", len(targets),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, t := range targets {
		if !e.applyMemoryHigh(ctx, t.id, memoryHighTarget(shared, e.resourceConfig.MinMemoryFloor, t.requested)) {
			return
		}
	}
}

// memoryHighTarget is the memory.high value for one sandbox: its share of free
// host memory, raised to the configured floor, and never above the memory the
// sandbox requested (requested=0 means no hard limit, so no cap). A soft limit
// above the hard limit throttles nothing, and the request is what the caller
// sized the workload for.
func memoryHighTarget(shared, floor, requested int64) int64 {
	v := max(shared, floor)
	if requested > 0 && v > requested {
		v = requested
	}
	// Never 0: for memory.high, 0 would mean "remove the limit".
	return max(v, 1)
}

// applyMemoryHigh sets one container's soft limit and records it for release.
// It returns false when the runtime has no soft limit on this host; the caller
// then stops, and the engine logs that once and skips all later throttling.
func (e *Engine) applyMemoryHigh(ctx context.Context, id string, memoryHigh int64) bool {
	err := e.runtime.UpdateMemoryLimit(ctx, id, memoryHigh)
	switch {
	case err == nil:
		e.throttled.Store(id, struct{}{})
		return true
	case errors.Is(err, runtime.ErrMemoryThrottleUnsupported):
		if e.throttleUnsupported.CompareAndSwap(false, true) {
			e.logger.Warn("memory pressure throttling unavailable on this host; sandbox memory limits stay as requested",
				"error", err)
		}
		return false
	default:
		e.logger.Warn("failed to update memory limit", "id", id, "error", err)
		return true
	}
}

// DefaultImage is the image of a sandbox that names none. It is empty on a nil
// Engine, so tools can be listed without one.
func (e *Engine) DefaultImage() string {
	if e == nil {
		return ""
	}
	return e.config.DefaultImage
}

// CreateSandbox creates and starts a new sandbox.
func (e *Engine) CreateSandbox(ctx context.Context, cfg runtime.SandboxConfig) (_ *Sandbox, err error) {
	// Single network-policy chokepoint: validates the per-sandbox request,
	// resolves the effective mode onto cfg.NetworkMode, normalizes ports and
	// strips den.* labels. Returns a *netpolicy.ValidationError un-wrapped so
	// the HTTP/MCP handlers can map it to a stable 400.
	if err := e.netPolicy.ResolveAndValidate(&cfg); err != nil {
		return nil, err
	}
	if err := e.validateState(&cfg); err != nil {
		return nil, err
	}

	if err := validateKeep(&cfg); err != nil {
		return nil, err
	}
	id := xid.New().String()
	if cfg.Name != "" {
		if !e.takeName(cfg.Name, id) {
			return nil, fmt.Errorf("%w: %q", ErrNameTaken, cfg.Name)
		}
		defer func() {
			// A container that could not be removed again keeps its name.
			if _, tracked := e.sandboxes.Load(id); err != nil && !tracked {
				e.freeName(cfg.Name, id)
			}
		}()
	}

	if err := e.admit(false, cfg.Storage); err != nil {
		return nil, err
	}
	defer e.doneCreating()
	freeVolumes := sync.OnceFunc(func() { e.freeVolumes(cfg.Storage) })
	defer freeVolumes()

	// Apply defaults
	if cfg.Image == "" {
		cfg.Image = e.config.DefaultImage
	}
	if cfg.CPU == 0 {
		cfg.CPU = e.config.DefaultCPU
	}
	if cfg.Memory == 0 {
		cfg.Memory = e.config.DefaultMemory
	}
	if cfg.PidLimit == 0 {
		cfg.PidLimit = e.config.DefaultPidLimit
	}
	// Host binds are validated before anything is created, so a refused bind is a
	// failed create rather than a running sandbox with a missing folder. The
	// resolved values replace the request in-place: the Docker boundary mounts
	// what it is handed, so nothing unvalidated may reach it.
	if len(cfg.HostBinds) > 0 {
		resolved, err := e.resolveHostBinds(cfg.HostBinds)
		if err != nil {
			e.decrementCount()
			return nil, err
		}
		cfg.HostBinds = resolved
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = e.config.DefaultTimeout
		if cfg.Keep {
			timeout = keptIdleTimeout
		}
	}

	// Build tmpfs map from defaults + per-sandbox overrides
	tmpfsMap, err := storage.BuildTmpfsMap(cfg.Storage, e.config.DefaultTmpfs)
	if err != nil {
		e.decrementCount()
		// A broken server default is not the caller's to fix.
		if _, derr := storage.BuildTmpfsMap(nil, e.config.DefaultTmpfs); derr != nil {
			return nil, fmt.Errorf("sandbox.default_tmpfs: %w", derr)
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidStorage, err)
	}
	cfg.TmpfsMap = tmpfsMap
	if err := preferMounts(&cfg); err != nil {
		e.decrementCount()
		return nil, err
	}
	if err := checkStateMounts(&cfg); err != nil {
		e.decrementCount()
		return nil, err
	}

	sandbox := &Sandbox{
		ID:        id,
		Image:     cfg.Image,
		status:    runtime.StatusCreating,
		Config:    cfg,
		Ports:     cfg.Ports,
		CreatedAt: time.Now().UTC(),
	}
	sandbox.lastActivity = sandbox.CreatedAt
	if timeout > 0 {
		sandbox.Timeout = timeout
		sandbox.ExpiresAt = sandbox.CreatedAt.Add(timeout)
	}

	// Create container. A caller that leaves does not stop it half way: Docker
	// could finish it later, unknown to anyone. The start below then fails for
	// that caller and discards it.
	createCtx, cancelCreate := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancelCreate()
	if err := e.runtime.Create(createCtx, id, cfg); err != nil {
		// Docker may have made it although the call failed.
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
		defer cancel()
		if rmErr := e.runtime.Remove(rmCtx, id); rmErr != nil {
			e.logger.Warn("failed to remove the container of a failed create", "id", id, "error", rmErr)
		}
		e.decrementCount()
		return nil, fmt.Errorf("creating sandbox: %w", err)
	}

	// Saved state goes in before anything runs. A missing key fails the create:
	// starting empty would look like a lost workspace.
	if cfg.State != nil && cfg.State.RestoreKey != "" {
		if err := e.restoreState(ctx, id, cfg.State); err != nil {
			e.discardContainer(ctx, sandbox)
			return nil, fmt.Errorf("restoring state from %s: %w", cfg.State.RestoreKey, err)
		}
	}

	// Start container
	if err := e.runtime.Start(ctx, id); err != nil {
		e.discardContainer(ctx, sandbox)
		return nil, fmt.Errorf("starting sandbox: %w", err)
	}

	sandbox.setStatus(runtime.StatusRunning)

	// Held until the caller has it: the files coming in below are no idle time.
	defer sandbox.Hold()()

	// Store sandbox before hooks so it's discoverable during S3 init
	e.sandboxes.Store(id, sandbox)
	freeVolumes() // isVolumeInUse sees them from here on
	if err := e.saveSandbox(sandbox); err != nil {
		if cfg.Keep {
			// Without its record the next start of Guino would not know it.
			if derr := e.DestroySandbox(context.WithoutCancel(ctx), id); derr != nil {
				e.logger.Warn("failed to destroy a kept sandbox that was not saved", "id", id, "error", derr)
			}
			return nil, fmt.Errorf("saving kept sandbox: %w", err)
		}
		e.logger.Warn("failed to save sandbox to store", "id", id, "error", err)
	}

	// S3 hooks: download files after container start
	if cfg.Storage != nil && cfg.Storage.S3 != nil && cfg.Storage.S3.Mode == runtime.S3SyncModeHooks {
		if err := e.s3HookInit(ctx, id, cfg.Storage.S3); err != nil {
			e.logger.Warn("s3 hook init failed", "id", id, "error", err)
			// Non-fatal: sandbox is still usable
		}
	}

	e.logger.Info("sandbox created", "id", id, "image", cfg.Image)
	return sandbox, nil
}

// GetSandbox returns a sandbox by ID.
func (e *Engine) GetSandbox(id string) (*Sandbox, error) {
	v, ok := e.sandboxes.Load(id)
	if !ok {
		return nil, ErrNotFound
	}
	return v.(*Sandbox), nil
}

// ListSandboxes returns all tracked sandboxes.
func (e *Engine) ListSandboxes() []*Sandbox {
	var sandboxes []*Sandbox
	e.sandboxes.Range(func(_, v any) bool {
		sandboxes = append(sandboxes, v.(*Sandbox))
		return true
	})
	return sandboxes
}

// StopSandbox stops a sandbox without removing it. Refused (409) while an
// archive owns the sandbox; claimed for the call, so an archive cannot start
// in between and be undone by the status set afterwards. With S3 mode hooks it
// uploads the files first: nothing can read them from a stopped container, and
// a folder in memory is empty after the stop.
func (e *Engine) StopSandbox(ctx context.Context, id string) error {
	sandbox, err := e.GetSandbox(id)
	if err != nil {
		return err
	}
	if err := sandbox.claim(); err != nil {
		return err
	}
	defer sandbox.release()

	if usesS3Hooks(sandbox) {
		uploadErr := e.s3HookCleanup(ctx, id, sandbox.Config.Storage.S3)
		// The upload may have outlived ctx.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
		defer cancel()
		if uploadErr != nil {
			// Only a container that has ended has nothing more to lose by a stop.
			// A paused one refuses the upload too.
			info, err := e.runtime.Info(ctx, id)
			ended := errors.Is(err, runtime.ErrContainerNotFound) ||
				err == nil && info.Status != runtime.StatusRunning && !info.Paused
			e.logger.Warn("files were not uploaded before a stop", "id", id, "already_ended", ended, "error", uploadErr)
			if !ended {
				return ErrNotUploaded
			}
		}
	}

	if err := e.runtime.Stop(ctx, id, 2*time.Second); err != nil {
		return fmt.Errorf("stopping sandbox: %w", e.checkMissing(ctx, sandbox, err))
	}

	sandbox.setStatus(runtime.StatusStopped)
	if err := e.saveSandbox(sandbox); err != nil {
		e.logger.Warn("failed to save sandbox state after stop", "id", id, "error", err)
	}
	e.logger.Info("sandbox stopped", "id", id)
	return nil
}

// StartSandbox starts a previously stopped sandbox without recreating it. The
// container (and its named volumes) survive Stop, so Start restores the same
// filesystem and identity. Like Stop, it holds the sandbox for the call and
// answers 409 while an archive owns it.
func (e *Engine) StartSandbox(ctx context.Context, id string) error {
	sandbox, err := e.GetSandbox(id)
	if err != nil {
		return err
	}
	if err := sandbox.claim(); err != nil {
		return err
	}
	defer sandbox.release()
	// A stopped container already holds its slot, so only draining and
	// pressure can refuse a start.
	if err := e.admit(true, nil); err != nil {
		return err
	}

	if err := e.runtime.Start(ctx, id); err != nil {
		return fmt.Errorf("starting sandbox: %w", e.checkMissing(ctx, sandbox, err))
	}

	sandbox.setStatus(runtime.StatusRunning)
	// Its idle time ran on while it was stopped and may be nearly over.
	sandbox.Touch()
	// A start asked for is a fresh run: earlier restarts no longer count.
	sandbox.reviveMu.Lock()
	sandbox.revives = nil
	sandbox.reviveMu.Unlock()
	if err := e.saveSandbox(sandbox); err != nil {
		e.logger.Warn("failed to save sandbox state after start", "id", id, "error", err)
	}
	e.logger.Info("sandbox started", "id", id)
	return nil
}

// Info returns live runtime information for a sandbox, including the container
// IP. Works regardless of run state (does not require the sandbox to be
// running) so callers can resolve the address of a just-started sandbox.
//
// A sandbox held as running whose container ended on its own is started again
// here (see revive), so GET never answers running for a dead container.
func (e *Engine) Info(ctx context.Context, id string) (*runtime.SandboxInfo, error) {
	sb, err := e.GetSandbox(id)
	if err != nil {
		return nil, err
	}
	info, err := e.runtime.Info(ctx, id)
	if err == nil && info.Status != runtime.StatusRunning && !info.Paused && e.revive(ctx, sb) {
		info, err = e.runtime.Info(ctx, id)
	}
	if errors.Is(err, runtime.ErrContainerNotFound) {
		err = e.checkMissing(ctx, sb, err)
	}
	return info, err
}

func usesS3Hooks(sb *Sandbox) bool {
	return sb.Config.Storage != nil && sb.Config.Storage.S3 != nil && sb.Config.Storage.S3.Mode == runtime.S3SyncModeHooks
}

// DestroySandbox stops and removes a sandbox.
func (e *Engine) DestroySandbox(ctx context.Context, id string) error {
	sb, err := e.GetSandbox(id)
	if err != nil {
		return err
	}
	// One lifecycle operation at a time: an archive in progress answers 409.
	// An archiving sandbox nobody is working on (a failed or stuck archive)
	// may be destroyed: the caller accepts losing what was not saved.
	archiving, err := sb.claimDestroy()
	if err != nil {
		return err
	}
	if archiving {
		e.logger.Warn("destroying a sandbox whose archive did not finish, its unsaved state is lost", "id", id)
	}
	defer sb.release()
	e.sandboxes.Delete(id)

	// S3 hooks: upload files before stopping container (needs running container to read files)
	if usesS3Hooks(sb) {
		err := e.s3HookCleanup(ctx, id, sb.Config.Storage.S3)
		if errors.Is(err, runtime.ErrContainerNotRunning) {
			e.logger.Warn("nothing uploaded on destroy, the sandbox was not running; only a stop through Guino uploads the files before", "id", id)
		} else if err != nil {
			e.logger.Warn("s3 hook cleanup failed", "id", id, "error", err)
		}
		// The upload may have outlived ctx. Without time of its own the remove
		// would fail, and every retry would upload everything again.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
		defer cancel()
	}

	// Stop (ignore error if already stopped)
	_ = e.runtime.Stop(ctx, id, 1*time.Second)

	// Remove
	if err := e.runtime.Remove(ctx, id); err != nil {
		// Restore sandbox in map on failure so it can be retried
		e.sandboxes.Store(id, sb)
		return fmt.Errorf("removing sandbox: %w", err)
	}

	if err := e.store.DeleteSandbox(id); err != nil {
		e.logger.Warn("failed to delete sandbox from store", "id", id, "error", err)
	}
	e.freeName(sb.Config.Name, id)
	e.decrementCount()

	e.logger.Info("sandbox destroyed", "id", id)
	return nil
}

// refuseHostPath gives one answer for every refused host path, so a caller
// cannot tell which paths exist on the host. The log has the reason.
func (e *Engine) refuseHostPath(b runtime.HostBind, reason error) error {
	e.logger.Warn("host bind refused", "host_path", b.HostPath, "reason", reason)
	return fmt.Errorf("%w: host_path %q is not usable: it must be absolute and lead to a directory inside an allowed root (sandbox.host_bind_roots); the server log has the reason", ErrHostBindRejected, b.HostPath)
}

// resolveHostBinds validates each requested bind against the operator's roots.
func (e *Engine) resolveHostBinds(requested []runtime.HostBind) ([]runtime.HostBind, error) {
	if !e.netPolicy.HostBindsEnabled {
		return nil, fmt.Errorf("%w: host binds are disabled on this server (sandbox.allow_host_binds)", ErrHostBindRejected)
	}
	out := make([]runtime.HostBind, 0, len(requested))
	for _, b := range requested {
		if err := e.createMissingBindDir(b); err != nil {
			return nil, e.refuseHostPath(b, err)
		}
		got, err := netpolicy.ValidateHostBind(
			netpolicy.HostBindRequest{
				HostPath:  b.HostPath,
				MountPath: b.MountPath,
				ReadOnly:  b.ReadOnly,
			},
			e.netPolicy.HostBindRoots,
			filepath.EvalSymlinks,
		)
		if errors.Is(err, netpolicy.ErrMountPath) {
			return nil, fmt.Errorf("%w: %w", ErrHostBindRejected, err)
		}
		if err != nil {
			return nil, e.refuseHostPath(b, err)
		}
		// Directories only: a root that holds a socket (a user's
		// ~/.docker/run/docker.sock) must not hand that socket out on its own.
		if fi, err := os.Stat(got.HostPath); err != nil || !fi.IsDir() {
			return nil, e.refuseHostPath(b, errors.New("not a directory"))
		}
		out = append(out, runtime.HostBind{
			HostPath:  got.HostPath,
			MountPath: got.MountPath,
			ReadOnly:  got.ReadOnly,
		})
	}
	return out, nil
}

// reviving runs op, and runs it once more after starting the container again
// when op was refused because the container had ended on its own: a `kill 1`,
// or a `pkill -f python` that takes a Python init with it. A refused exec never
// ran, so the retry cannot run a command twice.
func reviving[T any](ctx context.Context, e *Engine, id string, op func() (T, error)) (T, error) {
	v, err := op()
	if err == nil {
		return v, nil
	}
	sb, gerr := e.GetSandbox(id)
	if gerr != nil {
		return v, err
	}
	if errors.Is(err, runtime.ErrContainerNotRunning) && e.revive(ctx, sb) {
		return op()
	}
	return v, e.checkMissing(ctx, sb, err)
}

// reviveTimeout bounds one start of a dead container. A container started
// again reviveBurst times within reviveWindow is left stopped the next time it
// dies, so an image that dies at once does not loop, while a user who kills
// the init twice in a row still gets the container back.
const (
	reviveTimeout = time.Minute
	reviveWindow  = time.Minute
	reviveBurst   = 3
)

// revive starts again the container of a sandbox Guino holds as running when
// that container ended on its own (its main process exited, was killed, or ran
// out of memory). Without it the sandbox stays "running" with a dead container:
// every exec fails and nothing ever restarts it.
//
// One caller at a time revives a sandbox; a caller that waited finds the
// container running and goes on. It holds the sandbox's claim, so a stop,
// start, archive or destroy in flight is left alone, and it is admitted like
// a Start (not while draining or under critical pressure). A container that is
// not started again (the host is draining, the start failed, or it was started
// again reviveBurst times within reviveWindow) is recorded as stopped, which GET reports; one refused
// for pressure stays as it is for the next call. Reports whether the container
// runs.
func (e *Engine) revive(ctx context.Context, sb *Sandbox) bool {
	sb.reviveMu.Lock()
	defer sb.reviveMu.Unlock()
	// The caller's request may end any moment; a start cut off half way would
	// leave the status wrong. Taken after the lock, so a waiter gets its own.
	base := context.WithoutCancel(ctx)
	ctx, cancel := context.WithTimeout(base, reviveTimeout)
	defer cancel()
	if sb.claim() != nil {
		return false
	}
	defer sb.release()
	if sb.GetStatus() != runtime.StatusRunning {
		return false
	}
	info, err := e.runtime.Info(ctx, sb.ID)
	if err != nil || info.Paused {
		return false
	}
	if info.Status == runtime.StatusRunning {
		return true
	}
	if cur, err := e.GetSandbox(sb.ID); err != nil || cur != sb {
		return false // destroyed meanwhile
	}
	err = e.admit(true, nil)
	if err != nil && !errors.Is(err, ErrDraining) {
		return false // pressure passes: the next call tries again
	}
	recent := sb.revives[:0]
	for _, at := range sb.revives {
		if time.Since(at) < reviveWindow {
			recent = append(recent, at)
		}
	}
	sb.revives = recent
	if err == nil && len(recent) >= reviveBurst {
		err = fmt.Errorf("started again %d times within %s", len(recent), reviveWindow)
	}
	if err == nil {
		err = e.runtime.Start(ctx, sb.ID)
	}
	if err == nil {
		sb.revives = append(sb.revives, time.Now())
		e.logger.Warn("sandbox container exited on its own, started again", "id", sb.ID, "docker_status", info.Status)
		return true
	}
	check, cancelCheck := context.WithTimeout(base, 10*time.Second)
	after, ierr := e.runtime.Info(check, sb.ID)
	cancelCheck()
	if ierr == nil && after.Status == runtime.StatusRunning {
		return true
	}
	sb.setStatus(runtime.StatusStopped)
	e.logger.Warn("sandbox container exited on its own, left stopped", "id", sb.ID, "error", err)
	if err := e.saveSandbox(sb); err != nil {
		e.logger.Warn("failed to save sandbox state after exit", "id", sb.ID, "error", err)
	}
	return false
}

// acquire checks the sandbox is running and holds it in the same step, so an
// archive cannot begin between the check and the operation. Every operation
// *on* a running sandbox is activity, and they all pass through here: exec,
// streams, files, and sessions via Exec. Deliberately not in GetSandbox or
// Info: a dashboard polling status would otherwise keep an abandoned sandbox
// alive forever, which is the opposite of the point.
func (e *Engine) acquire(ctx context.Context, id string) (func(), error) {
	sb, err := e.GetSandbox(id)
	if err != nil {
		return nil, err
	}
	release, err := sb.acquire()
	if err != nil && sb.kept() {
		return e.wake(ctx, sb)
	}
	return release, err
}

// wake holds a kept sandbox that is stopped or busy: it waits for the
// operation in flight (an idle stop, a start by another caller) and starts the
// container when it is not running.
func (e *Engine) wake(ctx context.Context, sb *Sandbox) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, reviveTimeout)
	defer cancel()
	for {
		if cur, err := e.GetSandbox(sb.ID); err != nil || cur != sb {
			return nil, ErrNotFound // destroyed meanwhile
		}
		release, err := sb.acquire()
		if err == nil {
			return release, nil
		}
		if errors.Is(err, ErrNotRunning) {
			// As in revive: a caller that gives up must not cut a start in half.
			sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), reviveTimeout)
			err = e.StartSandbox(sctx, sb.ID)
			scancel()
			if err == nil {
				continue
			}
		}
		if !errors.Is(err, ErrBusy) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// checkMissing looks, after an operation on a kept sandbox failed, whether its
// container is gone: then its status is missing and the error says so. Any
// other error is returned as it is. The store is not written, since a destroy
// may be deleting the record; a restart finds out by itself.
func (e *Engine) checkMissing(ctx context.Context, sb *Sandbox, err error) error {
	if err == nil || !sb.kept() {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, ierr := e.runtime.Info(ctx, sb.ID); !errors.Is(ierr, runtime.ErrContainerNotFound) {
		return err
	}
	if sb.GetStatus() != runtime.StatusMissing {
		e.logger.Error("the container of a kept sandbox is gone", "id", sb.ID, "name", sb.Config.Name)
		sb.setStatus(runtime.StatusMissing)
	}
	return ErrContainerMissing
}

// keepName is what a name may look like: a repository or folder name.
var keepName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

func validateKeep(cfg *runtime.SandboxConfig) error {
	switch {
	case !cfg.Keep && cfg.Name != "":
		return fmt.Errorf("%w: name needs keep", ErrInvalidKeep)
	case cfg.Keep && !keepName.MatchString(cfg.Name):
		return fmt.Errorf("%w: keep needs a name of 1 to 63 letters, digits, dots, dashes and underscores that starts with a letter or digit", ErrInvalidKeep)
	case cfg.Keep && cfg.Storage != nil && cfg.Storage.S3 != nil && cfg.Storage.S3.Mode == runtime.S3SyncModeHooks:
		return fmt.Errorf("%w: keep and S3 mode hooks exclude each other, since an idle stop must not wait for S3", ErrInvalidKeep)
	case cfg.Keep && cfg.State != nil:
		return fmt.Errorf("%w: keep and state exclude each other, since an archived sandbox is removed", ErrInvalidKeep)
	}
	return nil
}

func (e *Engine) takeName(name, id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, taken := e.names[name]; taken {
		return false
	}
	e.names[name] = id
	return true
}

func (e *Engine) freeName(name, id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.names[name] == id {
		delete(e.names, name)
	}
}

// Exec runs a command in a sandbox.
func (e *Engine) Exec(ctx context.Context, id string, opts runtime.ExecOpts) (*runtime.ExecResult, error) {
	release, err := e.acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	return reviving(ctx, e, id, func() (*runtime.ExecResult, error) { return e.runtime.Exec(ctx, id, opts) })
}

// ExecStream runs a streaming command in a sandbox.
func (e *Engine) ExecStream(ctx context.Context, id string, opts runtime.ExecOpts) (runtime.ExecStream, error) {
	release, err := e.acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	stream, err := reviving(ctx, e, id, func() (runtime.ExecStream, error) { return e.runtime.ExecStream(ctx, id, opts) })
	if err != nil {
		release()
		return nil, err
	}
	return &heldStream{ExecStream: stream, release: release}, nil
}

// heldStream keeps its sandbox from expiring until the stream is closed.
type heldStream struct {
	runtime.ExecStream
	release func()
}

func (s *heldStream) Close() error {
	defer s.release() // after the command was ended, which needs the sandbox
	return s.ExecStream.Close()
}

// ReadFile reads a file from a sandbox.
func (e *Engine) ReadFile(ctx context.Context, id string, path string) ([]byte, error) {
	release, err := e.acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	return reviving(ctx, e, id, func() ([]byte, error) { return e.runtime.ReadFile(ctx, id, path) })
}

// WriteFile writes a file to a sandbox.
func (e *Engine) WriteFile(ctx context.Context, id string, path string, content []byte) error {
	release, err := e.acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	_, err = reviving(ctx, e, id, func() (struct{}, error) { return struct{}{}, e.runtime.WriteFile(ctx, id, path, content) })
	return err
}

// ListDir lists a directory in a sandbox.
func (e *Engine) ListDir(ctx context.Context, id string, path string) ([]runtime.FileInfo, error) {
	release, err := e.acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	return reviving(ctx, e, id, func() ([]runtime.FileInfo, error) { return e.runtime.ListDir(ctx, id, path) })
}

// Stat returns metadata for a single file or directory in a sandbox.
func (e *Engine) Stat(ctx context.Context, id string, path string) (*runtime.FileInfo, error) {
	release, err := e.acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	return reviving(ctx, e, id, func() (*runtime.FileInfo, error) { return e.runtime.Stat(ctx, id, path) })
}

// MkDir creates a directory in a sandbox.
func (e *Engine) MkDir(ctx context.Context, id string, path string) error {
	release, err := e.acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	_, err = reviving(ctx, e, id, func() (struct{}, error) { return struct{}{}, e.runtime.MkDir(ctx, id, path) })
	return err
}

// RemoveFile removes a file from a sandbox.
func (e *Engine) RemoveFile(ctx context.Context, id string, path string) error {
	release, err := e.acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	_, err = reviving(ctx, e, id, func() (struct{}, error) { return struct{}{}, e.runtime.RemoveFile(ctx, id, path) })
	return err
}

// Snapshot creates a snapshot of a sandbox.
func (e *Engine) Snapshot(ctx context.Context, id string, name string) (*runtime.SnapshotInfo, error) {
	sb, err := e.GetSandbox(id)
	if err != nil {
		return nil, err
	}
	// The reaper must not take the sandbox away under a long commit.
	defer sb.Hold()()
	snap, err := e.runtime.Snapshot(ctx, id, name)
	if err != nil {
		return nil, e.checkMissing(ctx, sb, err)
	}
	// Save to store
	if err := e.store.SaveSnapshot(&store.SnapshotRecord{
		ID:        snap.ID,
		SandboxID: snap.SandboxID,
		Name:      snap.Name,
		ImageID:   snap.ImageID,
		CreatedAt: snap.CreatedAt,
		Config:    sb.snapshotSettings(),
	}); err != nil {
		// Without its record a snapshot would come back with other settings.
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
		defer cancel()
		if rmErr := e.runtime.RemoveSnapshot(rmCtx, snap.ID); rmErr != nil {
			e.logger.Warn("failed to remove an unrecorded snapshot", "id", snap.ID, "error", rmErr)
		}
		return nil, fmt.Errorf("saving snapshot: %w", err)
	}
	return snap, nil
}

// RestoreSnapshot creates a sandbox from a snapshot, with the settings of the
// sandbox the snapshot was taken of. It goes through CreateSandbox, so policy,
// server defaults and expiry apply as to any other create.
func (e *Engine) RestoreSnapshot(ctx context.Context, snapshotID string) (*Sandbox, error) {
	image, err := e.runtime.SnapshotImage(ctx, snapshotID)
	if err != nil {
		return nil, err
	}
	cfg, err := e.snapshotConfig(snapshotID)
	if err != nil {
		return nil, err
	}
	cfg.Image = image
	sandbox, err := e.CreateSandbox(ctx, cfg)
	if err != nil {
		return nil, err
	}
	e.logger.Info("sandbox restored from snapshot", "id", sandbox.ID, "snapshot", snapshotID)
	return sandbox, nil
}

// snapshotConfig returns the settings a restored sandbox is created with. A
// snapshot without stored settings (an older version's) gets the server
// defaults and no network; settings that cannot be read fail the restore.
func (e *Engine) snapshotConfig(snapshotID string) (runtime.SandboxConfig, error) {
	var cfg runtime.SandboxConfig
	rec, err := e.store.GetSnapshot(snapshotID)
	if err == nil && len(rec.Config) > 0 {
		err = json.Unmarshal(rec.Config, &cfg)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return runtime.SandboxConfig{}, fmt.Errorf("reading settings of snapshot %s: %w", snapshotID, err)
	}
	// A create may only ask for none or the server's default mode. Follow the
	// default unless it is more open than what the original had.
	switch stored, def := cfg.NetworkMode, e.netPolicy.EffectiveDefault(); {
	case stored == runtime.NetworkModeBridge, stored == runtime.NetworkModeInternal && def != runtime.NetworkModeBridge:
		cfg.NetworkMode = ""
	default:
		if stored != runtime.NetworkModeNone {
			e.logger.Warn("restoring snapshot without network", "snapshot", snapshotID, "stored_mode", string(stored), "server_mode", string(def))
		}
		cfg.NetworkMode = runtime.NetworkModeNone
	}
	return cfg, nil
}

// ListSnapshots returns all snapshots for a sandbox.
func (e *Engine) ListSnapshots(ctx context.Context, sandboxID string) ([]runtime.SnapshotInfo, error) {
	return e.runtime.ListSnapshots(ctx, sandboxID)
}

// DeleteSnapshot removes a snapshot.
func (e *Engine) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	if err := e.runtime.RemoveSnapshot(ctx, snapshotID); err != nil {
		return err
	}
	if err := e.store.DeleteSnapshot(snapshotID); err != nil {
		e.logger.Warn("failed to delete snapshot from store", "id", snapshotID, "error", err)
	}
	return nil
}

// Stats returns stats for a sandbox.
func (e *Engine) Stats(ctx context.Context, id string) (*runtime.SandboxStats, error) {
	sb, err := e.GetSandbox(id)
	if err != nil {
		return nil, err
	}
	stats, err := e.runtime.Stats(ctx, id)
	return stats, e.checkMissing(ctx, sb, err)
}

// Shutdown stops the engine. Sandboxes with a state target are left running
// and restored by the next start (restoreFromStore), so restarting Guino on a
// sandbox host never takes an agent's machine with it; they are saved one last
// time so the latest lease and activity survive. Kept sandboxes stay the same
// way, running or stopped. The others are destroyed: nothing would bring them
// back.
func (e *Engine) Shutdown(_ context.Context) {
	e.shutdown(func(string) bool { return true })
}

// ShutdownOwned is Shutdown for a process that shares its store with earlier
// runs: of the sandboxes Shutdown would destroy, it destroys only those owned
// reports, and leaves the rest as they are.
func (e *Engine) ShutdownOwned(owned func(id string) bool) {
	e.shutdown(owned)
}

func (e *Engine) shutdown(owned func(id string) bool) {
	e.shutdownOnce.Do(func() {
		e.pressureMonitor.Stop() // Wait for monitor goroutine to finish before closing stopCh
		close(e.stopCh)
		// The API still answers: a sandbox made from here on would be left running.
		e.mu.Lock()
		e.draining = true
		e.mu.Unlock()

		// Use background context to ensure cleanup completes even if caller cancels
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		e.waitForCreates(shutdownWait)

		var wg sync.WaitGroup
		for _, sb := range e.ListSandboxes() {
			if sb.Config.State != nil || sb.kept() || !owned(sb.ID) {
				e.saveQuietly(sb)
				continue
			}
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				if err := e.DestroySandbox(shutdownCtx, id); err != nil {
					e.logger.Warn("failed to destroy sandbox on shutdown", "id", id, "error", err)
				}
			}(sb.ID)
		}
		wg.Wait()
		e.waitForReaper(shutdownWait)
	})
}

// waitForReaper waits, at most limit, for the reaper's work under way. A
// sandbox it is destroying is no longer listed, so Shutdown does not see it;
// without the wait the process could end and leave its container running.
// Taking the workers' places also keeps a last pass from starting new work.
func (e *Engine) waitForReaper(limit time.Duration) {
	timeout := time.After(limit)
	for range reapWorkers {
		select {
		case e.reapSem <- struct{}{}:
		case <-timeout:
			e.logger.Warn("shutdown did not wait for the cleanup under way, the next start finishes it")
			return
		}
	}
}

// waitForCreates waits, at most limit, for the creates that were let in before
// draining, so that Shutdown sees their sandboxes.
func (e *Engine) waitForCreates(limit time.Duration) {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		e.mu.Lock()
		creating := e.creating
		e.mu.Unlock()
		if creating == 0 {
			return
		}
	}
}

func (e *Engine) reaper() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			e.reapExpired()
		case <-e.stopCh:
			return
		}
	}
}

// reapWorkers bounds the reaper's concurrent work (archives, removes,
// destroys). Each runs on its own goroutine with a timeout, so a stuck Docker
// or S3 call holds one worker, never the reaper.
const reapWorkers = 2

// reapTimeout bounds one destroy or remove started by the reaper.
const reapTimeout = time.Minute

// reapExpired hands every sandbox that has work due to a worker: an archive
// that did not finish, an idle sandbox with a state target (archived), an idle
// kept one (stopped), and any other idle sandbox (destroyed). When both workers are busy the rest
// wait for the next tick.
func (e *Engine) reapExpired() {
	now := time.Now()
	e.sandboxes.Range(func(_, value any) bool {
		sb := value.(*Sandbox)
		if !sb.due(now) {
			return true
		}
		select {
		case e.reapSem <- struct{}{}:
		default:
			return false
		}
		e.inflight.Add(1)
		go func() {
			defer e.inflight.Done()
			defer func() { <-e.reapSem }()
			e.reapOne(sb, now)
		}()
		return true
	})
}

func (e *Engine) reapOne(sb *Sandbox, now time.Time) {
	switch {
	case sb.claimResume(now):
		if err := e.resumeArchive(sb); err != nil {
			e.logger.Warn("failed to finish archive", "id", sb.ID, "error", err)
		}
	case !sb.IsExpired():
	case sb.Config.State != nil && !sb.isNeverStarted():
		e.logger.Info("archiving idle sandbox", "id", sb.ID)
		err := e.ArchiveSandbox(context.Background(), sb.ID, false)
		if err != nil && !errors.Is(err, ErrInUse) && !errors.Is(err, ErrArchiving) && !errors.Is(err, ErrBusy) {
			e.logger.Warn("failed to archive idle sandbox", "id", sb.ID, "error", err)
		}
	case sb.kept():
		e.stopIdle(sb, now)
	default:
		e.logger.Info("reaping expired sandbox", "id", sb.ID)
		ctx, cancel := context.WithTimeout(context.Background(), reapTimeout)
		defer cancel()
		if err := e.DestroySandbox(ctx, sb.ID); err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrNotFound) {
			sb.failed()
			e.logger.Warn("failed to reap sandbox", "id", sb.ID, "error", err)
		}
	}
}

// stopIdle stops a kept sandbox that is still idle. The status changes before
// the claim ends, so an operation that waited finds it stopped and starts it.
func (e *Engine) stopIdle(sb *Sandbox, now time.Time) {
	if !sb.claimIdle(now) {
		return
	}
	defer sb.release()
	ctx, cancel := context.WithTimeout(context.Background(), reapTimeout)
	defer cancel()
	if err := e.runtime.Stop(ctx, sb.ID, 10*time.Second); err != nil {
		if err = e.checkMissing(ctx, sb, err); !errors.Is(err, ErrContainerMissing) {
			sb.failed()
			e.logger.Warn("failed to stop an idle sandbox", "id", sb.ID, "error", err)
		}
		return
	}
	sb.setStatus(runtime.StatusStopped)
	e.saveQuietly(sb)
	e.logger.Info("idle sandbox stopped", "id", sb.ID, "name", sb.Config.Name)
}

func (e *Engine) restoreFromStore() {
	records, err := e.store.ListSandboxes()
	if err != nil {
		e.logger.Warn("failed to list sandboxes from store", "error", err)
		return
	}

	ctx := context.Background()
	restored := 0

	e.mu.Lock()
	for _, r := range records {
		var cfg runtime.SandboxConfig
		if len(r.Config) > 0 {
			if err := json.Unmarshal(r.Config, &cfg); err != nil {
				e.logger.Warn("unreadable sandbox config in store, restoring without it", "id", r.ID, "error", err)
			}
		}
		if cfg.Labels == nil {
			cfg.Labels = r.Labels
		}

		// Verify container still exists in Docker
		info, err := e.runtime.Info(ctx, r.ID)
		if errors.Is(err, runtime.ErrContainerNotFound) && cfg.Keep && !r.NeverStarted {
			e.logger.Error("the container of a kept sandbox is gone", "id", r.ID, "name", cfg.Name)
			info, err = &runtime.SandboxInfo{Status: runtime.StatusMissing}, nil
		}
		if errors.Is(err, runtime.ErrContainerNotFound) {
			e.logger.Warn("removing stale sandbox from store (container not found)", "id", r.ID)
			if delErr := e.store.DeleteSandbox(r.ID); delErr != nil {
				e.logger.Warn("failed to delete stale sandbox from store", "id", r.ID, "error", delErr)
			}
			continue
		}
		if err != nil {
			// Docker did not say that the container is gone. Forgetting it would
			// leave it running with nobody able to reach or remove it.
			e.logger.Warn("cannot inspect a stored sandbox, keeping it with its last known status",
				"id", r.ID, "status", r.Status, "error", err)
			info = &runtime.SandboxInfo{Status: runtime.SandboxStatus(r.Status)}
		}
		sandbox := &Sandbox{
			ID:              r.ID,
			Image:           r.Image,
			status:          info.Status,
			Config:          cfg,
			Ports:           cfg.Ports,
			CreatedAt:       r.CreatedAt,
			ExpiresAt:       r.ExpiresAt,
			Timeout:         r.Timeout,
			leasedUntil:     r.LeasedUntil,
			lastLeasedAt:    r.LastLeasedAt,
			archiveUploaded: r.ArchiveUploaded,
			neverStarted:    r.NeverStarted,
			stuck:           r.Stuck,
		}
		// An archive had begun before the restart (maybe its upload even
		// finished): the sandbox must never run again, whatever Docker says. The
		// reaper finishes it: a fresh upload (or a true 412) and the remove.
		if r.ArchiveUploaded || r.Status == string(runtime.StatusArchiving) {
			sandbox.status = runtime.StatusArchiving
		} else if info.Paused {
			// Frozen by an archive whose unpause failed before the restart, and
			// not archiving: give it back.
			uctx, cancel := context.WithTimeout(ctx, reapTimeout)
			if err := e.runtime.Unpause(uctx, r.ID); err != nil {
				e.logger.Warn("failed to unpause a restored sandbox", "id", r.ID, "error", err)
			} else {
				sandbox.status = runtime.StatusRunning
			}
			cancel()
		}
		// Records written before Timeout was persisted held a fixed deadline of
		// created+timeout, which recovers the window exactly.
		if sandbox.Timeout == 0 && !r.ExpiresAt.IsZero() {
			sandbox.Timeout = r.ExpiresAt.Sub(r.CreatedAt)
		}
		// Touches are not persisted, so the stored deadline is stale. A restart
		// is not idleness: give each sandbox a fresh window rather than reaping
		// one that was in use a moment ago. No-op for records without a Timeout.
		// The recorded last activity is kept for the controller.
		sandbox.Touch()
		if !r.LastActivity.IsZero() {
			sandbox.lastActivity = r.LastActivity
		}
		e.sandboxes.Store(r.ID, sandbox)
		if cfg.Name != "" {
			e.names[cfg.Name] = r.ID
		}
		e.count++
		restored++
	}
	e.mu.Unlock()

	if restored > 0 {
		e.logger.Info("restored sandboxes from store", "count", restored)
	}
	e.reportUnknownContainers(ctx)
}

// reportUnknownContainers names the sandbox containers that the store does not
// know: Guino ended between making one and saving it, or it runs with another store.
// It removes nothing, because another Guino on the same Docker may own them.
func (e *Engine) reportUnknownContainers(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, reapTimeout)
	defer cancel()
	containers, err := e.runtime.List(ctx)
	if err != nil {
		e.logger.Warn("cannot look for containers that were left behind", "error", err)
		return
	}
	var names []string
	for _, c := range containers {
		if _, known := e.sandboxes.Load(c.ID); !known {
			names = append(names, c.Name)
		}
	}
	if len(names) > 0 {
		e.logger.Warn("found sandbox containers that are not in this store; check store.path and other Guino processes before you remove any",
			"count", len(names), "containers", names)
	}
}

func (e *Engine) saveSandbox(sandbox *Sandbox) error {
	return e.store.SaveSandbox(sandbox.record())
}

const (
	// maxS3SyncObjects limits the number of objects downloaded during S3 hook init.
	maxS3SyncObjects = 1000
	// maxS3ObjectSize limits the size of a single object during S3 hook init (100MB).
	maxS3ObjectSize = 100 * 1024 * 1024
	// s3HookTimeout is the timeout for S3 hook operations.
	s3HookTimeout = 5 * time.Minute
)

func (e *Engine) s3HookInit(ctx context.Context, id string, s3Cfg *runtime.S3SyncConfig) error {
	ctx, cancel := context.WithTimeout(ctx, s3HookTimeout)
	defer cancel()

	creds, err := storage.ResolveS3Credentials(s3Cfg, e.s3Config)
	if err != nil {
		return err
	}

	client, err := storage.NewS3Client(ctx, creds, e.logger)
	if err != nil {
		return err
	}

	syncPath := s3Cfg.SyncPath
	if syncPath == "" {
		syncPath = "/home/sandbox"
	}
	syncPath = filepath.Clean(syncPath)

	// List objects under the prefix and download each. It is a folder, as for the
	// upload: proj must not bring in proj-old/.
	prefix := s3Cfg.Prefix
	if prefix != "" {
		prefix = strings.TrimRight(prefix, "/") + "/"
	}
	keys, err := client.ListObjects(ctx, creds.Bucket, prefix, maxS3SyncObjects)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	var synced, skipped int
	for _, key := range keys {
		// Consoles mark a folder with an empty object. As a file it would take
		// the place of the directory that the objects below it need.
		if strings.HasSuffix(key, "/") {
			continue
		}
		body, size, err := client.Download(ctx, creds.Bucket, key)
		if err != nil {
			e.logger.Warn("s3 hook: failed to download object", "key", key, "error", err)
			skipped++
			continue
		}

		// Skip objects that exceed size limit based on ContentLength header
		if size > maxS3ObjectSize {
			_ = body.Close()
			e.logger.Warn("s3 hook: object too large, skipping", "key", key, "size", size)
			skipped++
			continue
		}

		// Limit download size to prevent memory exhaustion
		buf.Reset()
		limited := io.LimitReader(body, maxS3ObjectSize+1)
		n, err := buf.ReadFrom(limited)
		_ = body.Close()
		if err != nil {
			skipped++
			continue
		}
		if n > maxS3ObjectSize {
			e.logger.Warn("s3 hook: object too large, skipping", "key", key, "size", n)
			skipped++
			continue
		}

		// Strip prefix from key for relative path and validate against traversal
		relPath := key
		if prefix != "" {
			relPath = strings.TrimPrefix(key, prefix)
			relPath = strings.TrimPrefix(relPath, "/")
		}
		destPath := filepath.Join(syncPath, filepath.Clean("/"+relPath))
		if !strings.HasPrefix(destPath, strings.TrimSuffix(syncPath, "/")+"/") && destPath != syncPath {
			e.logger.Warn("s3 hook: path traversal detected, skipping", "key", key, "dest", destPath)
			skipped++
			continue
		}

		if err := e.runtime.WriteFile(ctx, id, destPath, buf.Bytes()); err != nil {
			e.logger.Warn("s3 hook: failed to write file", "path", destPath, "error", err)
			skipped++
			continue
		}
		synced++
	}

	e.logger.Info("s3 hook init completed", "id", id, "synced", synced, "skipped", skipped, "total", len(keys))
	return nil
}

func (e *Engine) s3HookCleanup(_ context.Context, id string, s3Cfg *runtime.S3SyncConfig) error {
	// Use background context: parent ctx may already be cancelled during destroy
	ctx, cancel := context.WithTimeout(context.Background(), s3HookTimeout)
	defer cancel()

	creds, err := storage.ResolveS3Credentials(s3Cfg, e.s3Config)
	if err != nil {
		return err
	}

	client, err := storage.NewS3Client(ctx, creds, e.logger)
	if err != nil {
		return err
	}

	syncPath := s3Cfg.SyncPath
	if syncPath == "" {
		syncPath = "/home/sandbox"
	}

	syncPath = filepath.Clean(syncPath)

	prefix := s3Cfg.Prefix

	// Recursively upload files from sync path
	return e.s3UploadDir(ctx, id, client, creds.Bucket, prefix, syncPath, syncPath, 0)
}

const maxUploadDepth = 20

// listForUpload is ListDir for a folder in use: ls also says "no such file" when
// an entry goes away while it runs. A folder that is gone has no files.
func (e *Engine) listForUpload(ctx context.Context, id, dir string) ([]runtime.FileInfo, error) {
	var err error
	for range 3 {
		var files []runtime.FileInfo
		files, err = e.runtime.ListDir(ctx, id, dir)
		if !errors.Is(err, runtime.ErrFileNotFound) {
			return files, err
		}
		if _, serr := e.runtime.Stat(ctx, id, dir); errors.Is(serr, runtime.ErrFileNotFound) {
			return nil, nil
		}
	}
	// %v: the folder is there, so this must not count as notUploadable.
	return nil, fmt.Errorf("it keeps changing: %v", err)
}

// notUploadable reports an error that a retry gives again: the file is gone,
// not a file, unreadable or too large.
func notUploadable(err error) bool {
	return errors.Is(err, runtime.ErrFileNotFound) || errors.Is(err, runtime.ErrIsDirectory) || errors.Is(err, runtime.ErrUnreadable)
}

// s3UploadDir recursively uploads all files in a directory to S3. What is
// notUploadable is logged and skipped. Anything else that kept a file from S3,
// the end of ctx included, is an error, after the rest was tried.
func (e *Engine) s3UploadDir(ctx context.Context, id string, client *storage.S3Client, bucket, prefix, basePath, dirPath string, depth int) error {
	if depth > maxUploadDepth {
		return fmt.Errorf("%w: maximum directory depth %d exceeded at %s", runtime.ErrUnreadable, maxUploadDepth, dirPath)
	}
	files, err := e.listForUpload(ctx, id, dirPath)
	if err != nil {
		return fmt.Errorf("listing %s: %w", dirPath, err)
	}

	var failed error
	for _, f := range files {
		if f.IsDir {
			err := e.s3UploadDir(ctx, id, client, bucket, prefix, basePath, f.Path, depth+1)
			if err != nil && !notUploadable(err) {
				failed = err
			}
			if err != nil {
				e.logger.Warn("s3 hook: failed to upload directory", "path", f.Path, "error", err)
			}
			continue
		}
		if f.Mode != "" && strings.ContainsRune("pscb", rune(f.Mode[0])) {
			continue // a pipe, socket or device: reading one may never end
		}
		data, err := e.runtime.ReadFile(ctx, id, f.Path)
		if err != nil {
			e.logger.Warn("s3 hook: failed to read file for upload", "path", f.Path, "error", err)
			if !notUploadable(err) {
				failed = fmt.Errorf("reading %s: %w", f.Path, err)
			}
			continue
		}
		if int64(len(data)) > maxS3ObjectSize {
			e.logger.Warn("s3 hook: file too large for upload, skipping", "path", f.Path, "size", len(data))
			continue
		}

		// Join the configured prefix and relative path with one separator;
		// a trailing slash in Prefix must not create an unreachable // key.
		relative := strings.TrimPrefix(strings.TrimPrefix(f.Path, basePath), "/")
		if relative == "" { // the sync path is a file
			relative = filepath.Base(f.Path)
		}
		key := relative
		if prefix != "" {
			key = strings.TrimRight(prefix, "/") + "/" + relative
		}
		if err := client.Upload(ctx, bucket, key, bytes.NewReader(data), int64(len(data))); err != nil {
			e.logger.Warn("s3 hook: failed to upload file", "key", key, "error", err)
			failed = fmt.Errorf("uploading %s: %w", key, err)
		}
	}
	return failed
}

func (e *Engine) validateStorage(sc *runtime.StorageConfig) error {
	if sc == nil {
		return nil
	}

	// Validate volumes
	if len(sc.Volumes) > 0 {
		if !e.config.AllowVolumes {
			return fmt.Errorf("volume mounts are not allowed by server policy")
		}
		if len(sc.Volumes) > e.config.MaxVolumesPerSandbox {
			return fmt.Errorf("too many volumes: %d exceeds limit of %d", len(sc.Volumes), e.config.MaxVolumesPerSandbox)
		}

		// Track volume names to detect shared volumes
		seen := make(map[string]bool)
		for _, vol := range sc.Volumes {
			if err := storage.ValidateVolumeName(vol.Name); err != nil {
				return fmt.Errorf("invalid volume name %q: %w", vol.Name, err)
			}
			if err := storage.ValidateVolumeMountPath(vol.MountPath); err != nil {
				return fmt.Errorf("invalid volume mount path %q: %w", vol.MountPath, err)
			}
			if seen[vol.Name] {
				return fmt.Errorf("duplicate volume name %q", vol.Name)
			}
			seen[vol.Name] = true
		}

		// Check shared volume policy — if a volume is used by other sandboxes
		if !e.config.AllowSharedVolumes {
			for _, vol := range sc.Volumes {
				if _, creating := e.creatingVolumes[vol.Name]; creating || e.isVolumeInUse(vol.Name) {
					return fmt.Errorf("shared volumes are not allowed by server policy (volume %q is in use)", vol.Name)
				}
			}
		}
	}

	// Validate S3 config
	if sc.S3 != nil {
		if !e.config.AllowS3 {
			return fmt.Errorf("S3 sync is not allowed by server policy")
		}
		// Any other mode would do nothing, so a create that asks for one must not
		// look fine. That includes "fuse": nothing mounts a bucket.
		switch sc.S3.Mode {
		case "", runtime.S3SyncModeHooks, runtime.S3SyncModeOnDemand:
		default:
			return fmt.Errorf("S3 mode %q is not supported; use %q or %q", sc.S3.Mode, runtime.S3SyncModeHooks, runtime.S3SyncModeOnDemand)
		}
		// Validate SyncPath
		if sc.S3.SyncPath != "" {
			if err := storage.ValidateVolumeMountPath(sc.S3.SyncPath); err != nil {
				return fmt.Errorf("invalid S3 sync_path %q: %w", sc.S3.SyncPath, err)
			}
		}
		// Validate MountPath
		if sc.S3.MountPath != "" {
			if err := storage.ValidateVolumeMountPath(sc.S3.MountPath); err != nil {
				return fmt.Errorf("invalid S3 mount_path %q: %w", sc.S3.MountPath, err)
			}
		}
	}

	return nil
}

// isVolumeInUse checks if a volume name is already mounted by another sandbox.
func (e *Engine) isVolumeInUse(volumeName string) bool {
	inUse := false
	e.sandboxes.Range(func(_, v any) bool {
		sb := v.(*Sandbox)
		if sb.Config.Storage != nil {
			for _, vol := range sb.Config.Storage.Volumes {
				if vol.Name == volumeName {
					inUse = true
					return false
				}
			}
		}
		return true
	})
	return inUse
}

func (e *Engine) decrementCount() {
	e.mu.Lock()
	e.count--
	if e.count < 0 {
		e.count = 0
	}
	e.mu.Unlock()
}

// createMissingBindDir creates a host bind's source directory when it does not
// exist yet (a project workspace on a shared mount, first placement), and only
// inside a writable allowed root: the directories are made through os.Root,
// which refuses any path that would leave the root, symlinks included. The
// result then goes through the usual validation like any existing path.
func (e *Engine) createMissingBindDir(b runtime.HostBind) error {
	p := b.HostPath
	if _, err := os.Lstat(p); err == nil || !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("host_path %q must be absolute and clean to be created", p)
	}
	for _, root := range e.netPolicy.HostBindRoots {
		if root.ReadOnly {
			continue
		}
		// The request may name the root as configured or as resolved.
		bases := []string{root.Path}
		if resolved, err := filepath.EvalSymlinks(root.Path); err == nil && resolved != root.Path {
			bases = append(bases, resolved)
		}
		for _, base := range bases {
			rel, err := filepath.Rel(base, p)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			return mkdirInRoot(base, rel)
		}
	}
	return fmt.Errorf("host_path %q does not exist and is not inside a writable allowed root", p)
}

func mkdirInRoot(base, rel string) error {
	r, err := os.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("opening host bind root %q: %w", base, err)
	}
	defer func() { _ = r.Close() }()
	if err := r.MkdirAll(rel, 0o755); err != nil {
		return fmt.Errorf("creating %q under %q: %w", rel, base, err)
	}
	return nil
}
