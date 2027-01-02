package middleware

import (
	"net/http"
	"strings"
)

// OriginAllowed reports whether origin is on the list. An allowed origin may have
// one "*", as for CORS.
func OriginAllowed(allowedOrigins []string, origin string) bool {
	origin = strings.ToLower(origin)
	for _, o := range allowedOrigins {
		prefix, suffix, wildcard := strings.Cut(strings.ToLower(o), "*")
		if origin == prefix && !wildcard ||
			wildcard && len(origin) >= len(prefix)+len(suffix) && strings.HasPrefix(origin, prefix) && strings.HasSuffix(origin, suffix) {
			return true
		}
	}
	return false
}

// SameOrigin refuses requests that change something when a browser sends them
// for a page of a site that is not allowed. It guards a server without API
// keys, where such a page would need nothing else. Callers that are not
// browsers are not affected, nor is traffic to a sandbox's own app, whose page
// may be in a frame.
func SameOrigin(allowedOrigins []string) func(http.Handler) http.Handler {
	protection := http.NewCrossOriginProtection()
	protection.AddInsecureBypassPattern("/api/v1/sandboxes/{id}/proxy/")
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"origin not allowed"}`, http.StatusForbidden)
	}))
	return func(next http.Handler) http.Handler {
		protected := protection.Handler(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if origin := r.Header.Get("Origin"); origin != "" && OriginAllowed(allowedOrigins, origin) {
				next.ServeHTTP(w, r)
				return
			}
			protected.ServeHTTP(w, r)
		})
	}
}
