//go:build !unix && !(windows && amd64)

package sandbox

func EnsureStateDir(string) error { return ErrNotSupported }
