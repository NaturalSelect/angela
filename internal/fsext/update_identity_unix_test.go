//go:build unix

package fsext

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpdateFileKeepsGroupOfExistingFile(t *testing.T) {
	t.Parallel()
	groups, err := os.Getgroups()
	require.NoError(t, err)
	otherGroup := -1
	for _, g := range groups {
		if g != os.Getegid() {
			otherGroup = g
			break
		}
	}
	if otherGroup < 0 {
		t.Skip("the user belongs to no group besides its primary one")
	}

	path := filepath.Join(t.TempDir(), "shared.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))
	require.NoError(t, os.Chmod(path, 0o664))
	require.NoError(t, os.Chown(path, -1, otherGroup))
	var locks *FileLocks

	err = locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		return []byte("after"), nil
	})
	require.NoError(t, err)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, otherGroup, int(info.Sys().(*syscall.Stat_t).Gid))
	require.Equal(t, os.FileMode(0o664), info.Mode().Perm())
}

func TestUpdateFileKeepsSetuidAndSetgidBits(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.sh")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o755))
	special := os.ModeSetuid | os.ModeSetgid
	require.NoError(t, os.Chmod(path, 0o755|special))
	before, err := os.Stat(path)
	require.NoError(t, err)
	if before.Mode()&special != special {
		t.Skip("the filesystem does not keep setuid and setgid bits")
	}
	if hasExtendedAttributes(path) {
		t.Skip("the file carries extended attributes, so it is written in place and the kernel clears the bits")
	}
	var locks *FileLocks

	err = locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		return []byte("after"), nil
	})
	require.NoError(t, err)

	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, before.Mode(), after.Mode())
}

func TestUpdateFileWritesThroughHardLinks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "original.txt")
	link := filepath.Join(dir, "link.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))
	require.NoError(t, os.Link(path, link))
	var locks *FileLocks

	err := locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		return []byte("after"), nil
	})
	require.NoError(t, err)

	got, err := os.ReadFile(link)
	require.NoError(t, err)
	require.Equal(t, "after", string(got))
	pathInfo, err := os.Stat(path)
	require.NoError(t, err)
	linkInfo, err := os.Stat(link)
	require.NoError(t, err)
	require.True(t, os.SameFile(pathInfo, linkInfo), "the update must not split the hard link")
}

// NOTE: foreignOwnerInfo reports root as the owner, a chown an unprivileged user cannot make.
type foreignOwnerInfo struct{ os.FileInfo }

func (i foreignOwnerInfo) Sys() any {
	stat := *i.FileInfo.Sys().(*syscall.Stat_t)
	stat.Uid = 0
	return &stat
}

func TestRewriteFileWritesInPlaceWhenOwnerCannotBeKept(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can give a file to any owner")
	}
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rootish.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))
	before, err := os.Stat(path)
	require.NoError(t, err)

	require.NoError(t, rewriteFile(path, []byte("after"), foreignOwnerInfo{before}))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "after", string(got))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "an owner that cannot be kept means writing in place")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temp file may be left behind")
}
