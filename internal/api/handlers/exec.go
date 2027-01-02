package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
)

// ExecHandler handles command execution.
type ExecHandler struct {
	engine *engine.Engine
	logger *slog.Logger
}

// NewExecHandler creates a new ExecHandler.
func NewExecHandler(eng *engine.Engine, logger *slog.Logger) *ExecHandler {
	return &ExecHandler{engine: eng, logger: logger}
}

type execRequest struct {
	Cmd     []string          `json:"cmd"`
	Env     map[string]string `json:"env,omitempty"`
	WorkDir string            `json:"workdir,omitempty"`
	Timeout int               `json:"timeout,omitempty"` // seconds
	// KillOnTimeout ends the command in the sandbox when its time runs out.
	KillOnTimeout bool `json:"kill_on_timeout,omitempty"`
}

type execResponse struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	// Truncated: the output was longer than the server keeps, both streams together.
	Truncated bool `json:"truncated,omitempty"`
}

// execTimeoutResponse is the 408 of a command that ran out of time, with what
// it printed until then.
type execTimeoutResponse struct {
	Error     string `json:"error"`
	Code      string `json:"code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
	// Killed answers kill_on_timeout and is absent without it.
	Killed *bool `json:"killed,omitempty"`
}

// maxExecTimeout is the longest a synchronous exec may take, and what a request
// without a timeout gets.
const maxExecTimeout = 5 * time.Minute

// execWriteTimeout is how long the answer of an exec may take to send.
const execWriteTimeout = 2 * time.Minute

// Exec handles POST /api/v1/sandboxes/{id}/exec.
func (h *ExecHandler) Exec(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req execRequest
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}

	if len(req.Cmd) == 0 {
		writeError(w, http.StatusBadRequest, "cmd is required")
		return
	}

	opts := runtime.ExecOpts{
		Cmd:     req.Cmd,
		Env:     req.Env,
		WorkDir: req.WorkDir,
		Timeout: maxExecTimeout,

		KillOnTimeout: req.KillOnTimeout,
	}
	if req.Timeout > 0 && req.Timeout < int(maxExecTimeout/time.Second) {
		opts.Timeout = time.Duration(req.Timeout) * time.Second
	}

	result, err := h.engine.Exec(r.Context(), id, opts)
	// The server's WriteTimeout has been running since the request was read and
	// is shorter than a command may take. The answer gets that time from here on.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(execWriteTimeout))
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		if writeKeptError(w, err) {
			return
		}
		if errors.Is(err, runtime.ErrExecTimeout) {
			body := execTimeoutResponse{Error: runtime.ErrExecTimeout.Error(), Code: errorCode(http.StatusRequestTimeout, err)}
			if result != nil {
				body.Stdout, body.Stderr, body.Truncated = result.Stdout, result.Stderr, result.Truncated
				body.Error, body.Killed = runtime.TimeoutMessage(result.Killed), result.Killed
			}
			writeJSON(w, http.StatusRequestTimeout, body)
			return
		}
		h.logger.Error("exec failed", "sandbox", id, "error", err)
		writeError(w, http.StatusInternalServerError, "command execution failed")
		return
	}

	writeJSON(w, http.StatusOK, execResponse{
		ExitCode:  result.ExitCode,
		Stdout:    result.Stdout,
		Stderr:    result.Stderr,
		Truncated: result.Truncated,
	})
}
