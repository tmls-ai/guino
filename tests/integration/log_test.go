//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// TestIntegration_ContainerLogIsCapped prints 40 MB as the main process of a
// sandbox and reads back what Docker kept of it.
func TestIntegration_ContainerLogIsCapped(t *testing.T) {
	driver, err := migrationDocker("info", "-f", "{{.LoggingDriver}}")
	require.NoError(t, err, "%s", driver)
	if string(driver) != "json-file\n" {
		t.Skipf("log driver %s is left as it is", driver)
	}
	eng := newIntegrationEngine(t)
	ctx := context.Background()
	sb, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{
		NetworkMode: runtime.NetworkModeNone,
		Cmd:         []string{"sh", "-c", "yes 0123456789012345678901234567890123456789012345678901234567890 | head -c 40000000; echo; echo end; sleep 300"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.DestroySandbox(context.Background(), sb.ID) })

	require.Eventually(t, func() bool {
		tail, err := migrationDocker("logs", "--tail", "1", "den-"+sb.ID)
		return err == nil && string(tail) == "end\r\n"
	}, 30*time.Second, 500*time.Millisecond, "the command did not finish printing")
	kept, err := migrationDocker("logs", "den-"+sb.ID)
	require.NoError(t, err)
	assert.Less(t, len(kept), 21<<20, "two files of 10 MB at most")
}
