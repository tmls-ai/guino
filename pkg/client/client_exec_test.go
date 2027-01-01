package client

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A command is waited for as long as the server lets it run, unless the caller
// chose a timeout for the client.
func TestClient_ExecTimeout(t *testing.T) {
	c := New("http://x")
	for timeout, want := range map[int]time.Duration{
		0:   390 * time.Second,
		10:  120 * time.Second,
		200: 290 * time.Second,
		900: 390 * time.Second,
	} {
		require.Equal(t, want, c.forExec(timeout).httpClient.Timeout, "timeout %d", timeout)
	}
	require.Equal(t, 120*time.Second, c.httpClient.Timeout, "other calls keep theirs")

	c = New("http://x", WithHTTPClient(&http.Client{Timeout: 10 * time.Second}))
	require.Equal(t, 10*time.Second, c.forExec(200).httpClient.Timeout)
}
