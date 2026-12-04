//go:build linux || darwin

package fsext

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func xattrValue(t *testing.T, path, name string) []byte {
	t.Helper()
	size, err := unix.Getxattr(path, name, nil)
	require.NoError(t, err, "the attribute %s must still be on the file", name)
	value := make([]byte, size)
	n, err := unix.Getxattr(path, name, value)
	require.NoError(t, err)
	return value[:n]
}

// Hosts that label every file (SELinux, macOS quarantine) would otherwise
// never reach the atomic path, and readers would see a truncated file on
// each edit. The attributes travel to the new file instead.
func TestUpdateFileKeepsExtendedAttributesOnTheAtomicPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "labeled.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))
	large := strings.Repeat("v", 2000)
	requireXattrSupported(t, unix.Setxattr(path, "user.angela-small", []byte("kept"), 0))
	requireXattrSupported(t, unix.Setxattr(path, "user.angela-empty", nil, 0))
	requireXattrSupported(t, unix.Setxattr(path, "user.angela-large", []byte(large), 0))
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
	require.False(t, os.SameFile(before, after), "extended attributes must not push the write in place")
	require.Equal(t, "kept", string(xattrValue(t, path, "user.angela-small")))
	require.Empty(t, xattrValue(t, path, "user.angela-empty"))
	require.Equal(t, large, string(xattrValue(t, path, "user.angela-large")))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temp file may be left behind")
}

// An attribute that cannot be copied is the one case where the file is
// written where it is: the original keeps everything it had.
func TestCopyExtendedAttributesReportsAnAttributeItCannotSet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	require.NoError(t, os.WriteFile(src, nil, 0o644))
	requireXattrSupported(t, unix.Setxattr(src, "user.angela-test", []byte("x"), 0))
	dst, err := os.Create(filepath.Join(dir, "dst.txt"))
	require.NoError(t, err)
	require.NoError(t, dst.Close())

	require.Error(t, copyExtendedAttributes(src, dst))
}

func TestCopyExtendedAttributesFailsWhenSourceCannotBeRead(t *testing.T) {
	t.Parallel()
	dst, err := os.Create(filepath.Join(t.TempDir(), "dst.txt"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dst.Close() })

	require.Error(t, copyExtendedAttributes(filepath.Join(t.TempDir(), "missing.txt"), dst),
		"a source that cannot be read must keep the original file")
}
