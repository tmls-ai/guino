package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
)

// SandboxHandler handles sandbox CRUD operations.
type SandboxHandler struct {
	engine *engine.Engine
	logger *slog.Logger
}

// NewSandboxHandler creates a new SandboxHandler.
func NewSandboxHandler(eng *engine.Engine, logger *slog.Logger) *SandboxHandler {
	return &SandboxHandler{engine: eng, logger: logger}
}

type createSandboxRequest struct {
	Image   string            `json:"image"`
	Env     map[string]string `json:"env,omitempty"`
	WorkDir string            `json:"workdir,omitempty"`
	Timeout int               `json:"timeout,omitempty"` // seconds
	CPU     int64             `json:"cpu,omitempty"`
	Memory  int64             `json:"memory,omitempty"`
	// PidLimit caps processes and threads (cgroup pids.max). 0 uses
	// sandbox.default_pid_limit; a negative value is a 400.
	PidLimit int64                  `json:"pid_limit,omitempty"`
	Ports    []runtime.PortMapping  `json:"ports,omitempty"`
	Storage  *runtime.StorageConfig `json:"storage,omitempty"`
	// WritableRootfs opts out of the read-only rootfs default (secure default
	// is read-only). Needed for heavyweight images (e.g. Chrome+VNC desktop).
	WritableRootfs bool `json:"writable_rootfs,omitempty"`
	// NetworkMode is the per-sandbox override. Only "" (inherit the global
	// default) or "none" (more isolation) are accepted; any other value —
	// including one equal to the global default — is a 400. A per-sandbox
	// override may only INCREASE isolation.
	NetworkMode runtime.NetworkMode `json:"network_mode,omitempty"`
	// HostBinds requests host directories be mounted into the sandbox. Every
	// entry is validated against the operator's allowed roots before anything is
	// created, and a request may only narrow a root — never widen one, and never
	// name a path outside them.
	HostBinds []runtime.HostBind `json:"host_binds,omitempty"`
	// Labels are stored on the container and reported by stats, so a caller can
	// find its sandboxes on a host it did not create them on.
	Labels map[string]string `json:"labels,omitempty"`
	// State makes the sandbox's state outlive the host (restore and archive).
	State *runtime.StateTarget `json:"state,omitempty"`
	// Keep makes only a DELETE remove the sandbox; it needs a Name, unique on
	// this server.
	Keep bool   `json:"keep,omitempty"`
	Name string `json:"name,omitempty"`
}

type sandboxResponse struct {
	ID        string                `json:"id"`
	Image     string                `json:"image"`
	Status    runtime.SandboxStatus `json:"status"`
	CreatedAt time.Time             `json:"created_at"`
	ExpiresAt time.Time             `json:"expires_at,omitempty"`
	Ports     []runtime.PortMapping `json:"ports,omitempty"`
	IP        string                `json:"ip,omitempty"`
	Labels    map[string]string     `json:"labels,omitempty"`
	// Lease and activity times; omitted until first set.
	LeasedUntil  time.Time `json:"leased_until,omitzero"`
	LastLeasedAt time.Time `json:"last_leased_at,omitzero"`
	LastActivity time.Time `json:"last_activity,omitzero"`
	Keep         bool      `json:"keep,omitempty"`
	Name         string    `json:"name,omitempty"`
}

func toSandboxResponse(s *engine.Sandbox) sandboxResponse {
	a := s.Activity()
	return sandboxResponse{
		ID:           s.ID,
		Image:        s.Image,
		Status:       s.GetStatus(),
		CreatedAt:    s.CreatedAt,
		ExpiresAt:    s.Expiry(),
		Ports:        s.Ports,
		Labels:       s.Config.Labels,
		LeasedUntil:  a.LeasedUntil,
		LastLeasedAt: a.LastLeasedAt,
		LastActivity: a.LastActivity,
		Keep:         s.Config.Keep,
		Name:         s.Config.Name,
	}
}

