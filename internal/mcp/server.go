package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"

	"github.com/tmls-ai/guino/internal/engine"
)

const (
	protocolVersion = "2024-11-05"
	serverName      = "guino"
	serverVersion   = "0.1.0" // x-release-please-version
	// maxCalls is how many tool calls run at once; the rest wait their turn.
	maxCalls = 16
)

// JSONRPCRequest represents an incoming JSON-RPC 2.0 request.
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// JSONRPCResponse represents an outgoing JSON-RPC 2.0 response.
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// JSONRPCNotification represents an outgoing JSON-RPC 2.0 notification (no id).
type JSONRPCNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// RPCError represents a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Standard JSON-RPC error codes.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

// Server is a stdio-based MCP server that bridges JSON-RPC messages to the engine.
type Server struct {
	engine *engine.Engine
	logger *slog.Logger
	tools  []ToolDef

	in  io.Reader
	out io.Writer
	mu  sync.Mutex // protects writes to out

	slots  chan struct{}  // one per running tool call
	calls  sync.WaitGroup // tool calls not yet returned
	callMu sync.Mutex     // protects the two maps below
	cancel map[string]context.CancelFunc
	owned  map[string]bool // sandboxes this session created
}

// NewServer creates a new MCP server with the given engine.
func NewServer(eng *engine.Engine, logger *slog.Logger) *Server {
	s := &Server{
		engine: eng,
		logger: logger,
		in:     os.Stdin,
		out:    os.Stdout,
		slots:  make(chan struct{}, maxCalls),
		cancel: make(map[string]context.CancelFunc),
		owned:  make(map[string]bool),
	}
	s.tools = registerTools(s)
	return s
}

// Run starts the server, reading from stdin and writing to stdout.
// It blocks until the input stream is closed or the context is cancelled, then
// cancels the calls still running and waits for them.
func (s *Server) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer s.calls.Wait()
	defer cancel()

	// Read aside: a blocked read must not keep a cancelled context waiting.
	type message struct {
		line    []byte
		tooLong bool
		err     error
	}
	messages := make(chan message)
	go func() {
		in := bufio.NewReaderSize(s.in, 64*1024)
		for {
			line, tooLong, err := readLine(in)
			select {
			case messages <- message{line, tooLong, err}:
			case <-ctx.Done():
				return
			}
			// A last line without a newline comes with its EOF: read once
			// more, so the EOF also arrives on its own.
			if err != nil && len(line) == 0 && !tooLong {
				return
			}
		}
	}()

	for {
		var line []byte
		var tooLong bool
		var err error
		select {
		case m := <-messages:
			line, tooLong, err = m.line, m.tooLong, m.err
		case <-ctx.Done():
			return ctx.Err()
		}
		if err != nil && err != io.EOF {
			return fmt.Errorf("reading stdin: %w", err)
		}
		if tooLong {
			s.sendError(nil, codeInvalidRequest, "message exceeds 10 MB")
			continue
		}
		if len(line) == 0 {
			if err == io.EOF {
				return nil
			}
			continue
		}

		var req JSONRPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			s.sendError(nil, codeParseError, "parse error: "+err.Error())
			continue
		}

		s.handleRequest(ctx, &req)
	}
}

// Close ends the session after Run has returned: it destroys the sandboxes the
// session created, except kept ones, and shuts the engine down.
func (s *Server) Close() {
	s.engine.ShutdownOwned(func(id string) bool {
		s.callMu.Lock()
		defer s.callMu.Unlock()
		return s.owned[id]
	})
}

// own records a sandbox this session created. The client never learns the ID
// from a cancelled call, so that one's sandbox is destroyed at once.
func (s *Server) own(ctx context.Context, id string) error {
	s.callMu.Lock()
	s.owned[id] = true
	s.callMu.Unlock()
	if ctx.Err() == nil {
		return nil
	}
	if err := s.engine.DestroySandbox(context.WithoutCancel(ctx), id); err != nil {
		s.logger.Warn("could not destroy the sandbox of a cancelled call", "id", id, "error", err)
	}
	return ctx.Err()
}

// maxMessage is the largest message the server takes.
const maxMessage = 10 * 1024 * 1024

// readLine returns the next line without surrounding space. A line over
// maxMessage is read to its end and dropped, so the one after it still works.
func readLine(r *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		part, err := r.ReadSlice('\n')
		if !tooLong {
			line = append(line, part...)
		}
		if len(line) > maxMessage {
			line, tooLong = nil, true
		}
		if err != bufio.ErrBufferFull {
			return bytes.TrimSpace(line), tooLong, err
		}
	}
}

