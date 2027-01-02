package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tmls-ai/guino/internal/config"
)

// With API keys on, the dashboard page loads without one, the API does not, and
// the page has a way to send the key that does not outlive the tab.
func TestDashboardWithAuth(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Auth.Enabled = true
	cfg.Auth.APIKeys = []string{"k"}
	s := NewServer(nil, nil, cfg, slog.Default())
	t.Cleanup(s.rateLimiter.Close)

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	if w := get("/api/v1/sandboxes"); w.Code != http.StatusUnauthorized {
		t.Errorf("list without a key: %d, want 401", w.Code)
	}
	page := get("/")
	if page.Code != http.StatusOK {
		t.Fatalf("dashboard without a key: %d, want 200", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{"X-API-Key", "sessionStorage"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard does not use %s", want)
		}
	}
	for _, not := range []string{"localStorage.", "innerHTML"} {
		if strings.Contains(body, not) {
			t.Errorf("dashboard uses %s", not)
		}
	}
}
