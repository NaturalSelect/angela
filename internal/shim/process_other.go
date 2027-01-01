//go:build !unix && !(windows && amd64)

package shim

import (
	"os"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

func (s *Supervisor) spawn([]string, [3]*os.File, sandbox.Policy) (*process, error) {
	return nil, sandbox.ErrNotSupported
}

func privateStreams() (*os.File, *os.File, error) {
	return nil, nil, sandbox.ErrNotSupported
}
