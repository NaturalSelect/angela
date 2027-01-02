package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

// fileSnapshot captures metadata about a config file at a point in time.
type fileSnapshot struct {
	Path    string
	Exists  bool
	Size    int64
	ModTime int64 // UnixNano
	Failure string
}

// StalenessResult contains the result of a staleness check.
type StalenessResult struct {
	Dirty   bool
	Changed []string
	Missing []string
	Errors  map[string]error // stat errors by path
}

// ConfigStaleness checks whether any tracked config files have changed on disk
// since the last snapshot. Returns dirty=true if any files changed or went
// missing, along with sorted lists of affected paths. Stat errors are
// captured in Errors map but still treated as non-existence for dirty detection.
//
// It takes writeMu.RLock, so it must not be called from a path that already
// holds writeMu.
func (s *ConfigStore) ConfigStaleness() StalenessResult {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	return s.configStalenessLocked()
}

func (r StalenessResult) includes(path string) bool {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return slices.Contains(r.Changed, path) || slices.Contains(r.Missing, path) || r.Errors[path] != nil
}

func (s *ConfigStore) configStalenessLocked() StalenessResult {
	var result StalenessResult
	result.Errors = make(map[string]error)

	current := s.snapshotPaths(s.trackedConfigPaths)
	for _, path := range s.trackedConfigPaths {
		snapshot, hadSnapshot := s.snapshots[path]
		file := current[path]
		if file.Failure != "" {
			result.Errors[path] = errors.New(file.Failure)
			result.Dirty = true
		}

		if !file.Exists {
			if hadSnapshot && snapshot.Exists {
				// File existed before but now missing
				result.Missing = append(result.Missing, path)
				result.Dirty = true
			}
			continue
		}

		// File exists now
		if !hadSnapshot || !snapshot.Exists {
			// File didn't exist before but does now
			result.Changed = append(result.Changed, path)
			result.Dirty = true
			continue
		}

		// Check for content or metadata changes
		if snapshot.Size != file.Size || snapshot.ModTime != file.ModTime {
			result.Changed = append(result.Changed, path)
			result.Dirty = true
		}
	}

	// Sort for deterministic output
	slices.Sort(result.Changed)
	slices.Sort(result.Missing)

	return result
}

// RefreshStalenessSnapshot captures fresh snapshots of all tracked config files.
// Call this after reloading config to clear dirty state.
func (s *ConfigStore) RefreshStalenessSnapshot() error {
	s.refreshSnapshots(s.trackedConfigPaths)
	return nil
}

func (s *ConfigStore) refreshSnapshots(paths []string) {
	if s.snapshots == nil {
		s.snapshots = make(map[string]fileSnapshot)
	}

	for path, snapshot := range s.snapshotPaths(paths) {
		s.snapshots[path] = snapshot
	}
}

func (s *ConfigStore) snapshotPaths(paths []string) map[string]fileSnapshot {
	if s.execution == nil {
		return snapshotFiles(paths)
	}
	var result map[string]fileSnapshot
	if err := s.execution.Request(context.Background(), "config.snapshots", paths, &result); err != nil {
		result = make(map[string]fileSnapshot, len(paths))
		for _, path := range paths {
			result[path] = fileSnapshot{Path: path, Failure: err.Error()}
		}
	}
	return result
}

func snapshotFiles(paths []string) map[string]fileSnapshot {
	result := make(map[string]fileSnapshot, len(paths))
	for _, path := range paths {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		info, err := os.Stat(path)
		exists := err == nil && !info.IsDir()

		snapshot := fileSnapshot{
			Path:   path,
			Exists: exists,
		}

		if exists {
			snapshot.Size = info.Size()
			snapshot.ModTime = info.ModTime().UnixNano()
		} else if err != nil && !os.IsNotExist(err) {
			snapshot.Failure = err.Error()
		}
		result[path] = snapshot
	}
	return result
}

// CaptureStalenessSnapshot captures snapshots for the given paths, building the
// tracked config paths list. Paths are deduplicated and normalized.
func (s *ConfigStore) CaptureStalenessSnapshot(paths []string) {
	// Build unique set of normalized paths
	seen := make(map[string]struct{})
	stack := s.configStack()
	for _, p := range slices.Concat(paths, stack.global, []string{stack.workspace}) {
		if p == "" {
			continue
		}
		// Normalize path
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		seen[abs] = struct{}{}
	}

	// Build sorted list for deterministic ordering
	s.trackedConfigPaths = make([]string, 0, len(seen))
	for p := range seen {
		s.trackedConfigPaths = append(s.trackedConfigPaths, p)
	}
	slices.Sort(s.trackedConfigPaths)

	// Capture initial snapshots
	s.RefreshStalenessSnapshot()
}

// captureStalenessSnapshot is an alias for CaptureStalenessSnapshot for internal use.
func (s *ConfigStore) captureStalenessSnapshot(paths []string) {
	s.CaptureStalenessSnapshot(paths)
}
