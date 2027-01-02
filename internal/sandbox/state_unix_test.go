//go:build unix

package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStateDirectorySystemAliases(t *testing.T) {
	t.Parallel()
	const project = "/var/folders/work"
	const physical = "/private" + project
	status := Status{WriteDirs: []string{physical}, Deny: []string{physical + "/secrets"}}
	require.Equal(t, runtime.GOOS == "darwin", status.AllowsWriteDirectory(project+"/new"))
	require.Equal(t, runtime.GOOS == "darwin", IsStateAncestor(project, physical+"/src"))
	require.False(t, status.AllowsWriteDirectory(project+"/secrets/new"))
	require.False(t, status.AllowsWriteDirectory(project+"-other/new"))
}

func TestStatePathRejectsRedirects(t *testing.T) {
	t.Parallel()
	root, target := t.TempDir(), t.TempDir()
	state := filepath.Join(root, "state", "new")
	require.NoError(t, CheckStatePath(state))
	require.NoError(t, EnsureStateDir(state))
	require.DirExists(t, state)
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(target, link))
	require.False(t, IsStateAncestor(target, link))
	require.False(t, Status{WriteDirs: []string{target}}.AllowsWriteDirectory(link))
	for _, path := range []string{link, filepath.Join(link, "new", "nested")} {
		require.ErrorContains(t, CheckStatePath(path), "symlink")
		require.Error(t, EnsureStateDir(path))
	}
	require.NoDirExists(t, filepath.Join(target, "new"))
	sidecar := filepath.Join(state, "angela.db-wal")
	require.NoError(t, os.Symlink(filepath.Join(target, "absent"), sidecar))
	require.ErrorContains(t, CheckStatePath(sidecar), "symlink")
	require.Error(t, CheckStatePath("relative"))
	require.Error(t, EnsureStateDir("relative"))
}
