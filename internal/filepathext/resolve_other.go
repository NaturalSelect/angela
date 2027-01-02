//go:build !windows

package filepathext

import "path/filepath"

func ResolveExisting(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
