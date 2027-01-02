package ws

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"

	"github.com/tmls-ai/guino/internal/api/middleware"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
)

// ExecHandler handles WebSocket streaming exec.
type ExecHandler struct {
	engine   *engine.Engine
	logger   *slog.Logger
	upgrader websocket.Upgrader
}

// NewExecHandler creates a new WebSocket ExecHandler.
func NewExecHandler(eng *engine.Engine, logger *slog.Logger, allowedOrigins []string) *ExecHandler {
	h := &ExecHandler{engine: eng, logger: logger}
	h.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			// Non-browser clients (curl, SDKs) don't send Origin.
			return origin == "" || middleware.OriginAllowed(allowedOrigins, origin)
		},
	}
	return h
}

type wsExecRequest struct {
	Cmd     []string          `json:"cmd"`
	Env     map[string]string `json:"env,omitempty"`
	WorkDir string            `json:"workdir,omitempty"`
	Timeout int               `json:"timeout,omitempty"`

	KillOnTimeout bool `json:"kill_on_timeout,omitempty"`
}

type wsExecMessage struct {
	Type string `json:"type"` // "stdout", "stderr", "exit", "error"
	Data string `json:"data"`
	// Killed answers kill_on_timeout on the "error" message of a timeout.
	Killed *bool `json:"killed,omitempty"`
}

// Handle upgrades HTTP to WebSocket and streams exec output.
func (h *ExecHandler) Handle(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.logger.Error("websocket upgrade failed", "error", err)
		return
	}
	defer func() {
		// Without a close frame clients report a finished command as a lost connection.
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		_ = conn.Close()
	}()

	// Read the exec request from first message
	var req wsExecRequest
	if err := conn.ReadJSON(&req); err != nil {
		_ = conn.WriteJSON(wsExecMessage{Type: "error", Data: "invalid request"})
		return
	}

	if len(req.Cmd) == 0 {
		_ = conn.WriteJSON(wsExecMessage{Type: "error", Data: "cmd is required"})
		return
	}

	const maxExecTimeout = 5 * time.Minute

	opts := runtime.ExecOpts{
		Cmd:     req.Cmd,
		Env:     req.Env,
		WorkDir: req.WorkDir,

		KillOnTimeout: req.KillOnTimeout,
	}
	if req.Timeout > 0 {
		opts.Timeout = time.Duration(req.Timeout) * time.Second
		if opts.Timeout > maxExecTimeout {
			opts.Timeout = maxExecTimeout
		}
	}

	stream, err := h.engine.ExecStream(r.Context(), id, opts)
	if err != nil {
		h.logger.Error("exec stream failed", "sandbox", id, "error", err)
		msg := "failed to start command"
		if errors.Is(err, engine.ErrContainerMissing) {
			msg = engine.ErrContainerMissing.Error()
		}
		_ = conn.WriteJSON(wsExecMessage{Type: "error", Data: msg})
		return
	}
	defer func() { _ = stream.Close() }()

	// The client sends nothing after the request, so this read only returns when
	// it disconnects. Closing the stream then ends Recv and releases the sandbox's
	// hold, even for a command that never prints and has no timeout.
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				_ = stream.Close()
				return
			}
		}
	}()

	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			h.logger.Error("exec stream recv failed", "sandbox", id, "error", err)
			_ = conn.WriteJSON(wsExecMessage{Type: "error", Data: "stream error"})
			break
		}

		data, _ := json.Marshal(wsExecMessage{Type: msg.Type, Data: msg.Data, Killed: msg.Killed})
		if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
			break
		}
	}
}
