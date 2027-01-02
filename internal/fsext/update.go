package fsext

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/NaturalSelect/angela/internal/lock"
)

const (
	fileLockShards  = 64
	fileLockDirName = "locks"
	fileLockWait    = 10 * time.Second
	maxSymlinkHops  = 40
	fnvOffset64     = 14695981039346656037
	fnvPrime64      = 1099511628211
)

// ErrFileLockTimeout is returned when another process holds a file's shard
// lock past the wait budget.
var ErrFileLockTimeout = errors.New("timed out waiting for another process to finish writing the file")

var fileLocks [fileLockShards]sync.Mutex

// ReadError is returned by UpdateFile when the current content of an
// existing file could not be read, so change never ran.
type ReadError struct{ err error }

func (e *ReadError) Error() string { return e.err.Error() }

func (e *ReadError) Unwrap() error { return e.err }

// FileLocks serializes UpdateFile calls on the same target path across
// goroutines in this process and across Angela processes sharing a data
// directory. A nil *FileLocks serializes only within the current process.
type FileLocks struct {
	dir                string
	wait               time.Duration
	unavailableWarning sync.Once
}

// NewFileLocks returns a FileLocks backed by <dataDir>/locks. If dataDir is
// empty it returns nil, which still serializes in-process writes.
func NewFileLocks(dataDir string) *FileLocks {
	if dataDir == "" {
		return nil
	}
	return &FileLocks{
		dir:  filepath.Join(dataDir, fileLockDirName),
		wait: fileLockWait,
	}
}

// UpdateFile replaces the file at path with what change returns for its
// current content. No other UpdateFile on the same file runs between the
// read and the write, and readers never observe a partial file.
//
// ctx bounds only the wait for the cross-process shard lock; an uncontended
// call proceeds even if ctx is already canceled, so callers that must not
// write after cancellation should check ctx inside change. change must not
// call UpdateFile, which can deadlock on the same shard. A nil receiver
// serializes only within the current process.
func (l *FileLocks) UpdateFile(
	ctx context.Context,
	path string,
	perm os.FileMode,
	change func(current []byte, exists bool) ([]byte, error),
) error {
	target, err := resolveWriteTarget(path)
	if err != nil {
		return err
	}

	return l.withFileLock(ctx, target, func() error {
		return replaceFile(target, perm, change)
	})
}

func (l *FileLocks) RemoveFile(ctx context.Context, path string, check func([]byte) error) error {
	target, err := resolveWriteTarget(path)
	if err != nil {
		return err
	}
	return l.withFileLock(ctx, target, func() error {
		current, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := check(current); err != nil {
			return err
		}
		return os.Remove(path)
	})
}

func (l *FileLocks) withFileLock(ctx context.Context, target string, apply func() error) error {
	shard := shardIndex(target)
	fileLocks[shard].Lock()
	defer fileLocks[shard].Unlock()

	release, err := l.lockShard(ctx, shard, target)
	if err != nil {
		return err
	}
	defer release()

	return apply()
}

func (l *FileLocks) lockShard(ctx context.Context, shard int, target string) (func(), error) {
	if l == nil || l.dir == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		l.warnUnavailable(err)
		return func() {}, nil
	}

	wait := l.wait
	if wait <= 0 {
		wait = fileLockWait
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	lockPath := filepath.Join(l.dir, fmt.Sprintf("%02d.lock", shard))
	release, err := lock.File(waitCtx, lockPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if waitCtx.Err() != nil {
			return nil, fmt.Errorf("%w: %s", ErrFileLockTimeout, target)
		}
		l.warnUnavailable(err)
		return func() {}, nil
	}
	return release, nil
}

func (l *FileLocks) warnUnavailable(err error) {
	l.unavailableWarning.Do(func() {
		slog.Warn("Cross-process file lock unavailable; falling back to in-process locking", "dir", l.dir, "error", err)
	})
}

func replaceFile(target string, perm os.FileMode, change func(current []byte, exists bool) ([]byte, error)) error {
	var (
		current  []byte
		existing os.FileInfo
	)

	data, err := os.ReadFile(target)
	switch {
	case err == nil:
		current = data
		existing, err = os.Stat(target)
		if err != nil {
			return &ReadError{err}
		}
		// NOTE: Renaming over a file needs only directory access, so a file
		// whose own mode forbids writing must be refused here.
		f, openErr := os.OpenFile(target, os.O_WRONLY, 0)
		if openErr != nil {
			return openErr
		}
		f.Close()
	case !os.IsNotExist(err):
		return &ReadError{err}
	}

	updated, err := change(current, existing != nil)
	if err != nil {
		return err
	}

	if existing == nil {
		return writeFileAtomic(target, updated, perm, nil)
	}
	return rewriteFile(target, updated, existing)
}

// rewriteFile replaces the content of an existing file, keeping its mode
// (including the setuid, setgid and sticky bits), owner, group and hard
// links. Extended attributes and ACLs move to the new file when they can.
func rewriteFile(target string, data []byte, existing os.FileInfo) error {
	mode := existing.Mode().Perm()
	// NOTE: A rename gives the file a new inode, which would split it from its other names.
	if HasOtherHardLinks(existing) {
		return os.WriteFile(target, data, mode)
	}

	// NOTE: The special bits are set only after the chown, which clears them, and not at creation, so a half-written setuid file never exists.
	fullMode := mode | existing.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky)
	err := writeFileAtomic(target, data, mode, func(f *os.File) error {
		if err := inheritOwner(f, existing); err != nil {
			return err
		}
		// NOTE: This runs after the data write and the chown, which would each clear a file capability copied earlier.
		if err := copyExtendedAttributes(target, f); err != nil {
			return err
		}
		return f.Chmod(fullMode)
	})
	// NOTE: Write in place when a new file cannot take the old one's place, e.g. a read-only directory, an owner or attribute we cannot give, a bind-mounted file or a filesystem that rejects chown.
	// NOTE: A failed data write is not retried in place, since truncating first would destroy the file on ENOSPC.
	var swapErr *swapError
	if errors.As(err, &swapErr) {
		return os.WriteFile(target, data, mode)
	}
	return err
}

func shardIndex(path string) int {
	var h uint64 = fnvOffset64
	for i := range len(path) {
		h ^= uint64(path[i])
		h *= fnvPrime64
	}
	return int(h % fileLockShards)
}

// resolveWriteTarget resolves path to the concrete file that a write will
// modify, following symlinks including dangling final links so the symlink
// itself is preserved on atomic rename and aliases hash to the same lock.
func resolveWriteTarget(path string) (string, error) {
	cur, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cur = filepath.Clean(cur)

	for range maxSymlinkHops {
		cur, err = evalExistingPrefix(cur)
		if err != nil {
			return "", err
		}
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return cur, nil
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return cur, nil
		}
		link, err := os.Readlink(cur)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(cur), link)
		}
		cur = filepath.Clean(link)
	}
	return "", fmt.Errorf("too many symbolic links resolving %s", path)
}

// evalExistingPrefix resolves symlinks in the deepest existing ancestor of
// path without failing when path itself (or trailing components) does not exist.
func evalExistingPrefix(path string) (string, error) {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	if dir == path {
		return path, nil
	}

	var tail []string
	cur := dir
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := make([]string, 0, len(tail)+2)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			parts = append(parts, base)
			return filepath.Join(parts...), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
