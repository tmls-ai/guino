package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tmls-ai/guino/internal/runtime"
)

func TestParseFullTimeGNUAndBusyBox(t *testing.T) {
	// Captured from Ubuntu GNU ls and Alpine BusyBox ls --full-time. BusyBox
	// omits fractional seconds, but both keep the timezone before the filename.
	for _, line := range []string{
		"-rw-r--r-- 1 sandbox sandbox 12 2026-09-11 14:12:24.906225003 +0000 result file.txt",
		"-rw-r--r--    1 root     root          12 2026-09-11 14:12:24 +0000 result file.txt",
	} {
		t.Run(line, func(t *testing.T) {
			output := "total 8\ndrwxrwxrwt 1 root root 4096 2026-09-11 14:12:24 +0000 .\n" +
				"drwxr-xr-x 1 root root 4096 2026-09-11 14:12:24 +0000 ..\n" + line
			files := parseLsOutput(output, "/tmp")
			require.Len(t, files, 1)
			assert.Equal(t, "result file.txt", files[0].Name)
			assert.Equal(t, "/tmp/result file.txt", files[0].Path)
			assert.EqualValues(t, 12, files[0].Size)
			assert.Equal(t, "2026-09-11T14:12:24Z", files[0].ModTime.Truncate(time.Second).Format(time.RFC3339))
			assert.False(t, files[0].IsDir)
		})
	}
}

// A device has two numbers where a file has its size.
func TestParseLsOutputDevice(t *testing.T) {
	files := parseLsOutput("crw-rw-rw- 1 root root 1, 3 2026-09-11 14:12:24.906225003 +0000 null\n", "/dev")
	require.Len(t, files, 1)
	assert.Equal(t, "/dev/null", files[0].Path)
}

// Runs the real command: names come back as they are, a link by its own name,
// and a link to a directory lists that directory.
func TestListDirCmd(t *testing.T) {
	base := t.TempDir()
	dir, link := filepath.Join(base, "real"), filepath.Join(base, "link")
	require.NoError(t, os.Mkdir(dir, 0o750))
	require.NoError(t, os.Symlink(dir, link))
	list := func(path string) map[string]string {
		cmd := listDirCmd(path)
		out, err := exec.Command(cmd[0], cmd[1:]...).Output() // #nosec G204 -- the command under test
		if err != nil {
			t.Skip("ls here has no --full-time")
		}
		files := parseLsOutput(string(out), path)
		require.NotNil(t, files)
		paths := map[string]string{}
		for _, f := range files {
			paths[f.Name] = f.Path
		}
		return paths
	}
	assert.Empty(t, list(dir))

	want := map[string]string{}
	for _, name := range []string{"two  spaces", " lead", "trail ", "ends in .", "total"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
		want[name] = filepath.Join(link, name)
	}
	require.NoError(t, os.Symlink("total", filepath.Join(dir, "latest")))
	want["latest"] = filepath.Join(link, "latest")
	assert.Equal(t, want, list(link))
	assert.Equal(t, want, list(link+"/"))
}

// ls prints the path itself when it is a file.
func TestParseLsOutputOfAFile(t *testing.T) {
	files := parseLsOutput("-rw-r--r-- 1 root root 12 2026-09-11 14:12:24 +0000 /tmp/a.txt\n", "/tmp/a.txt")
	require.Len(t, files, 1)
	assert.Equal(t, "a.txt", files[0].Name)
	assert.Equal(t, "/tmp/a.txt", files[0].Path)
}

func TestCatErrorOfADirectory(t *testing.T) {
	require.ErrorIs(t, catError("/tmp", "x", "cat: /tmp: Is a directory"), runtime.ErrIsDirectory)
}
