package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestWorktreeDefaultDOSNames(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(base, "long worktree name")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "src", "pkg"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(root, "other"), 0o700))
	name, err := windows.UTF16PtrFromString(root)
	require.NoError(t, err)
	size, err := windows.GetShortPathName(name, nil, 0)
	require.NoError(t, err)
	buf := make([]uint16, size)
	n, err := windows.GetShortPathName(name, &buf[0], size)
	require.NoError(t, err)
	require.Less(t, n, size)
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(short, root) {
		t.Skip("volume has no short names for the test directory")
	}

	cwd := filepath.Join(short, "src", "pkg")
	for _, tc := range []struct {
		name, parent string
		want         bool
	}{
		{"worktree root", short, true},
		{"intermediate directory", filepath.Join(short, "src"), true},
		{"workspace", cwd, true},
		{"long parent", root, true},
		{"above worktree", filepath.Dir(short), false},
		{"sibling", filepath.Join(short, "other"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			selection := DataDirectorySelection{Path: filepath.Join(tc.parent, defaultDataDirectory), WorktreeRoot: root}
			require.Equal(t, tc.want, selection.IsWorktreeDefault(cwd))
		})
	}
	explicit := DataDirectorySelection{Path: filepath.Join(short, defaultDataDirectory)}
	require.False(t, explicit.IsWorktreeDefault(cwd))
}

func TestWorktreeDefaultRejectsLinkedWorkspace(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "src"), 0o700))
	link := filepath.Join(base, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("requires symlinks: %v", err)
	}
	selection := DataDirectorySelection{Path: filepath.Join(root, defaultDataDirectory), WorktreeRoot: root}
	require.False(t, selection.IsWorktreeDefault(filepath.Join(link, "src")))
}
