//go:build !windows || !amd64

package shim

import (
	"context"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

func (s *Supervisor) preflight(cfg sandbox.Config) error {
	cmd, err := sandbox.WorkerCommand(context.Background(), s.image, nil, s.options.Directory, cfg)
	if err != nil {
		return err
	}
	for _, f := range cmd.ExtraFiles {
		_ = f.Close()
	}
	return nil
}
