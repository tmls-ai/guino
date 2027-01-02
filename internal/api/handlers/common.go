package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
)

var (
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"
)

// ServerFeatures advertises optional server capabilities to clients. It is a
// capability hint only — NOT an authentication or authorization signal. SDKs
// use it lazily to fail fast against servers that predate a feature. Keep the
// tokens stable; they are part of the public API surface.
var ServerFeatures = []string{"network_mode", "start", "file_stat", "sandbox_ip", "writable_rootfs", "sessions", "port_proxy", "host_binds", "egress_profile", "lease", "archive", "drain", "labels", "keep", "label_filter", "exec_kill_on_timeout"}

// SetVersion sets the build version info.
func SetVersion(v, c, b string) {
	version = v
	commit = c
	buildDate = b
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeFailure(w, status, nil, msg)
}

// errorCodes are the stable names of errors, part of the public API: a program
// tells them apart by these and not by the text. ErrContainerMissing and
// ErrArchiving wrap ErrNotRunning, so they stand first.
var errorCodes = []struct {
	err  error
	code string
}{
	{engine.ErrContainerMissing, "container_missing"},
	{engine.ErrArchiving, "archiving"},
	{engine.ErrNotRunning, "not_running"},
	{engine.ErrBusy, "busy"},
	{engine.ErrInUse, "in_use"},
	{engine.ErrNoState, "no_state"},
	{runtime.ErrContainerNotRunning, "not_running"},
	{engine.ErrNotUploaded, "upload_failed"},
	{engine.ErrDraining, "draining"},
	{engine.ErrLimitReached, "sandbox_limit"},
	{engine.ErrPressureTooHigh, "memory_pressure"},
	{runtime.ErrDiskFull, "disk_full"},
	{runtime.ErrImageNotFound, "image_missing"},
	{runtime.ErrExecTimeout, "exec_timeout"},
	{engine.ErrNameTaken, "name_taken"},
	{engine.ErrRestoreKeyNotFound, "restore_key_not_found"},
	{engine.ErrHostBindRejected, "invalid_input"},
}

// errorCode is the code of an answer: that of the error behind it, else the one
// its status stands for. Empty when the failure has no name.
func errorCode(status int, err error) string {
	for _, c := range errorCodes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	switch status {
	case http.StatusBadRequest:
		return "invalid_input"
	case http.StatusNotFound:
		return "not_found"
	}
	return ""
}

// writeFailure is writeError for a failure whose cause is at hand.
func writeFailure(w http.ResponseWriter, status int, cause error, msg string) {
	body := map[string]string{"error": msg}
	if code := errorCode(status, cause); code != "" {
		body["code"] = code
	}
	writeJSON(w, status, body)
}

const maxJSONBodySize = 1 * 1024 * 1024 // 1MB

func readJSON(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, maxJSONBodySize)
	return json.NewDecoder(r.Body).Decode(v)
}

// writeBodyError answers a body that readJSON refused.
func writeBodyError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1MB limit")
		return
	}
	writeError(w, http.StatusBadRequest, "invalid request body")
}

// HealthHandler creates a health check handler that verifies Docker connectivity.
func HealthHandler(rt runtime.Runtime) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		if err := rt.Ping(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"status": "unhealthy",
				"reason": "runtime unavailable",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":   "ok",
			"features": ServerFeatures,
		})
	}
}

// Version returns server version info.
func Version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":    version,
		"commit":     commit,
		"build_date": buildDate,
		"features":   ServerFeatures,
	})
}

// writeAdmissionError answers a refused admission: 409 draining, 429 at the
// sandbox limit, 503 under memory pressure or when the disk is nearly full. A
// caller treats all of them as "pick another host". Reports whether it wrote a response.
func writeAdmissionError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, engine.ErrDraining):
		writeFailure(w, http.StatusConflict, err, "draining")
	case errors.Is(err, engine.ErrLimitReached):
		writeFailure(w, http.StatusTooManyRequests, err, "maximum sandbox limit reached")
	case errors.Is(err, engine.ErrPressureTooHigh):
		writeFailure(w, http.StatusServiceUnavailable, err, "host under critical memory pressure")
	case errors.Is(err, runtime.ErrDiskFull):
		writeFailure(w, http.StatusServiceUnavailable, err, err.Error())
	default:
		return false
	}
	return true
}

// RequireAuth refuses a host-control route (lease, archive, drain) on a server
// without authentication, as host binds are refused: anything that reaches
// the port could otherwise empty or pin a host.
func RequireAuth(enabled bool, h http.HandlerFunc) http.HandlerFunc {
	if enabled {
		return h
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusForbidden, "this route requires auth.enabled")
	}
}

// writeKeptError answers an operation on a sandbox that is not running, or on a
// kept one that could not start again: 409 when it is stopped, its container is
// gone or another operation does not end, else the admission answers. Reports
// whether it wrote a response.
func writeKeptError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, engine.ErrContainerMissing):
		writeFailure(w, http.StatusConflict, err, engine.ErrContainerMissing.Error())
	case errors.Is(err, engine.ErrBusy), errors.Is(err, engine.ErrArchiving):
		writeFailure(w, http.StatusConflict, err, err.Error())
	case errors.Is(err, engine.ErrNotUploaded):
		writeFailure(w, http.StatusBadGateway, err, engine.ErrNotUploaded.Error())
	case errors.Is(err, engine.ErrNotRunning), errors.Is(err, runtime.ErrContainerNotRunning):
		writeFailure(w, http.StatusConflict, err, "sandbox is not running")
	default:
		return writeAdmissionError(w, err)
	}
	return true
}
