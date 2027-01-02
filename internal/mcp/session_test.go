package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/engine/enginetest"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/netpolicy"
	"github.com/tmls-ai/guino/internal/store"
)

const wait = 5 * time.Second

// client talks to a running server over pipes, like an MCP client does.
type client struct {
	t     *testing.T
	s     *Server
	in    *io.PipeWriter
	lines chan string
	done  chan error
}

func startSession(t *testing.T, eng *engine.Engine) *client {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := NewServer(eng, slog.Default())
	s.in, s.out = inR, outW
	c := &client{t: t, s: s, in: inW, lines: make(chan string, 100), done: make(chan error, 1)}
	go func() {
		c.done <- s.Run(context.Background())
		_ = outW.Close()
	}()
	go func() {
		defer close(c.lines)
		for sc := bufio.NewScanner(outR); sc.Scan(); {
			c.lines <- sc.Text()
		}
	}()
	t.Cleanup(func() { _ = inW.Close() })
	return c
}

func (c *client) send(format string, args ...any) {
	c.t.Helper()
	_, err := fmt.Fprintf(c.in, format+"\n", args...)
	require.NoError(c.t, err)
}

func (c *client) call(id int, tool, args string) {
	c.t.Helper()
	c.send(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, tool, args)
}

// line returns the next answer, or "" when the server has ended.
func (c *client) line() string {
	c.t.Helper()
	select {
	case l := <-c.lines:
		return l
	case <-time.After(wait):
		c.t.Fatal("no answer")
		return ""
	}
}

// end closes stdin and waits for Run to return.
func (c *client) end() {
	c.t.Helper()
	require.NoError(c.t, c.in.Close())
	select {
	case err := <-c.done:
		require.NoError(c.t, err)
	case <-time.After(wait):
		c.t.Fatal("Run did not return")
	}
}

// create makes a sandbox through the tool and returns its id.
func (c *client) create(id int, args string) string {
	c.t.Helper()
	c.call(id, "create_sandbox", args)
	var resp struct {
		Result struct{ Content []struct{ Text string } }
	}
	var sb struct{ ID string }
	line := c.line()
	require.NoError(c.t, json.Unmarshal([]byte(line), &resp), line)
	require.Len(c.t, resp.Result.Content, 1, line)
	require.NoError(c.t, json.Unmarshal([]byte(resp.Result.Content[0].Text), &sb), line)
	return sb.ID
}

func newEngine(t *testing.T) (*engine.Engine, *enginetest.MockRuntime) {
	st, err := store.NewBoltStore(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	mock := enginetest.NewMockRuntime()
	eng := engine.NewEngine(mock, st, config.SandboxConfig{DefaultImage: "x", DefaultTimeout: time.Minute, MaxSandboxes: 50},
		config.S3Config{}, config.DefaultConfig().Resource, netpolicy.Policy{}, slog.Default())
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	return eng, mock
}

// hang makes every command run until its context ends.
func hang(mock *enginetest.MockRuntime) (started, stopped chan struct{}) {
	started, stopped = make(chan struct{}, 100), make(chan struct{}, 100)
	mock.ExecFn = func(ctx context.Context, _ string, _ runtime.ExecOpts) (*runtime.ExecResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		stopped <- struct{}{}
		return nil, ctx.Err()
	}
	return started, stopped
}

func receive(t *testing.T, ch chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(wait):
		t.Fatal("timed out")
	}
}

