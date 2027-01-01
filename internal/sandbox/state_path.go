//go:build !windows || !amd64

package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// NOTE: A link followed by .. need not name the lexical parent.
func relativeGrant(cwd, raw string) (string, error) {
	path := cwd
	for part := range strings.SplitSeq(raw, string(filepath.Separator)) {
		if part == ".." {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return "", err
			}
			if !sameDenyPath(path, resolved) {
				return "", fmt.Errorf("parent traversal through symlink at %q", path)
			}
		}
		path = filepath.Join(path, part)
	}
	return path, nil
}

// NOTE: Windows x64 uses the stricter PSEC path walk instead.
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
