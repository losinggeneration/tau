//go:build unix

package nodesync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestPushReplacesPlantedFifos(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	planted := []string{".git/info/exclude", ".git/HEAD", ".git/index"}
	for _, rel := range planted {
		path := filepath.Join(target, rel)
		require.NoError(t, os.Remove(path))
		require.NoError(t, unix.Mkfifo(path, 0o644))
	}

	reports := h.mustPush(root)

	assert.False(t, reports[0].Unchanged, "a HEAD that isn't a file no longer says what the last export wrote")
	for _, rel := range planted {
		info, err := os.Lstat(filepath.Join(target, rel))
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular(), "%s: %s", rel, info.Mode())
	}
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.Empty(t, runGit(t, target, "status", "--porcelain"))
}

func TestReadRegularSkipsFifo(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
	require.NoError(t, unix.Mkfifo(filepath.Join(dir, ".git", "HEAD"), 0o644))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)

	data, state, err := readRegular(root, gitPath("HEAD"), maxRefFileBytes)

	require.NoError(t, root.Close())
	require.NoError(t, err)
	assert.Equal(t, fileOther, state)
	assert.Nil(t, data)
}

// A regression that opens info/exclude before checking it blocks here
// until the test times out.
func TestPushRefusesFIFOInfoExclude(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	exclude := removeInfoExclude(t, src)
	require.NoError(t, unix.Mkfifo(exclude, 0o600))

	e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

	assert.Contains(t, e.Message, exclude)
	assert.Contains(t, e.Message, "named pipe")
}
