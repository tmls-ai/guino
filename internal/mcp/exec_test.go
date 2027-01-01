package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

// A command over MCP always has an end, and one that runs out of time is a tool
// error with the output so far.
func TestExec_Timeout(t *testing.T) {
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	mock := enginetest.NewMockRuntime()
	eng := engine.NewEngine(mock, st, config.SandboxConfig{DefaultImage: "x", DefaultTimeout: time.Minute, MaxSandboxes: 5},
		config.S3Config{}, config.DefaultConfig().Resource, netpolicy.Policy{}, slog.Default())
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)

	var got time.Duration
	mock.ExecFn = func(_ context.Context, _ string, opts runtime.ExecOpts) (*runtime.ExecResult, error) {
		got = opts.Timeout
		return &runtime.ExecResult{Stdout: "half", Stderr: "way"}, fmt.Errorf("exec: %w", runtime.ErrExecTimeout)
	}
	for args, want := range map[string]time.Duration{
		"":                5 * time.Minute,
		`,"timeout":2`:    2 * time.Second,
		`,"timeout":9999`: 5 * time.Minute,
	} {
		var out bytes.Buffer
		s := NewServer(eng, slog.Default())
		s.in = strings.NewReader(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"exec","arguments":{"sandbox_id":%q,"cmd":["x"]%s}}}`+"\n", sb.ID, args))
		s.out = &out
		require.NoError(t, s.Run(context.Background()))
		assert.Equal(t, want, got, args)

		var resp struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		require.NoError(t, json.Unmarshal(out.Bytes(), &resp), out.String())
		assert.True(t, resp.Result.IsError)
		require.Len(t, resp.Result.Content, 1)
		for _, part := range []string{runtime.ErrExecTimeout.Error(), "half", "way"} {
			assert.Contains(t, resp.Result.Content[0].Text, part)
		}
	}
}
