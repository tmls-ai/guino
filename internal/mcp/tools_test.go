package mcp

import (
	"encoding/json"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

// The tool text names the image the operator configured, and does not send the
// agent after images that may not be on the machine.
func TestCreateSandboxTool_NamesTheDefaultImage(t *testing.T) {
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	eng := engine.NewEngine(enginetest.NewMockRuntime(), st, config.SandboxConfig{DefaultImage: "my/image:1"},
		config.S3Config{}, config.DefaultConfig().Resource, netpolicy.Policy{}, slog.Default())
	t.Cleanup(func() { eng.Shutdown(t.Context()) })

	tool := toolCreateSandbox(NewServer(eng, slog.Default()))
	schema, err := json.Marshal(tool.InputSchema)
	require.NoError(t, err)
	for _, text := range []string{tool.Description, string(schema)} {
		assert.Contains(t, text, "my/image:1")
		for _, other := range []string{"python:", "node:", "ubuntu:"} {
			assert.NotContains(t, text, other)
		}
	}
	assert.Contains(t, tool.Description, "never pulls")
}
