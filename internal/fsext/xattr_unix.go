//go:build linux || darwin

package fsext

import (
	"errors"

	"golang.org/x/sys/unix"
)

// hasExtendedAttributes reports whether the file at path carries extended
// attributes, which include POSIX ACLs and security labels on Linux and the
// quarantine flag on macOS. A replacement file would not inherit them.
// When the answer cannot be read it is assumed to be yes, so the caller
// keeps the original file.
func hasExtendedAttributes(path string) bool {
	size, err := unix.Listxattr(path, nil)
	if err != nil {
		return !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP)
	}
	return size > 0
}
