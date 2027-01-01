package docker

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

// Only a kept sandbox gets the two extra capabilities.
func TestBuildContainerCreateSpec_KeepCapabilities(t *testing.T) {
	usual := []string{"NET_BIND_SERVICE", "CHOWN", "SETUID", "SETGID", "DAC_OVERRIDE", "FOWNER"}
	for keep, want := range map[bool][]string{false: usual, true: append(usual[:6:6], "KILL", "FSETID")} {
		_, hc, _, err := buildContainerCreateSpec("x", runtime.SandboxConfig{Keep: keep, Name: "x"}, "den-net", runtime.NetworkModeInternal)
		require.NoError(t, err)
		assert.ElementsMatch(t, want, hc.CapAdd)
	}
}
