package api

import (
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
)

// Each reference page names every route of the server and no other.
func TestDocsNameEveryRoute(t *testing.T) {
	param := regexp.MustCompile(`\{[^}]*\}`)
	r := chi.NewRouter()
	RegisterRoutes(r, nil, nil, config.DefaultConfig(), slog.Default())
	var served []string
	require.NoError(t, chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// The proxy takes every method; the pages describe it in words.
		if !regexp.MustCompile(`/proxy/`).MatchString(route) {
			served = append(served, method+" "+param.ReplaceAllString(route, "{}"))
		}
		return nil
	}))
	slices.Sort(served)

	documented := regexp.MustCompile("(GET|POST|PUT|DELETE) +(/api/v1/[^\\s?`|\\[]*)")
	for _, page := range []string{"docs/rest-api.md", "api-reference.md", "zh-CN/api-reference.md"} {
		t.Run(page, func(t *testing.T) {
			text, err := os.ReadFile("../../docs/" + page)
			require.NoError(t, err)
			var named []string
			for _, m := range documented.FindAllStringSubmatch(string(text), -1) {
				named = append(named, m[1]+" "+param.ReplaceAllString(m[2], "{}"))
			}
			slices.Sort(named)
			named = slices.Compact(named)
			for _, route := range served {
				if !slices.Contains(named, route) {
					t.Errorf("missing: %s", route)
				}
			}
			for _, route := range named {
				if !slices.Contains(served, route) {
					t.Errorf("the server has no %s", route)
				}
			}
		})
	}
}
