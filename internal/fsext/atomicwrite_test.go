package fsext

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteFileAtomic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.json")

	require.NoError(t, WriteFileAtomic(path, []byte(`{"key":"value"}`), 0o600))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, `{"key":"value"}`, string(data))

	// No temp files should linger.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "test.json", entries[0].Name())
}

func TestWriteFileAtomic_MarksFailuresToSwapInTheNewFile(t *testing.T) {
	t.Parallel()

	t.Run("create temp file", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "missing", "test.json")

		err := writeFileAtomic(path, []byte(`{}`), 0o600, nil)

		var swapErr *swapError
		require.ErrorAs(t, err, &swapErr)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("finish", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "test.json")
		sentinel := errors.New("cannot finish")

		err := writeFileAtomic(path, []byte(`{}`), 0o600, func(*os.File) error { return sentinel })

		var swapErr *swapError
		require.ErrorAs(t, err, &swapErr)
		require.ErrorIs(t, err, sentinel)
		require.Equal(t, sentinel.Error(), err.Error())
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "no temp file may be left behind")
	})

	t.Run("rename", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows retries a rename over a directory until its budget runs out")
		}
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "test.json")
		require.NoError(t, os.Mkdir(path, 0o755))

		err := writeFileAtomic(path, []byte(`{}`), 0o600, nil)

		var swapErr *swapError
		require.ErrorAs(t, err, &swapErr)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1, "no temp file may be left behind")
	})
}

func TestWriteFileAtomic_PermissionsApplied(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support Unix file permissions")
	}
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.json")

	require.NoError(t, WriteFileAtomic(path, []byte(`{}`), 0o600))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}
