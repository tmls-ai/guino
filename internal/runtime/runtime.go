package runtime

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrImageNotFound reports that a sandbox image is absent from the machine.
//
// Guino never pulls, which is what a desktop install wants: an offline machine
// fails immediately instead of hanging on a registry it cannot reach. That makes
// the condition ordinary and user-fixable rather than a server fault, so it is a
// typed error the API can turn into a 4xx with instructions.
var ErrImageNotFound = errors.New("sandbox image not present on this machine")

// ErrFileNotFound is a path that does not exist inside a sandbox, as distinct from
// a sandbox that does not exist. Without it the API answered a missing file with a
// 500, which reads as "Guino is broken" rather than "you asked for the wrong
// path", and it cost real debugging time on a run that had in fact succeeded.
var ErrFileNotFound = errors.New("file not found")

// ErrIsDirectory is a read of a path that is a directory.
var ErrIsDirectory = errors.New("path is a directory")

// ErrSnapshotNotFound is a snapshot ID without an image.
var ErrSnapshotNotFound = errors.New("snapshot not found")

// ErrUnreadable is a file or folder that is there and cannot be read: no
// permission, or too large. Trying again gives the same answer.
var ErrUnreadable = errors.New("cannot be read")

// ErrContainerNotRunning is an exec the container refused because it was not
// running (Docker answers a conflict for a stopped, restarting or paused one).
// Nothing ran, so the caller may start the container and try again.
var ErrContainerNotRunning = errors.New("sandbox container is not running")

// ErrContainerNotFound is Info's answer for a sandbox whose container is gone.
// Any other error of Info says nothing about the container.
var ErrContainerNotFound = errors.New("sandbox container not found")

// ErrDiskFull refuses a new container or snapshot because the disk that holds
// them is nearly full.
var ErrDiskFull = errors.New("the disk of Docker on this host is nearly full, free some space first")

// ErrExecTimeout is an exec whose own timeout passed before its command ended.
// The command may still be running in the sandbox.
var ErrExecTimeout = errors.New("command timed out and may still be running in the sandbox")

// ErrMemoryThrottleUnsupported reports that the runtime cannot set a soft
// memory limit (cgroup v2 memory.high) on this host. Pressure throttling then
// does nothing: the only other knob is the hard limit, and a hard limit lowered
// under a running workload is an OOM kill, not a throttle.
var ErrMemoryThrottleUnsupported = errors.New("soft memory limit (memory.high) not available on this host")

// SandboxStatus represents the current state of a sandbox.
type SandboxStatus string

const (
	StatusCreating SandboxStatus = "creating"
	StatusRunning  SandboxStatus = "running"
	StatusStopped  SandboxStatus = "stopped"
	StatusError    SandboxStatus = "error"
	// StatusArchiving is a sandbox whose state is being saved before its
	// container is removed. It never runs again: lease, exec and a second
	// archive are refused until the container is gone.
	StatusArchiving SandboxStatus = "archiving"
	// StatusMissing is a kept sandbox whose container is gone, removed by
	// something other than Guino. Its record stays until it is deleted.
	StatusMissing SandboxStatus = "missing"
)

// NetworkMode selects the network topology a sandbox container runs with.
//
//   - NetworkModeInternal: attached to den-net with Internal:true. No egress,
//     no working port publishing (today's behavior). The bind guard prevents
//     the control-plane escape; nothing else is contained.
//   - NetworkModeBridge:   attached to den-net with Internal:false. Egress and
//     127.0.0.1 port publishing work. Refused unless allow_unsafe_bridge=true.
//   - NetworkModeNone:     no network at all (empty EndpointsConfig +
//     HostConfig.NetworkMode="none"). The only v1 tenant/egress boundary.
//
// The empty string is not a valid stored mode; it means "inherit" at the API
// boundary and is resolved to a concrete mode before the Docker layer.
type NetworkMode string