// A long command holds up neither a ping nor another call, also when every
// slot is taken; a cancelled call ends and is not answered.
func TestRun_CallsSideBySideAndCancel(t *testing.T) {
	eng, mock := newEngine(t)
	started, stopped := hang(mock)
	c := startSession(t, eng)
	id := c.create(1, `{}`)
	exec := fmt.Sprintf(`{"sandbox_id":%q,"cmd":["x"]}`, id)

	c.call(2, "exec", exec)
	receive(t, started)
	c.call(3, "list_sandboxes", `{}`)
	assert.Contains(t, c.line(), `"id":3,`)

	for i := 1; i < maxCalls; i++ {
		c.call(100+i, "exec", exec)
		receive(t, started)
	}
	c.call(4, "exec", exec) // waits for a slot
	c.send(`{"jsonrpc":"2.0","id":5,"method":"ping"}`)
	assert.Equal(t, `{"jsonrpc":"2.0","id":5,"result":{}}`, c.line())
	assert.Empty(t, started, "more calls than slots")

	// The waiting call is cancelled first, so it can never start.
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":4}}`)
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2,"reason":"stop"}}`)
	receive(t, stopped)
	c.call(6, "list_sandboxes", `{}`)
	assert.Contains(t, c.line(), `"id":6,`)

	c.end()
	assert.Len(t, stopped, maxCalls-1, "running calls are cancelled and waited for")
	assert.Empty(t, started)
	assert.Empty(t, c.line(), "a cancelled call is not answered")
}

// The end of the session destroys what it created, and nothing else.
func TestClose_DestroysOwnSandboxesOnly(t *testing.T) {
	eng, mock := newEngine(t)
	earlier, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{})
	require.NoError(t, err)
	kept, err := eng.CreateSandbox(context.Background(), runtime.SandboxConfig{Keep: true, Name: "kept"})
	require.NoError(t, err)
	mock.SnapshotImageFn = func(string) (string, error) { return "img", nil }

	c := startSession(t, eng)
	created := c.create(1, `{}`)
	c.call(2, "snapshot_restore", `{"snapshot_id":"snap"}`)
	c.line()
	c.end()
	require.NoError(t, c.s.own(context.Background(), kept.ID)) // kept wins even so
	require.Len(t, eng.ListSandboxes(), 4)
	c.s.Close()

	assert.Len(t, mock.Removed, 2)
	assert.True(t, mock.Removed[created])
	assert.False(t, mock.Removed[earlier.ID])
	assert.False(t, mock.Removed[kept.ID])
}

// A create cancelled when its container already starts leaves no sandbox that
// the client never heard of.
func TestCancelledCreateLeavesNothing(t *testing.T) {
	for tool, args := range map[string]string{"create_sandbox": `{}`, "snapshot_restore": `{"snapshot_id":"snap"}`} {
		eng, mock := newEngine(t)
		mock.SnapshotImageFn = func(string) (string, error) { return "img", nil }
		starting, release := make(chan struct{}), make(chan struct{})
		mock.StartFn = func(string) error {
			close(starting)
			<-release
			return nil
		}
		c := startSession(t, eng)
		c.call(1, tool, args)
		receive(t, starting)
		c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
		c.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
		assert.Contains(t, c.line(), `"id":2,`, tool)
		close(release)
		assert.Eventually(t, func() bool { return len(eng.ListSandboxes()) == 0 }, wait, 5*time.Millisecond, tool)
		c.end()
		assert.Len(t, mock.Removed, 1, tool)
	}
}

// A create still running when stdin ends leaves nothing behind.
func TestClose_CreateStillRunning(t *testing.T) {
	eng, mock := newEngine(t)
	starting, release := make(chan struct{}), make(chan struct{})
	var id string
	mock.StartFn = func(got string) error {
		id = got
		close(starting)
		<-release
		return nil
	}
	c := startSession(t, eng)
	c.call(1, "create_sandbox", `{}`)
	receive(t, starting)
	require.NoError(t, c.in.Close())
	select {
	case <-c.done:
		t.Fatal("Run returned before the create did")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-c.done)
	c.s.Close()
	assert.True(t, mock.Removed[id])
	assert.Empty(t, eng.ListSandboxes())
}

func TestCreateSandbox_WritableRootfs(t *testing.T) {
	eng, mock := newEngine(t)
	c := startSession(t, eng)
	assert.False(t, mock.Created[c.create(1, `{}`)].WritableRootfs)
	assert.True(t, mock.Created[c.create(2, `{"writable_rootfs":true}`)].WritableRootfs)
}
