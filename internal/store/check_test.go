package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guino.db")
	require.NoError(t, Check(path))
	assert.NoFileExists(t, path)
	assert.Error(t, Check(filepath.Join(path, "missing", "guino.db")))

	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, Check(path), "serve accepts an empty file")

	st, err := NewBoltStore(path)
	require.NoError(t, err)
	assert.ErrorIs(t, Check(path), ErrLocked)
	require.NoError(t, st.Close())
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, Check(path))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