// Create handles POST /api/v1/sandboxes.
func (h *SandboxHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req createSandboxRequest
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	// Docker reads a negative pids limit as unlimited, so a negative value
	// must not reach the runtime.
	if req.PidLimit < 0 {
		writeError(w, http.StatusBadRequest, "pid_limit must be a positive integer, or 0 for the server default")
		return
	}

	cfg := runtime.SandboxConfig{
		Image:          req.Image,
		Env:            req.Env,
		WorkDir:        req.WorkDir,
		CPU:            req.CPU,
		Memory:         req.Memory,
		PidLimit:       req.PidLimit,
		Ports:          req.Ports,
		Storage:        req.Storage,
		NetworkMode:    req.NetworkMode,
		WritableRootfs: req.WritableRootfs,
		HostBinds:      req.HostBinds,
		Labels:         req.Labels,
		State:          req.State,
		Keep:           req.Keep,
		Name:           req.Name,
	}
	if req.Timeout > 0 {
		cfg.Timeout = time.Duration(req.Timeout) * time.Second
	}

	sandbox, err := h.engine.CreateSandbox(r.Context(), cfg)
	if err != nil {
		var verr *netpolicy.ValidationError
		if errors.As(err, &verr) {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
		if writeAdmissionError(w, err) {
			return
		}
		if errors.Is(err, engine.ErrRestoreKeyNotFound) {
			writeFailure(w, http.StatusUnprocessableEntity, err, err.Error())
			return
		}
		if errors.Is(err, engine.ErrInvalidState) || errors.Is(err, engine.ErrInvalidKeep) || errors.Is(err, engine.ErrInvalidStorage) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, engine.ErrNameTaken) {
			writeFailure(w, http.StatusConflict, err, err.Error())
			return
		}
		if errors.Is(err, engine.ErrHostBindRejected) {
			h.logger.Warn("host bind refused", "error", err)
			writeFailure(w, http.StatusUnprocessableEntity, err, err.Error())
			return
		}
		// A missing image is the caller's to fix (wrong name, or the image was
		// never loaded), so it must reach them rather than sit in Guino's log as
		// an opaque 500.
		if errors.Is(err, runtime.ErrImageNotFound) {
			h.logger.Warn("sandbox image not present", "error", err)
			writeFailure(w, http.StatusUnprocessableEntity, err, err.Error())
			return
		}
		h.logger.Error("failed to create sandbox", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to create sandbox")
		return
	}

	writeJSON(w, http.StatusCreated, toSandboxResponse(sandbox))
}

// List handles GET /api/v1/sandboxes[?label=key=value]. A sandbox is listed
// when it carries every label asked for.
func (h *SandboxHandler) List(w http.ResponseWriter, r *http.Request) {
	var want [][2]string
	for _, l := range r.URL.Query()["label"] {
		key, value, ok := strings.Cut(l, "=")
		if !ok || key == "" {
			writeError(w, http.StatusBadRequest, "label must be key=value")
			return
		}
		want = append(want, [2]string{key, value})
	}

	sandboxes := h.engine.ListSandboxes()
	resp := make([]sandboxResponse, 0, len(sandboxes))
next:
	for _, s := range sandboxes {
		for _, l := range want {
			if value, ok := s.Config.Labels[l[0]]; !ok || value != l[1] {
				continue next
			}
		}
		resp = append(resp, toSandboxResponse(s))
	}
	writeJSON(w, http.StatusOK, resp)
}

// Get handles GET /api/v1/sandboxes/{id}.
func (h *SandboxHandler) Get(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sandbox, err := h.engine.GetSandbox(id)
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		h.logger.Error("failed to get sandbox", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to get sandbox")
		return
	}
	// Info first: it also records a container that exited on its own, so the
	// status answered below is the live one. The IP is best-effort (absent on
	// stopped sandboxes or non-routable hosts).
	info, ierr := h.engine.Info(r.Context(), id)
	resp := toSandboxResponse(sandbox)
	if ierr == nil {
		resp.IP = info.IP
	}
	writeJSON(w, http.StatusOK, resp)
}

// Delete handles DELETE /api/v1/sandboxes/{id}.
func (h *SandboxHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	err := h.engine.DestroySandbox(r.Context(), id)
	// An upload to S3 may have taken longer than the server's WriteTimeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(execWriteTimeout))
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		if errors.Is(err, engine.ErrArchiving) || errors.Is(err, engine.ErrBusy) {
			writeFailure(w, http.StatusConflict, err, err.Error())
			return
		}
		h.logger.Error("failed to destroy sandbox", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to destroy sandbox")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Stop handles POST /api/v1/sandboxes/{id}/stop.
func (h *SandboxHandler) Stop(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	err := h.engine.StopSandbox(r.Context(), id)
	// An upload to S3 may have taken longer than the server's WriteTimeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(execWriteTimeout))
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		if writeKeptError(w, err) {
			return
		}
		h.logger.Error("failed to stop sandbox", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to stop sandbox")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

// Start handles POST /api/v1/sandboxes/{id}/start.
func (h *SandboxHandler) Start(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := h.engine.StartSandbox(r.Context(), id); err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		if writeKeptError(w, err) {
			return
		}
		h.logger.Error("failed to start sandbox", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to start sandbox")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "running"})
}

type leaseRequest struct {
	TTLSeconds int `json:"ttl_seconds"`
}

// maxLeaseTTL bounds one lease: a caller that dies must not pin a sandbox.
const maxLeaseTTL = time.Hour

// Lease handles POST /api/v1/sandboxes/{id}/lease. While leased, the sandbox
// is neither archived nor reaped, whatever its traffic.
func (h *SandboxHandler) Lease(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req leaseRequest
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 || ttl > maxLeaseTTL {
		writeError(w, http.StatusBadRequest, "ttl_seconds must be between 1 and 3600")
		return
	}
	until, err := h.engine.LeaseSandbox(id, ttl)
	switch {
	case errors.Is(err, engine.ErrNotFound):
		writeError(w, http.StatusNotFound, "sandbox not found")
	case errors.Is(err, engine.ErrArchiving):
		writeFailure(w, http.StatusConflict, err, err.Error())
	case err != nil:
		h.logger.Error("failed to lease sandbox", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to lease sandbox")
	default:
		writeJSON(w, http.StatusOK, map[string]time.Time{"leased_until": until})
	}
}

// Archive handles POST /api/v1/sandboxes/{id}/archive[?force=true]. It saves
// the state to the sandbox's archive key and removes it; on success the
// sandbox is gone (404 from then on). A live lease answers 409 even with
// force; a held operation answers 409 only without it.
func (h *SandboxHandler) Archive(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	force := r.URL.Query().Get("force") == "true"
	err := h.engine.ArchiveSandbox(r.Context(), id, force)
	switch {
	case errors.Is(err, engine.ErrNotFound):
		writeError(w, http.StatusNotFound, "sandbox not found")
	case errors.Is(err, engine.ErrArchiving), errors.Is(err, engine.ErrBusy), errors.Is(err, engine.ErrInUse), errors.Is(err, engine.ErrNoState):
		writeFailure(w, http.StatusConflict, err, err.Error())
	case err != nil:
		h.logger.Error("failed to archive sandbox", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to archive sandbox")
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "archived"})
	}
}

// Drain handles POST /api/v1/drain. From now on every create, start and
// snapshot restore answers 409; count is how many containers still exist, and
// a host may be removed only when a drain answers count 0. Idempotent.
func (h *SandboxHandler) Drain(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"draining": true, "count": h.engine.Drain()})
}
