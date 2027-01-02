//go:build integration

package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/engine"
	"github.com/tmls-ai/guino/internal/runtime"
)

// What a sandbox kept under its state paths comes back in another one: content,
// owners, modes, links and times.
func TestIntegration_StateArchiveRoundTrip(t *testing.T) {
	eng := newIntegrationEngine(t, func(cfg *config.SandboxConfig) {
		cfg.State = config.StateConfig{Bucket: "test-bucket", KeyPrefix: "state/", MaxBytes: 64 << 20, TempDir: t.TempDir()}
	})
	ctx := context.Background()
	key := fmt.Sprintf("state/%d", time.Now().UnixNano())
	create := func(restore, archive string) string {
		sb, err := eng.CreateSandbox(ctx, runtime.SandboxConfig{
			WritableRootfs: true,
			State:          &runtime.StateTarget{RestoreKey: restore, ArchiveKey: archive, Paths: []string{"/data"}},
		})
		require.NoError(t, err)
		return sb.ID
	}
	const list = `cd /data && find . | sort | xargs stat -c '%n %F %a %u:%g %Y' && find . -type f | sort | xargs sha256sum && readlink link`

	first := create("", key+"-1")
	res := sh(t, eng, first, `mkdir -p /data/sub/empty && cd /data && echo secret > key && chmod 600 key && chown 1000:1001 key &&
		printf '#!/bin/sh\n' > sub/run && chmod 755 sub/run && head -c 3000000 /dev/urandom > sub/big && chown -R 1000 sub &&
		chmod 2750 sub/empty && echo x > 'a' && touch -d '2020-02-03 04:05:06' a && ln -s sub/run link && echo no > /outside`)
	require.Equal(t, 0, res.ExitCode, res.Stderr)
	before := sh(t, eng, first, list)
	require.Equal(t, 0, before.ExitCode, before.Stderr)
	require.Contains(t, before.Stdout, "./key regular file 600 1000:1001")

	require.NoError(t, eng.ArchiveSandbox(ctx, first, false))
	_, err := eng.GetSandbox(first)
	require.ErrorIs(t, err, engine.ErrNotFound, "an archived sandbox is removed")

	second := create(key+"-1", key+"-2")
	// An archive never carries a setuid or setgid bit.
	want := strings.Replace(before.Stdout, "directory 2750 ", "directory 750 ", 1)
	require.NotEqual(t, want, before.Stdout)
	assert.Equal(t, want, sh(t, eng, second, list).Stdout)
	assert.NotEqual(t, 0, sh(t, eng, second, "test -e /outside").ExitCode, "only the state paths are kept")
}
