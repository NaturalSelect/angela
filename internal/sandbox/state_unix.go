//go:build unix

package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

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
