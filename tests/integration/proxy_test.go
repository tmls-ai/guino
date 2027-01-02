//go:build integration

package integration

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/api"
	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/runtime"
)

// wsServer answers one WebSocket handshake, says hello and keeps what it gets.
const wsServer = `while read -r line; do
	line=$(printf %s "$line" | tr -d '\r')
	case "$line" in [Ss]ec-[Ww]eb[Ss]ocket-[Kk]ey:*) key=${line#*: };; esac
	[ -n "$line" ] || break
done
accept=$(printf %s "${key}258EAFA5-E914-47DA-95CA-C5AB0DC85B11" | sha1sum | cut -d' ' -f1 | sed 's/../\\x&/g')
printf 'HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n' "$(printf "$accept" | base64)"
printf '\201\005hello'
cat > /tmp/got`

// The port proxy carries HTTP and WebSocket to a server in the sandbox, and
// keeps the API key to itself.
func TestIntegration_ProxyHTTPAndWebSocket(t *testing.T) {
	eng := newNetEngine(t, runtime.NetworkModeBridge)
	cfg := config.DefaultConfig()
	cfg.Auth.Enabled, cfg.Auth.APIKeys = true, []string{"test-key"}
	router := chi.NewRouter()
	api.RegisterRoutes(router, eng, nil, cfg, slog.Default())
	srv := httptest.NewServer(router)
	defer srv.Close()

	sb, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{WritableRootfs: true})
	require.NoError(t, err)
	res := sh(t, eng, sb.ID, `mkdir -p /www/cgi-bin && cat > /www/cgi-bin/show <<'EOF'
#!/bin/sh
printf 'Content-Type: text/plain\r\n\r\n'
echo "query=$QUERY_STRING key=$HTTP_X_API_KEY probe=$HTTP_X_PROBE body=$(head -c "${CONTENT_LENGTH:-0}")"
EOF
chmod +x /www/cgi-bin/show && httpd -p 8080 -h /www`)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	_, err = eng.Exec(context.Background(), sb.ID, runtime.ExecOpts{Cmd: []string{"sh", "-c",
		`printf %s "$1" > /tmp/ws.sh && (nc -l -p 8081 -e sh /tmp/ws.sh >/dev/null 2>&1 &)`, "sh", wsServer}})
	require.NoError(t, err)

	base := srv.URL + "/api/v1/sandboxes/" + sb.ID + "/proxy/"
	req, err := http.NewRequest(http.MethodPost, base+"8080/cgi-bin/show?a=b%20c", strings.NewReader("sent"))
	require.NoError(t, err)
	req.Header.Set("X-API-Key", "test-key")
	req.Header.Set("X-Probe", "yes")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "query=a=b%20c key= probe=yes body=sent\n", string(body))

	// gorilla checks the handshake, so the answer came from the server inside.
	// It may still be starting, which is a 502.
	var ws *websocket.Conn
	require.Eventually(t, func() bool {
		ws, resp, err = websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(base, "http")+"8081/", http.Header{"X-API-Key": {"test-key"}})
		return err == nil || resp == nil || resp.StatusCode != http.StatusBadGateway
	}, 10*time.Second, 200*time.Millisecond)
	require.NoError(t, err)
	defer ws.Close()
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, msg, err := ws.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, "hello", string(msg))
	require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte("up")))
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		// Two bytes of header, four of mask, two of text.
		assert.Equal(c, "8\n", sh(t, eng, sb.ID, "wc -c < /tmp/got").Stdout)
	}, 5*time.Second, 100*time.Millisecond)
}
