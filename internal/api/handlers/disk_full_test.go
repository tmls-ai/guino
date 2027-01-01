package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

// fullDisk refuses what the Docker runtime refuses when its disk is full.
type fullDisk struct {
	*enginetest.MockRuntime
	full bool
}

func (f *fullDisk) refusal() error { return fmt.Errorf("%w: 5 MB free", runtime.ErrDiskFull) }

func (f *fullDisk) Create(ctx context.Context, id string, cfg runtime.SandboxConfig) error {
	if f.full {
		return f.refusal()
	}
	return f.MockRuntime.Create(ctx, id, cfg)
}

func (f *fullDisk) Snapshot(ctx context.Context, id, name string) (*runtime.SnapshotInfo, error) {
	if f.full {
		return nil, f.refusal()
	}
	return f.MockRuntime.Snapshot(ctx, id, name)
}

// A nearly full disk is a 503 that says what to do, for a new sandbox, a
// snapshot and a restored one. A refused sandbox takes no slot.
func TestNearlyFullDiskAnswers503(t *testing.T) {
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	rt := &fullDisk{MockRuntime: enginetest.NewMockRuntime()}
	eng := engine.NewEngine(rt, st, config.SandboxConfig{DefaultImage: "x", DefaultTimeout: time.Minute, MaxSandboxes: 2},
		config.S3Config{}, config.DefaultConfig().Resource, netpolicy.Policy{}, slog.Default())
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	snap, err := eng.Snapshot(context.Background(), sb.ID, "s")
	require.NoError(t, err)

	sandboxes, snapshots := NewSandboxHandler(eng, slog.Default()), NewSnapshotHandler(eng, slog.Default())
	r := chi.NewRouter()
	r.Post("/sandboxes", sandboxes.Create)
	r.Post("/sandboxes/{id}/snapshots", snapshots.Create)
	r.Post("/snapshots/{snapshotId}/restore", snapshots.Restore)
	post := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return w
	}

	rt.full = true
	for path, body := range map[string]string{
		"/sandboxes":                         `{}`,
		"/sandboxes/" + sb.ID + "/snapshots": `{"name":"t"}`,
		"/snapshots/" + snap.ID + "/restore": ``,
	} {
		w := post(path, body)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, path)
		assert.Contains(t, w.Body.String(), "free some space first", path)
	}
	rt.full = false
	assert.Equal(t, http.StatusCreated, post("/sandboxes", `{}`).Code, "the slots of the refused ones are free again")
}