const (
	NetworkModeInternal NetworkMode = "internal"
	NetworkModeBridge   NetworkMode = "bridge"
	NetworkModeNone     NetworkMode = "none"
)

// PortMapping defines a port forwarding between host and sandbox.
type PortMapping struct {
	SandboxPort int    `json:"sandbox_port"`
	HostPort    int    `json:"host_port"`
	Protocol    string `json:"protocol,omitempty"` // always "tcp"; udp is rejected
}

// VolumeMount defines a named volume to mount into a sandbox.
type VolumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mount_path"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

// HostBind is a host directory mounted into a sandbox. Already validated against
// the operator's allowed roots (netpolicy.ValidateHostBind) — the runtime mounts
// what it is given, so nothing unvalidated may reach this type.
type HostBind struct {
	HostPath  string `json:"host_path"`
	MountPath string `json:"mount_path"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

// TmpfsMount defines a tmpfs filesystem to mount inside a sandbox.
type TmpfsMount struct {
	Path    string `json:"path"`
	Size    string `json:"size"`              // "256m", "1g"
	Options string `json:"options,omitempty"` // "rw,noexec,nosuid"
}

// S3SyncMode determines how S3 synchronization is performed.
type S3SyncMode string

const (
	S3SyncModeHooks    S3SyncMode = "hooks"
	S3SyncModeFUSE     S3SyncMode = "fuse"
	S3SyncModeOnDemand S3SyncMode = "on_demand"
)

// S3SyncConfig holds S3 synchronization settings for a sandbox.
type S3SyncConfig struct {
	Endpoint  string     `json:"endpoint,omitempty"`
	Bucket    string     `json:"bucket"`
	Prefix    string     `json:"prefix,omitempty"`
	Region    string     `json:"region,omitempty"`
	AccessKey string     `json:"access_key,omitempty"`
	SecretKey string     `json:"secret_key,omitempty"`
	Mode      S3SyncMode `json:"mode"`
	MountPath string     `json:"mount_path,omitempty"` // FUSE: "/mnt/s3"
	SyncPath  string     `json:"sync_path,omitempty"`  // Hooks: local path to sync
}

// StorageConfig holds storage settings for a sandbox.
type StorageConfig struct {
	Volumes []VolumeMount `json:"volumes,omitempty"`
	Tmpfs   []TmpfsMount  `json:"tmpfs,omitempty"`
	S3      *S3SyncConfig `json:"s3,omitempty"`
}

// SandboxConfig holds configuration for creating a new sandbox.
type SandboxConfig struct {
	Image     string            `json:"image"`
	Env       map[string]string `json:"env,omitempty"`
	WorkDir   string            `json:"workdir,omitempty"`
	Cmd       []string          `json:"cmd,omitempty"`
	CPU       int64             `json:"cpu,omitempty"`        // NanoCPUs (1e9 = 1 core)
	Memory    int64             `json:"memory,omitempty"`     // bytes
	DiskLimit int64             `json:"disk_limit,omitempty"` // bytes
	PidLimit  int64             `json:"pid_limit,omitempty"`
	Timeout   time.Duration     `json:"timeout,omitempty"`
	Ports     []PortMapping     `json:"ports,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	NetworkID string            `json:"-"`
	// NetworkMode carries the per-sandbox requested mode on the way in
	// (only "" or "none" are accepted from a caller) and the resolved
	// effective mode on the way out (set by the engine before the Docker
	// boundary). The Docker runtime reads the effective value here.
	NetworkMode NetworkMode `json:"network_mode,omitempty"`
	ReadOnlyFS  bool        `json:"readonly_fs,omitempty"`
	// WritableRootfs opts out of the read-only rootfs default (secure default
	// is false → read-only). For heavyweight images that write outside the
	// tmpfs/volume mounts.
	WritableRootfs bool           `json:"writable_rootfs,omitempty"`
	Storage        *StorageConfig `json:"storage,omitempty"`
	// HostBinds carries the caller's *request* on the way in and the validated,
	// symlink-resolved binds on the way out — the engine replaces the slice
	// before the Docker boundary, exactly as it does for NetworkMode. The runtime
	// mounts what it is handed, so an unvalidated value must never reach it.
	HostBinds []HostBind        `json:"host_binds,omitempty"`
	TmpfsMap  map[string]string `json:"-"` // Computed by engine from storage config + defaults
	// State, when set, makes the sandbox's state outlive the host: restored
	// from RestoreKey before the container starts, archived to ArchiveKey
	// instead of being destroyed when idle.
	State *StateTarget `json:"state,omitempty"`
	// Keep makes only an explicit destroy remove the sandbox: when idle it is
	// stopped, a shutdown of Guino leaves it as it is, and the next operation
	// on it starts it again.
	Keep bool `json:"keep,omitempty"`
	// Name identifies a kept sandbox, unique on this server.
	Name string `json:"name,omitempty"`
}

