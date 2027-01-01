package middleware

import (
	"net/http"
	"strings"
)

// SameOrigin refuses requests that change something when a browser sends them
// for a page of another site. It guards a server without API keys, where such a
// page would need nothing else. Callers that are not browsers are not affected,
// nor is traffic to a sandbox's own app, whose page may be in a frame.
func SameOrigin(allowedOrigins []string) func(http.Handler) http.Handler {
	protection := http.NewCrossOriginProtection()
	protection.AddInsecureBypassPattern("/api/v1/sandboxes/{id}/proxy/")
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"origin not allowed"}`, http.StatusForbidden)
	}))
	for _, origin := range allowedOrigins {
		if strings.Contains(origin, "*") {
			return func(next http.Handler) http.Handler { return next } // any site is allowed on purpose
		}
		_ = protection.AddTrustedOrigin(origin) // one that is not an origin matches no browser either
	}
	return protection.Handler
}
