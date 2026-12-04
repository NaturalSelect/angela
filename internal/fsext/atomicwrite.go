package fsext

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"
)

// tempNameAttempts bounds how often createTempFile retries a name collision.
const tempNameAttempts = 100

// WriteFileAtomic writes data to a temp file in path's directory and renames
// it over path. The result has exactly the mode perm, whatever the umask.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomic(path, data, perm, func(f *os.File) error { return f.Chmod(perm) })
}

// swapError reports that no replacement file could be put in place, leaving the original untouched.
type swapError struct{ err error }

func (e *swapError) Error() string { return e.err.Error() }

func (e *swapError) Unwrap() error { return e.err }

// NOTE: finish adjusts the temp file before the rename; nil keeps perm filtered by the umask.
// NOTE: Failures creating, finishing or renaming the temp file are swapErrors; a failed data write is not.
func writeFileAtomic(path string, data []byte, perm os.FileMode, finish func(*os.File) error) error {
	path = filepath.Clean(path)
	f, err := createTempFile(filepath.Dir(path), filepath.Base(path), perm)
	if err != nil {
		return &swapError{err}
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if finish != nil {
		if err := finish(f); err != nil {
			f.Close()
			os.Remove(tmp)
			return &swapError{err}
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := renameFile(tmp, path); err != nil {
		os.Remove(tmp)
		return &swapError{err}
	}
	return nil
}

// createTempFile creates a uniquely named file next to its destination with
// os.OpenFile, so the kernel applies the umask to perm.
func createTempFile(dir, base string, perm os.FileMode) (*os.File, error) {
	for range tempNameAttempts {
		name := filepath.Join(dir, fmt.Sprintf("%s.%d.tmp", base, rand.Uint64()))
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, fs.ErrExist) {
			return f, err
		}
	}
	return nil, &fs.PathError{Op: "createtemp", Path: filepath.Join(dir, base+".*.tmp"), Err: fs.ErrExist}
}

// renameRetryBudget bounds how long renameFile keeps retrying transient
// failures before giving up and returning the error.
const renameRetryBudget = 2 * time.Second

// renameFile renames tmp over path. On Windows the rename fails with
// ERROR_ACCESS_DENIED or ERROR_SHARING_VIOLATION while another process
// (antivirus, search indexer) or a concurrent reader briefly holds a
// handle on the destination, so transient failures are retried with
// backoff. On other platforms isTransientRenameError is always false
// and this is a plain os.Rename.
func renameFile(tmp, path string) error {
	var slept time.Duration
	delay := time.Millisecond
	for {
		err := os.Rename(tmp, path)
		if err == nil || !isTransientRenameError(err) || slept >= renameRetryBudget {
			return err
		}
		time.Sleep(delay)
		slept += delay
		delay = min(delay*2, 50*time.Millisecond)
	}
}
