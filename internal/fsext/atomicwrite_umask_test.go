//go:build unix

package fsext

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// setUmask sets the process umask until the test ends. The umask is
// process-wide, so callers must not run in parallel with other tests.
func setUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

func TestUpdateFileNewFileHonorsUmask(t *testing.T) {
	tests := []struct {
		umask int
		perm  os.FileMode
		want  os.FileMode
	}{
		{umask: 0o077, perm: 0o644, want: 0o600},
		{umask: 0o022, perm: 0o666, want: 0o644},
		{umask: 0o000, perm: 0o644, want: 0o644},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("umask_%03o_perm_%03o", tt.umask, tt.perm), func(t *testing.T) {
			setUmask(t, tt.umask)
			path := filepath.Join(t.TempDir(), ".env")
			var locks *FileLocks

			err := locks.UpdateFile(t.Context(), path, tt.perm, func([]byte, bool) ([]byte, error) {
				return []byte("SECRET=1\n"), nil
			})
			require.NoError(t, err)

			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, tt.want, info.Mode().Perm())
		})
	}
}

func TestUpdateFileKeepsExistingModeUnderUmask(t *testing.T) {
	setUmask(t, 0o077)
	path := filepath.Join(t.TempDir(), "shared.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))
	require.NoError(t, os.Chmod(path, 0o664))
	var locks *FileLocks

	err := locks.UpdateFile(t.Context(), path, 0o600, func([]byte, bool) ([]byte, error) {
		return []byte("after"), nil
	})
	require.NoError(t, err)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o664), info.Mode().Perm())
}

func TestWriteFileAtomicAppliesExactModeUnderUmask(t *testing.T) {
	setUmask(t, 0o077)
	path := filepath.Join(t.TempDir(), "providers.json")

	require.NoError(t, WriteFileAtomic(path, []byte(`{}`), 0o644))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}
