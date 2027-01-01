package sandbox

import "path/filepath"

// NOTE: Validate raw components before cleaning, as PSEC does at launch.
func relativeGrant(cwd, raw string) (string, error) {
	return absolutePSECPath(cwd, raw)
}

func CheckStatePath(path string) error {
	_, err := PSECPath(filepath.Dir(path), path)
	return err
}

func EnsureStateDir(path string) error {
	_, err := EnsurePSECDirectory(filepath.Dir(path), path)
	return err
}
