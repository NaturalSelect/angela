package sandbox

import "path/filepath"

func CheckStatePath(path string) error {
	_, err := PSECPath(filepath.Dir(path), path)
	return err
}

func EnsureStateDir(path string) error {
	_, err := EnsurePSECDirectory(filepath.Dir(path), path)
	return err
}
