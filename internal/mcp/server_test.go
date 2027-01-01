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

// A message the server cannot take gets an error with a null id, and the ones
// after it still work.
func TestRun_KeepsServingAfterABadMessage(t *testing.T) {
	ping := `{"jsonrpc":"2.0","id":7,"method":"ping"}`
	pong := `{"jsonrpc":"2.0","id":7,"result":{}}`
	for name, tc := range map[string]struct{ in, want string }{
		"too long":   {strings.Repeat("x", maxMessage+1), `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"message exceeds 10 MB"}}`},
		"not JSON":   {"nope", `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,`},
		"empty line": {"", pong},
		"largest":    {ping + strings.Repeat(" ", maxMessage-len(ping)-1), pong},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			s := NewServer(nil, slog.Default())
			s.in, s.out = strings.NewReader(tc.in+"\n"+ping), &out // the last line has no newline
			require.NoError(t, s.Run(context.Background()))
			assert.True(t, strings.HasPrefix(out.String(), tc.want), out.String())
			assert.True(t, strings.HasSuffix(out.String(), pong+"\n"), out.String())
		})
	}
}

// Without content nothing is written: the file would be emptied.
func TestWriteFile_NeedsContent(t *testing.T) {
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	mock := enginetest.NewMockRuntime()
	eng := engine.NewEngine(mock, st, config.SandboxConfig{DefaultImage: "x", DefaultTimeout: time.Minute, MaxSandboxes: 5},
		config.S3Config{}, config.DefaultConfig().Resource, netpolicy.Policy{}, slog.Default())
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	written := 0
	mock.FileFn = func(string) error { written++; return nil }
	write := toolWriteFile(NewServer(eng, slog.Default())).Handler

	for _, args := range []string{"", `,"contents":"a"`, `,"content":null`} {
		_, err := write(context.Background(), json.RawMessage(fmt.Sprintf(`{"sandbox_id":%q,"path":"/a"%s}`, sb.ID, args)))
		assert.ErrorContains(t, err, "content is required", args)
	}
	assert.Zero(t, written)
	_, err = write(context.Background(), json.RawMessage(fmt.Sprintf(`{"sandbox_id":%q,"path":"/a","content":""}`, sb.ID)))
	require.NoError(t, err)
	assert.Equal(t, 1, written)
}
