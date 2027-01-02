//go:build !linux && !darwin && !(windows && amd64)

package sandbox

import (
	"context"
	"os/exec"
)

// WorkerCommand refuses to start an unconfined worker.
func WorkerCommand(context.Context, string, []string, string, Config) (*exec.Cmd, error) {
	return nil, ErrNotSupported
}

// EnterWorker cannot enforce a policy on this platform.
func EnterWorker(Config) error { return ErrNotSupported }
