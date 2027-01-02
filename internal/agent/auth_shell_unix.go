//go:build !windows

package agent

import (
	"context"
	"os"
	"os/exec"

	"github.com/NaturalSelect/angela/internal/executil"
)

func startAuthShell(ctx context.Context, dir, command string, stdout, stderr *os.File) (func() error, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, stdout, stderr
	executil.CancelProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}
