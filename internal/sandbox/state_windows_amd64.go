package sandbox

import "path/filepath"

// NOTE: The handle walk expands DOS short names without following links.
func canonicalDenyPath(path string) (string, error) {
	canonical, _, err := resolvePSECPath("", path, psecExisting)
	return canonical, err
}

// NOTE: Validate raw components before cleaning, as PSEC does at launch.
func relativeGrant(cwd, raw string) (string, error) {
	return absolutePSECPath(cwd, raw)
}

func (s Status) coversWriteDirectory(path string) bool {
	if coveredByDirectory(s.WriteDirs, path) {
		return true
	}
	// NOTE: A parent's data directory can still use a short workspace name.
	if s.Backend != BackendPSEC {
		return false
	}
	canonical, err := PSECPath("", path)
	return err == nil && !deniesPath(s.Deny, canonical) && coveredByDirectory(s.WriteDirs, canonical)
}

func IsStateAncestor(dir, path string) bool {
	if withinDirectory(dir, path) {
		return true
	}
	// NOTE: Git reports long names even when the workspace uses DOS aliases.
	// Only walk the known path, never a proposed ancestor from the worker.
	canonical, _, err := resolvePSECPath("", path, psecExisting)
	return err == nil && withinDirectory(dir, canonical)
}

func CheckStatePath(path string) error {
	_, err := PSECPath(filepath.Dir(path), path)
	return err
}

func EnsureStateDir(path string) error {
	_, err := EnsurePSECDirectory(filepath.Dir(path), path)
	return err
}
