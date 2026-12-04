package fsext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/lock"
	"github.com/stretchr/testify/require"
)

func TestUpdateFileSerializesConcurrentUpdates(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lines.txt")
	var locks *FileLocks

	const workers = 50
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			line := fmt.Sprintf("worker-%02d\n", i)
			errs[i] = locks.UpdateFile(t.Context(), path, 0o644, func(current []byte, _ bool) ([]byte, error) {
				out := make([]byte, 0, len(current)+len(line))
				out = append(out, current...)
				out = append(out, line...)
				return out, nil
			})
		})
	}
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "worker %d", i)
	}

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	require.Len(t, lines, workers)

	seen := make(map[string]bool, workers)
	for _, line := range lines {
		seen[line] = true
	}
	for i := range workers {
		require.True(t, seen[fmt.Sprintf("worker-%02d", i)], "missing worker-%02d", i)
	}
}

func TestUpdateFileNeverExposesPartialContent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "payload.bin")
	var locks *FileLocks

	const size = 1 << 20
	contentA := bytes.Repeat([]byte{'a'}, size)
	contentB := bytes.Repeat([]byte{'b'}, size)
	require.NoError(t, os.WriteFile(path, contentA, 0o644))

	var done atomic.Bool
	var readerErr atomic.Value
	var wg sync.WaitGroup

	wg.Go(func() {
		for !done.Load() {
			data, err := os.ReadFile(path)
			if isTransientRenameError(err) {
				// NOTE: Windows rejects opens while rename swaps the file in; that is not partial content.
				continue
			}
			if err != nil {
				readerErr.Store(err)
				return
			}
			if !bytes.Equal(data, contentA) && !bytes.Equal(data, contentB) {
				readerErr.Store(fmt.Errorf("observed partial or mixed content (len=%d)", len(data)))
				return
			}
		}
	})

	for i := range 30 {
		next := contentA
		if i%2 == 0 {
			next = contentB
		}
		err := locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
			return next, nil
		})
		require.NoError(t, err)
	}

	done.Store(true)
	wg.Wait()

	if v := readerErr.Load(); v != nil {
		t.Fatal(v)
	}
}

func TestUpdateFileKeepsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	link := filepath.Join(dir, "link.txt")
	require.NoError(t, os.WriteFile(target, []byte("before"), 0o644))
	require.NoError(t, os.Symlink("target.txt", link))
	var locks *FileLocks

	err := locks.UpdateFile(t.Context(), link, 0o644, func(current []byte, exists bool) ([]byte, error) {
		require.True(t, exists)
		require.Equal(t, "before", string(current))
		return []byte("after"), nil
	})
	require.NoError(t, err)

	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink, "link must remain a symlink")

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "after", string(got))
}

func TestUpdateFileWritesThroughDanglingLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "missing.txt")
	link := filepath.Join(dir, "dangling.txt")
	require.NoError(t, os.Symlink("missing.txt", link))
	var locks *FileLocks

	err := locks.UpdateFile(t.Context(), link, 0o644, func(current []byte, exists bool) ([]byte, error) {
		require.False(t, exists)
		require.Empty(t, current)
		return []byte("created"), nil
	})
	require.NoError(t, err)

	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink, "link must remain a symlink")

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "created", string(got))
}

func TestUpdateFileKeepsPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support Unix file permissions")
	}
	t.Parallel()
	path := filepath.Join(t.TempDir(), "script.sh")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho a\n"), 0o755))
	var locks *FileLocks

	err := locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		return []byte("#!/bin/sh\necho b\n"), nil
	})
	require.NoError(t, err)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}

func TestUpdateFileRefusesReadOnlyFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support Unix file permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write to read-only files")
	}
	t.Parallel()
	path := filepath.Join(t.TempDir(), "generated.go")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o444))
	var locks *FileLocks

	called := false
	err := locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		called = true
		return []byte("changed"), nil
	})
	require.ErrorIs(t, err, os.ErrPermission)
	var readErr *ReadError
	require.False(t, errors.As(err, &readErr), "a refused write is not a read failure")
	require.False(t, called)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "original", string(got))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o444), info.Mode().Perm())
}

