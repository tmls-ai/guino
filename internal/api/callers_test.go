package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

// Through the whole server: a page of another site creates nothing without API
// keys, and a header does not buy more guesses at a key.
func TestServer_StrangersAreHeldBack(t *testing.T) {
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	mock := enginetest.NewMockRuntime()
	eng := engine.NewEngine(mock, st, config.SandboxConfig{DefaultImage: "x", DefaultTimeout: time.Minute, MaxSandboxes: 5},
		config.S3Config{}, config.DefaultConfig().Resource, netpolicy.Policy{}, slog.Default())
	t.Cleanup(func() { eng.Shutdown(t.Context()) })
	cfg := config.DefaultConfig()

	r := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/v1/sandboxes", strings.NewReader(`{}`))
	r.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	NewServer(eng, mock, cfg, slog.Default()).httpServer.Handler.ServeHTTP(w, r)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Empty(t, mock.Created)

	cfg.Auth.Enabled, cfg.Auth.APIKeys = true, []string{"k"}
	h := NewServer(eng, mock, cfg, slog.New(slog.DiscardHandler)).httpServer.Handler
	answered := 0
	for i := range 200 {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
		r.RemoteAddr = "203.0.113.9:1"
		r.Header.Set("X-API-Key", "guess")
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusUnauthorized {
			answered++
		}
	}
	assert.Less(t, answered, 2*cfg.Server.RateLimitBurst)
}
