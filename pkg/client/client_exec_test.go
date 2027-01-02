package client

import (
	"context"
	"net/http"
	"net/http/httptest"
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

// A large file may take as long as the server lets it.
func TestClient_FileTimeout(t *testing.T) {
	var got time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := New(srv.URL)
	c.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		end, _ := r.Context().Deadline()
		got = time.Until(end)
		return http.DefaultTransport.RoundTrip(r)
	})
	_, err := c.ReadFile(context.Background(), "a", "/x")
	require.NoError(t, err)
	require.Greater(t, got, 14*time.Minute)
	require.NoError(t, c.WriteFile(context.Background(), "a", "/x", nil))
	require.Greater(t, got, 14*time.Minute)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
