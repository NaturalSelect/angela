//go:build linux || darwin

package fsext

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// requireXattrSupported fails on any error from setting an attribute except
// the filesystem not supporting them, which skips the test.
func requireXattrSupported(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		t.Skip("the filesystem does not support extended attributes")
	}
	require.NoError(t, err)
}

func readXattr(t *testing.T, path, name string) []byte {
	t.Helper()
	value := make([]byte, 256)
	n, err := unix.Getxattr(path, name, value)
	require.NoError(t, err, "the attribute %s must still be on the file", name)
	return value[:n]
}

// A replacement file would not carry the attribute, so the file has to be
// written where it is.
func TestUpdateFileWritesInPlaceWhenFileHasExtendedAttributes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "labeled.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))
	requireXattrSupported(t, unix.Setxattr(path, "user.angela-test", []byte("kept"), 0))
	before, err := os.Stat(path)
	require.NoError(t, err)
	var locks *FileLocks

	err = locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		return []byte("after"), nil
	})
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "after", string(got))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "a file with extended attributes means writing in place")
	require.Equal(t, "kept", string(readXattr(t, path, "user.angela-test")))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temp file may be left behind")
}

func TestHasExtendedAttributes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "a.txt")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	requireXattrSupported(t, unix.Setxattr(path, "user.angela-test", []byte("x"), 0))

	require.True(t, hasExtendedAttributes(path))
	require.True(t, hasExtendedAttributes(filepath.Join(t.TempDir(), "missing.txt")),
		"an unreadable answer must keep the original file")
}
