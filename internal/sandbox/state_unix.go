//go:build unix

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

func CheckStatePath(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("expected an absolute state path: %q", path)
	}
	for cur := filepath.Clean(path); ; cur = filepath.Dir(cur) {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			if sameDenyPath(cur, resolved) {
				return nil
			}
			return fmt.Errorf("state path %q must not traverse a symlink at %q", path, cur)
		}
		if !os.IsNotExist(err) || cur == filepath.Dir(cur) {
			return err
		}
		if info, err := os.Lstat(cur); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("state path %q must not traverse a dangling symlink at %q", path, cur)
		}
	}
}

func EnsureStateDir(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("expected an absolute state directory: %q", path)
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "darwin" && coveredByDirectory(privatePrefixes, path) {
		path = "/private" + path
	}
	flags := unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	for part := range strings.SplitSeq(path, "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(fd, part, flags, 0)
		if errors.Is(err, unix.ENOENT) {
			if err := unix.Mkdirat(fd, part, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
				return fmt.Errorf("create state directory %q: %w", path, err)
			}
			next, err = unix.Openat(fd, part, flags, 0)
		}
		if err != nil {
			return fmt.Errorf("open state directory %q at %q without following links: %w", path, part, err)
		}
		_ = unix.Close(fd)
		fd = next
	}
	return nil
}
