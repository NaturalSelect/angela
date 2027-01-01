//go:build !unix && !(windows && amd64)

package sandbox

func CheckStatePath(string) error { return ErrNotSupported }
func EnsureStateDir(string) error { return ErrNotSupported }