// StateTarget names where a sandbox's state comes from and goes to. Paths are
// absolute directories inside the sandbox; the archive is one tar.zst of all
// of them. ArchiveKey is unique per placement, so an upload never overwrites.
type StateTarget struct {
	Bucket     string   `json:"bucket"`
	RestoreKey string   `json:"restore_key,omitempty"`
	ArchiveKey string   `json:"archive_key"`
	Paths      []string `json:"paths"`
}

// SandboxInfo holds runtime information about a sandbox.
type SandboxInfo struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Image     string            `json:"image"`
	Status    SandboxStatus     `json:"status"`
	CreatedAt time.Time         `json:"created_at"`
	Ports     []PortMapping     `json:"ports,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	Pid       int               `json:"pid,omitempty"`
	// IP is the sandbox container's address on the managed bridge network
	// (den-net). On a Linux host co-resident with the Docker daemon this is
	// directly reachable for any container port, which is how callers expose
	// in-sandbox services without per-port host publishing. Empty when the
	// sandbox has no network endpoint (network_mode=none) or on hosts where
	// the bridge is not host-routable (e.g. Docker Desktop on macOS).
	IP string `json:"ip,omitempty"`
	// Paused is a container Docker reports paused (its Status reads stopped).
	Paused bool `json:"paused,omitempty"`
}

// ExecOpts configures command execution inside a sandbox.
type ExecOpts struct {
	Cmd     []string          `json:"cmd"`
	Env     map[string]string `json:"env,omitempty"`
	WorkDir string            `json:"workdir,omitempty"`
	Timeout time.Duration     `json:"timeout,omitempty"`
	Stdin   io.Reader         `json:"-"`
	// KillOnTimeout ends the command's processes in the sandbox when its time
	// runs out or its caller goes away. A child that clears or overwrites its environment or
	// changes its user is not found.
	KillOnTimeout bool `json:"kill_on_timeout,omitempty"`
}

// TimeoutMessage is what a caller is told about ErrExecTimeout.
func TimeoutMessage(killed *bool) string {
	if killed != nil && *killed {
		return "command timed out and was ended in the sandbox"
	}
	return ErrExecTimeout.Error()
}

// ExecResult holds the result of a synchronous command execution.
type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	// Truncated reports that a stream was longer than the runtime keeps and
	// only its beginning is here.
	Truncated bool `json:"truncated,omitempty"`
	// Killed is set only next to ErrExecTimeout and with KillOnTimeout: whether
	// the command's processes were ended.
	Killed *bool `json:"killed,omitempty"`
}

// ExecStreamMessage represents a single message from a streaming exec.
type ExecStreamMessage struct {
	Type string `json:"type"` // "stdout", "stderr", "exit", "error"
	Data string `json:"data"`
	// Killed is ExecResult.Killed, on the "error" message of a timeout.
	Killed *bool `json:"killed,omitempty"`
}

// ExecStream allows reading streaming output from command execution.
type ExecStream interface {
	// Recv returns the next message from the stream.
	// Returns io.EOF when the stream is finished.
	Recv() (ExecStreamMessage, error)
	// Close terminates the stream.
	Close() error
}

// FileInfo holds metadata about a file inside a sandbox.
type FileInfo struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"mod_time"`
	IsDir   bool      `json:"is_dir"`
}

