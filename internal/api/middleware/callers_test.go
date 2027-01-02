package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestClientIP(t *testing.T) {
	for _, c := range []struct{ name, peer, forwarded, realIP, want string }{
		{"direct", "203.0.113.9:1", "", "", "203.0.113.9"},
		{"a stranger's headers", "203.0.113.9:1", "198.51.100.1", "198.51.100.2", "203.0.113.9"},
		{"behind a proxy here", "127.0.0.1:1", "198.51.100.1", "", "198.51.100.1"},
		{"behind a proxy here that sets the other one", "127.0.0.1:1", "", "198.51.100.2", "198.51.100.2"},
		{"a sandbox's headers", "172.18.0.5:1", "198.51.100.1", "198.51.100.2", "172.18.0.5"},
		{"an entry the client wrote itself", "[::1]:1", "10.9.9.9, 198.51.100.1", "", "198.51.100.1"},
		{"not an address", "127.0.0.1:1", "unknown", "", "127.0.0.1"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.peer
		r.Header.Set("X-Forwarded-For", c.forwarded)
		r.Header.Set("X-Real-IP", c.realIP)
		assert.Equal(t, c.want, clientIP(r), c.name)
	}
}

func TestSameOrigin(t *testing.T) {
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	h := SameOrigin([]string{"https://app.example"})(ok)
	const create, proxied = "http://localhost:8080/api/v1/sandboxes", "http://localhost:8080/api/v1/sandboxes/a/proxy/80/form"
	for _, c := range []struct {
		name, method, url, origin, site string
		want                            int
	}{
		{"another site", "POST", create, "https://evil.example", "cross-site", 403},
		{"another site, old browser", "POST", create, "https://evil.example", "", 403},
		{"another site deletes", "DELETE", create + "/a", "https://evil.example", "cross-site", 403},
		{"another site reads", "GET", create, "https://evil.example", "cross-site", 200},
		{"not a browser", "POST", create, "", "", 200},
		{"own page", "POST", create, "http://localhost:8080", "same-origin", 200},
		{"own page, plain http", "POST", create, "http://localhost:8080", "", 200},
		{"allowed origin", "POST", create, "https://app.example", "cross-site", 200},
		{"app in a framed preview", "POST", proxied, "null", "cross-site", 200},
	} {
		r := httptest.NewRequest(c.method, c.url, nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		assert.Equal(t, c.want, w.Code, c.name)
	}

	for _, c := range []struct {
		allowed, origin string
		want            int
	}{
		{"*", "https://any.example", 200},
		{"https://*.example", "https://any.example", 200},
		{"https://*.example", "https://evil.test", 403},
		{"HTTPS://App.example", "https://app.example", 200},
		{"null", "null", 200},
		{"", "https://evil.test", 403},
	} {
		r := httptest.NewRequest(http.MethodPost, create, nil)
		r.Header.Set("Origin", c.origin)
		w := httptest.NewRecorder()
		SameOrigin([]string{c.allowed})(ok).ServeHTTP(w, r)
		assert.Equal(t, c.want, w.Code, "%q for %q", c.origin, c.allowed)
	}
}

// Clients behind a proxy on this machine do not use up each other's limit.
func TestRateLimiterCountsClientsBehindAProxyApart(t *testing.T) {
	rl := NewRateLimiter(0.001, 1, 0, 0)
	defer rl.Close()
	h := rl.Middleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	call := func(client string) int {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
		r.RemoteAddr = "127.0.0.1:1"
		r.Header.Set("X-Forwarded-For", client)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	assert.Equal(t, http.StatusOK, call("198.51.100.1"))
	assert.Equal(t, http.StatusOK, call("198.51.100.2"))
	assert.Equal(t, http.StatusTooManyRequests, call("198.51.100.1"))
}