func TestUpdateFileReportsUnreadableFileAsReadError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var locks *FileLocks

	called := false
	err := locks.UpdateFile(t.Context(), dir, 0o644, func([]byte, bool) ([]byte, error) {
		called = true
		return []byte("changed"), nil
	})

	var readErr *ReadError
	require.ErrorAs(t, err, &readErr)
	require.False(t, called)
}

func TestUpdateFileLeavesFileWhenChangeFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "keep.txt")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))
	var locks *FileLocks

	sentinel := errors.New("abort update")
	err := locks.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		return nil, sentinel
	})
	require.ErrorIs(t, err, sentinel)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "original", string(got))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "keep.txt", entries[0].Name())
}

func TestUpdateFileFallsBackInPlaceInReadOnlyDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce Unix directory write permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "writable.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o755)
	})
	var locks *FileLocks

	err := locks.UpdateFile(t.Context(), path, 0o644, func(current []byte, exists bool) ([]byte, error) {
		require.True(t, exists)
		require.Equal(t, "before", string(current))
		return []byte("after"), nil
	})
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "after", string(got))
}

func TestUpdateFileFallsBackInPlaceWhenTempFileCannotBeCreated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows limits paths, not names, so the temp name stays valid")
	}
	t.Parallel()
	dir := t.TempDir()
	// NOTE: The temp name adds about 25 bytes to the base name, past the 255-byte limit of most filesystems.
	path := filepath.Join(dir, strings.Repeat("a", 240)+".txt")
	err := os.WriteFile(path, []byte("before"), 0o644)
	if errors.Is(err, syscall.ENAMETOOLONG) {
		t.Skip("the filesystem rejects names this long")
	}
	require.NoError(t, err)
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
	require.True(t, os.SameFile(before, after), "a failed swap means writing in place")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temp file may be left behind")
}

func TestFileLocksWaitsForOtherHolder(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))

	l := NewFileLocks(t.TempDir())
	l.wait = 200 * time.Millisecond

	target, err := resolveWriteTarget(path)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(l.dir, 0o700))
	lockPath := filepath.Join(l.dir, fmt.Sprintf("%02d.lock", shardIndex(target)))

	release, err := lock.File(t.Context(), lockPath)
	require.NoError(t, err)

	called := false
	err = l.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		called = true
		return []byte("after"), nil
	})
	require.ErrorIs(t, err, ErrFileLockTimeout)
	require.False(t, called)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "before", string(got))

	release()

	err = l.UpdateFile(t.Context(), path, 0o644, func(current []byte, exists bool) ([]byte, error) {
		require.True(t, exists)
		require.Equal(t, "before", string(current))
		return []byte("after"), nil
	})
	require.NoError(t, err)

	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "after", string(got))
}

func TestFileLocksReturnsCallerCancellation(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))

	l := NewFileLocks(t.TempDir())
	l.wait = 5 * time.Second

	target, err := resolveWriteTarget(path)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(l.dir, 0o700))
	lockPath := filepath.Join(l.dir, fmt.Sprintf("%02d.lock", shardIndex(target)))

	release, err := lock.File(t.Context(), lockPath)
	require.NoError(t, err)
	defer release()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = l.UpdateFile(ctx, path, 0o644, func([]byte, bool) ([]byte, error) {
		return []byte("after"), nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrFileLockTimeout)
}

func TestFileLocksDegradesWhenLockDirUnavailable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "target.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))

	// A regular file as dataDir makes MkdirAll(<dataDir>/locks) fail regardless
	// of platform or privileges.
	notADir := filepath.Join(dir, "data-file")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o644))
	l := NewFileLocks(notADir)

	err := l.UpdateFile(t.Context(), path, 0o644, func(current []byte, exists bool) ([]byte, error) {
		require.True(t, exists)
		require.Equal(t, "before", string(current))
		return []byte("after"), nil
	})
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "after", string(got))
}

func TestFileLocksKeepsLockFiles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target.txt")
	l := NewFileLocks(t.TempDir())

	err := l.UpdateFile(t.Context(), path, 0o644, func([]byte, bool) ([]byte, error) {
		return []byte("hello"), nil
	})
	require.NoError(t, err)

	target, err := resolveWriteTarget(path)
	require.NoError(t, err)
	lockPath := filepath.Join(l.dir, fmt.Sprintf("%02d.lock", shardIndex(target)))
	require.FileExists(t, lockPath)

	if runtime.GOOS != "windows" {
		info, err := os.Stat(l.dir)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	}
}
