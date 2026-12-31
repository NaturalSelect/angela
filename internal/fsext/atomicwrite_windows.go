//go:build windows

package fsext

import (
	"errors"

	"golang.org/x/sys/windows"
)

// NOTE: PSEC disallows creating hard links. A same-directory move without
// MOVEFILE_REPLACE_EXISTING also fails atomically if the destination exists.
func PublishNewFile(tmp, path string) error {
	from, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, 0)
}

// isTransientRenameError reports whether err is a Windows rename
// failure that can resolve on its own: replacing the destination fails
// while another handle (a concurrent reader, antivirus, or the search
// indexer) is briefly open on it without FILE_SHARE_DELETE.
func isTransientRenameError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
