//go:build linux || darwin

package fsext

import (
	"bytes"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// xattrReadAttempts bounds how often a read retries after the attribute
// data grew between sizing and reading it.
const xattrReadAttempts = 3

// copyExtendedAttributes copies every extended attribute of the file at src
// to dst: ACLs, SELinux labels and capabilities on Linux, the quarantine
// flag on macOS. The caller writes in place when it fails.
func copyExtendedAttributes(src string, dst *os.File) error {
	list, err := readXattr(func(buf []byte) (int, error) { return unix.Listxattr(src, buf) })
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			return nil
		}
		return err
	}
	for name := range bytes.SplitSeq(list, []byte{0}) {
		if len(name) == 0 {
			continue
		}
		value, err := readXattr(func(buf []byte) (int, error) { return unix.Getxattr(src, string(name), buf) })
		if err != nil {
			return err
		}
		if err := unix.Fsetxattr(int(dst.Fd()), string(name), value, 0); err != nil {
			return &os.PathError{Op: "setxattr " + string(name), Path: dst.Name(), Err: err}
		}
	}
	return nil
}

// readXattr runs read once to learn the size and again to fill a buffer of
// that size.
func readXattr(read func([]byte) (int, error)) ([]byte, error) {
	for range xattrReadAttempts {
		size, err := read(nil)
		if err != nil || size == 0 {
			return nil, err
		}
		buf := make([]byte, size)
		n, err := read(buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		return buf[:n], err
	}
	return nil, unix.ERANGE
}
