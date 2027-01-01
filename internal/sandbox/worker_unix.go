//go:build linux || darwin

package sandbox

import (
	"fmt"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
)

type denyTarget struct {
	path string
	dir  bool
}

// Repeat policy validation at launch: a workspace can change between
// preparation and exec. In particular, never follow a replacement symlink
// or claim to protect a file that has another name outside its mask.
func workerDenyTargets(cwd, executable string, cfg Config) ([]denyTarget, error) {
	if !filepath.IsAbs(cwd) || !filepath.IsAbs(executable) {
		return nil, fmt.Errorf("sandbox deny requires absolute worker and working directory paths")
	}
	// Check that validation and mask selection see the same objects, not
	// just the same filenames.
	before := make([]unix.Stat_t, len(cfg.Deny))
	for i, path := range cfg.Deny {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return nil, fmt.Errorf("sandbox deny %q: expected a prepared absolute path", path)
		}
		if err := unix.Lstat(path, &before[i]); err != nil {
			return nil, fmt.Errorf("sandbox deny %q: %w", path, err)
		}
	}
	policy, err := PreparePolicy(cwd, "", Policy{Enabled: true, Config: cfg}, executable)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(policy.Config.Deny, cfg.Deny) {
		return nil, fmt.Errorf("sandbox deny paths changed or were not prepared")
	}

	targets := make([]denyTarget, 0, len(cfg.Deny))
	for i, path := range cfg.Deny {
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return nil, fmt.Errorf("sandbox deny %q: %w", path, err)
		}
		if st.Dev != before[i].Dev || st.Ino != before[i].Ino {
			return nil, fmt.Errorf("sandbox deny %q: target changed during validation", path)
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			targets = append(targets, denyTarget{path: path, dir: true})
		case unix.S_IFREG:
			if st.Nlink != 1 {
				return nil, fmt.Errorf("sandbox deny %q: file has multiple hard links", path)
			}
			targets = append(targets, denyTarget{path: path})
		default:
			return nil, fmt.Errorf("sandbox deny %q: not a regular file or directory", path)
		}
	}
	return targets, nil
}
