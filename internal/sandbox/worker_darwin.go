package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

// WorkerCommand starts the worker directly. Seatbelt applies the profile
// in the new process before it accepts requests.
func WorkerCommand(ctx context.Context, executable string, args []string, cwd string, cfg Config) (*exec.Cmd, error) {
	if !cfg.AllowNetwork {
		return nil, fmt.Errorf("sandbox worker: restricting child network access is not supported on macOS: %w", ErrNotSupported)
	}
	if len(cfg.Deny) > 0 {
		if _, err := workerDenyTargets(cwd, executable, cfg); err != nil {
			return nil, err
		}
	}
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = cwd
	return cmd, nil
}

// EnterWorker checks the paths again in the worker before applying Seatbelt.
func EnterWorker(cfg Config) error {
	if entered.Load() {
		return fmt.Errorf("sandbox worker must enter in a fresh process")
	}
	if len(cfg.Deny) > 0 {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		if _, err := workerDenyTargets(cwd, executable, cfg); err != nil {
			return err
		}
	}
	if err := cfg.checkProtectedFiles(""); err != nil {
		return err
	}
	return SeatbeltSandbox{}.EnterSandbox(cfg)
}