// SnapshotInfo holds metadata about a sandbox snapshot.
type SnapshotInfo struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandbox_id"`
	Name      string    `json:"name"`
	ImageID   string    `json:"image_id"`
	CreatedAt time.Time `json:"created_at"`
	Size      int64     `json:"size"`
}

// SandboxStats holds resource usage statistics for a sandbox.
type SandboxStats struct {
	CPUPercent    float64   `json:"cpu_percent"`
	MemoryUsage   int64     `json:"memory_usage"` // bytes
	MemoryLimit   int64     `json:"memory_limit"` // bytes
	MemoryPercent float64   `json:"memory_percent"`
	NetworkRx     int64     `json:"network_rx"` // bytes
	NetworkTx     int64     `json:"network_tx"` // bytes
	DiskRead      int64     `json:"disk_read"`  // bytes
	DiskWrite     int64     `json:"disk_write"` // bytes
	PidCount      int64     `json:"pid_count"`
	Timestamp     time.Time `json:"timestamp"`
}

// Runtime defines the interface for sandbox backend implementations.
type Runtime interface {
	// Ping verifies connectivity to the runtime backend.
	Ping(ctx context.Context) error

	// Lifecycle
	Create(ctx context.Context, id string, cfg SandboxConfig) error
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string, timeout time.Duration) error
	// Pause freezes every process, so a copy of the filesystem is consistent.
	Pause(ctx context.Context, id string) error
	Unpause(ctx context.Context, id string) error
	Remove(ctx context.Context, id string) error
	Info(ctx context.Context, id string) (*SandboxInfo, error)
	List(ctx context.Context) ([]SandboxInfo, error)

	// Execution
	// Exec waits for the command. When opts.Timeout passes first it returns
	// ErrExecTimeout together with the output so far.
	Exec(ctx context.Context, id string, opts ExecOpts) (*ExecResult, error)
	ExecStream(ctx context.Context, id string, opts ExecOpts) (ExecStream, error)

	// File operations
	ReadFile(ctx context.Context, id string, path string) ([]byte, error)
	WriteFile(ctx context.Context, id string, path string, content []byte) error
	ListDir(ctx context.Context, id string, path string) ([]FileInfo, error)
	Stat(ctx context.Context, id string, path string) (*FileInfo, error)
	MkDir(ctx context.Context, id string, path string) error
	RemoveFile(ctx context.Context, id string, path string) error
	// CopyFrom returns path as a tar stream (Docker's copy-from-container). It
	// works on a stopped container too.
	CopyFrom(ctx context.Context, id string, path string) (io.ReadCloser, error)
	// CopyTo extracts a tar stream into dir. It works before the container
	// starts, which is how saved state is put back before anything runs.
	CopyTo(ctx context.Context, id string, dir string, content io.Reader) error

	// Snapshots
	Snapshot(ctx context.Context, id string, name string) (*SnapshotInfo, error)
	// SnapshotImage returns the image reference of a snapshot, to create a
	// sandbox from. It fails when the snapshot does not exist.
	SnapshotImage(ctx context.Context, snapshotID string) (string, error)
	ListSnapshots(ctx context.Context, sandboxID string) ([]SnapshotInfo, error)
	RemoveSnapshot(ctx context.Context, snapshotID string) error

	// Stats
	Stats(ctx context.Context, id string) (*SandboxStats, error)

	// Resource management

	// UpdateMemoryLimit sets the soft memory limit (memory.high) of a running
	// sandbox; 0 removes it. It never changes the hard limit the sandbox was
	// created with. It returns ErrMemoryThrottleUnsupported when the host has
	// no soft limit to set.
	UpdateMemoryLimit(ctx context.Context, id string, memoryBytes int64) error
}
