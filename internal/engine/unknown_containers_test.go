package engine

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

// A container that the store does not know is named at start and not touched.
func TestRestoreNamesContainersTheStoreDoesNotKnow(t *testing.T) {
	start := func(listed ...runtime.SandboxInfo) string {
		mock := enginetest.NewMockRuntime()
		mock.Listed = listed
		st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "test.db"))
		require.NoError(t, err)
		defer func() { _ = st.Close() }()
		require.NoError(t, st.SaveSandbox(&store.SandboxRecord{ID: "known"}))
		var log bytes.Buffer
		eng := NewEngine(mock, st, config.SandboxConfig{}, config.S3Config{}, config.DefaultConfig().Resource,
			netpolicy.Policy{}, slog.New(slog.NewTextHandler(&log, nil)))
		assert.Empty(t, mock.Removed)
		eng.Shutdown(context.Background())
		return log.String()
	}
	known := runtime.SandboxInfo{ID: "known", Name: "den-known"}
	assert.NotContains(t, start(known), "not in this store")
	assert.Contains(t, start(known, runtime.SandboxInfo{ID: "lost", Name: "den-lost"}), "count=1 containers=[den-lost]")
}
