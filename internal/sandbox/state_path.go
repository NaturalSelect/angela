//go:build !windows || !amd64

package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func canonicalDenyPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if !sameDenyPath(path, resolved) {
		return "", fmt.Errorf("unsafe symbolic link in path %q", path)
	}
	return resolved, nil
}

// NOTE: Only accept platform aliases, not links a workspace can retarget.
func sameDenyPath(path, resolved string) bool {
	if path == resolved {
		return true
	}
	switch runtime.GOOS {
	case "windows":
		return strings.EqualFold(path, resolved)
	case "darwin":
		return resolved == "/private"+path && coveredByDirectory(privatePrefixes, path)
	}
	return false
}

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

func (s Status) coversWriteDirectory(path string) bool {
	return coveredByDirectory(s.WriteDirs, path)
}

func IsStateAncestor(dir, path string) bool {
	return withinDirectory(dir, path)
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
