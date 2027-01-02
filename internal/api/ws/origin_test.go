package ws

import (
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The WebSocket takes the same origins as the rest of the API, patterns included.
func TestExecHandler_Origins(t *testing.T) {
	h := NewExecHandler(nil, slog.Default(), []string{"http://allowed.example", "https://*.pattern.example"})
	for origin, want := range map[string]bool{
		"":                                  true, // not a browser
		"http://allowed.example":            true,
		"https://a.pattern.example":         true,
		"https://a.pattern.example.evil.io": false,
		"http://a.pattern.example":          false,
		"http://evil.example":               false,
	} {
		r := httptest.NewRequest("GET", "/exec/ws", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		assert.Equal(t, want, h.upgrader.CheckOrigin(r), origin)
	}
}
