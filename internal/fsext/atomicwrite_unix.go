//go:build !windows

package fsext

import "os"

// NOTE: The caller must remove tmp even after successful publication.
func PublishNewFile(tmp, path string) error {
	return os.Link(tmp, path)
}

// isTransientRenameError reports whether err is a rename failure that
// can resolve on its own. Only Windows has such failures.
func isTransientRenameError(error) bool { return false }
