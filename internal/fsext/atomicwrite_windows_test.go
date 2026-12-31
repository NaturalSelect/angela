//go:build windows

package fsext

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestPublishNewFileDoesNotReplace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tmp, path := filepath.Join(dir, "temp"), filepath.Join(dir, "agent")
	require.NoError(t, os.WriteFile(tmp, []byte("original"), 0o600))
	require.NoError(t, PublishNewFile(tmp, path))
	require.NoError(t, os.WriteFile(tmp, []byte("other"), 0o600))
	err := PublishNewFile(tmp, path)
	require.True(t, os.IsExist(err), "%v", err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
}

// Regression test for the windows-latest CI flake where
// TestConfigStore_SetConfigFields_concurrentInProcess failed with
// "rename ...angela.json.<rand>.tmp ...angela.json: Access is denied":
// renaming over a destination while another handle is open on it
// without sharing must be retried until the handle closes, not
// surfaced as an error.
func TestWriteFileAtomic_RetriesWhileDestinationHandleOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.json")
	require.NoError(t, WriteFileAtomic(path, []byte(`{"v":1}`), 0o600))

	// Hold the destination open with no sharing flags so the rename
	// fails with ERROR_ACCESS_DENIED/ERROR_SHARING_VIOLATION until the
	// handle closes, mimicking an antivirus scan or exclusive reader.
	p, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	go func() {
		time.Sleep(200 * time.Millisecond)
		windows.CloseHandle(h)
	}()

	require.NoError(t, WriteFileAtomic(path, []byte(`{"v":2}`), 0o600))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, `{"v":2}`, string(data))
}