func (s *Server) handleRequest(ctx context.Context, req *JSONRPCRequest) {
	// Notifications (no id) are fire-and-forget; we handle known ones silently.
	if req.ID == nil {
		s.handleNotification(req)
		return
	}

	switch req.Method {
	case "initialize":
		s.handleInitialize(req)
	case "tools/list":
		s.handleToolsList(req)
	case "tools/call":
		s.startCall(ctx, req)
	case "ping":
		s.sendResult(req.ID, map[string]any{})
	default:
		s.sendError(req.ID, codeMethodNotFound, "method not found: "+req.Method)
	}
}

func (s *Server) handleNotification(req *JSONRPCRequest) {
	switch req.Method {
	case "notifications/initialized":
		s.logger.Info("client initialized")
	case "notifications/cancelled":
		s.cancelCall(req.Params)
	default:
		s.logger.Debug("unknown notification", "method", req.Method)
	}
}

// startCall runs a tool call beside the others, so the next message is read at
// once. ponytail: waiting calls are not bounded, only the running ones.
func (s *Server) startCall(ctx context.Context, req *JSONRPCRequest) {
	ctx, cancel := context.WithCancel(ctx)
	id := string(req.ID)
	s.callMu.Lock()
	s.cancel[id] = cancel // before the next read, so its cancellation finds it
	s.callMu.Unlock()

	s.calls.Add(1)
	go func() {
		defer s.calls.Done()
		defer func() {
			s.callMu.Lock()
			delete(s.cancel, id)
			s.callMu.Unlock()
			cancel()
		}()
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		case <-ctx.Done():
			return
		}
		if ctx.Err() == nil {
			s.handleToolsCall(ctx, req)
		}
	}()
}

func (s *Server) cancelCall(raw json.RawMessage) {
	var params struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.Debug("unreadable cancellation", "error", err)
		return
	}
	s.callMu.Lock()
	defer s.callMu.Unlock()
	if cancel := s.cancel[string(params.RequestID)]; cancel != nil {
		cancel()
	}
}

// --- initialize ---

type initializeParams struct {
	ProtocolVersion string     `json:"protocolVersion"`
	ClientInfo      clientInfo `json:"clientInfo"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (s *Server) handleInitialize(req *JSONRPCRequest) {
	var params initializeParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.sendError(req.ID, codeInvalidParams, "invalid params: "+err.Error())
			return
		}
	}

	s.logger.Info("initializing",
		"client", params.ClientInfo.Name,
		"client_version", params.ClientInfo.Version,
		"protocol_version", params.ProtocolVersion,
	)

	result := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    serverName,
			"version": serverVersion,
		},
	}

	s.sendResult(req.ID, result)
}

// --- tools/list ---

func (s *Server) handleToolsList(req *JSONRPCRequest) {
	toolList := make([]map[string]any, 0, len(s.tools))
	for _, t := range s.tools {
		toolList = append(toolList, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": t.InputSchema,
		})
	}

	s.sendResult(req.ID, map[string]any{
		"tools": toolList,
	})
}

// --- tools/call ---

type toolsCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *Server) handleToolsCall(ctx context.Context, req *JSONRPCRequest) {
	var params toolsCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		s.sendError(req.ID, codeInvalidParams, "invalid params: "+err.Error())
		return
	}

	// Find the tool.
	var handler ToolHandler
	for _, t := range s.tools {
		if t.Name == params.Name {
			handler = t.Handler
			break
		}
	}
	if handler == nil {
		s.sendError(req.ID, codeInvalidParams, "unknown tool: "+params.Name)
		return
	}

	// Call the handler.
	result, err := handler(ctx, params.Arguments)
	// A cancelled call gets no answer, and at the end of the session nobody
	// is left to read one.
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		s.sendResult(req.ID, map[string]any{
			"content": []map[string]any{
				{
					"type": "text",
					"text": fmt.Sprintf("Error: %s", err.Error()),
				},
			},
			"isError": true,
		})
		return
	}

	s.sendResult(req.ID, map[string]any{
		"content": []map[string]any{
			{
				"type": "text",
				"text": result,
			},
		},
	})
}

// --- transport helpers ---

func (s *Server) sendResult(id json.RawMessage, result any) {
	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
	s.writeJSON(resp)
}

func (s *Server) sendError(id json.RawMessage, code int, message string) {
	if id == nil {
		id = json.RawMessage("null") // required when the id could not be read
	}
	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: message,
		},
	}
	s.writeJSON(resp)
}

func (s *Server) writeJSON(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		s.logger.Error("failed to marshal response", "error", err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	data = append(data, '\n')
	if _, err := s.out.Write(data); err != nil {
		s.logger.Error("failed to write response", "error", err)
	}
}
