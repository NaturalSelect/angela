package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"

	"golang.org/x/sys/windows"
)

func startAuthShell(ctx context.Context, dir, command string, stdout, stderr *os.File) (func() error, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create auth job: %w", err)
	}

	// NOTE: Hold sh at a builtin until children will inherit the job. Killing
	// just the shell can leave a login helper holding both output pipes open.
	cmd := exec.CommandContext(ctx, "sh", "-c", "read -r _ || exit 1\n"+command)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, stdout, stderr
	cmd.Cancel = func() error { return windows.TerminateJobObject(job, 1) }
	gate, err := cmd.StdinPipe()
	if err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	wait := func() error {
		// NOTE: Wait synchronizes with the context watcher using the job.
		defer windows.CloseHandle(job)
		return cmd.Wait()
	}
	err = releaseAuthShell(ctx, cmd.Process, job, gate)
	gate.Close()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = wait()
		return nil, fmt.Errorf("start auth job: %w", err)
	}
	return wait, nil
}

func releaseAuthShell(ctx context.Context, process *os.Process, job windows.Handle, gate io.Writer) error {
	var assignErr error
	err := process.WithHandle(func(handle uintptr) {
		assignErr = windows.AssignProcessToJobObject(job, windows.Handle(handle))
	})
	if err != nil {
		return err
	}
	if assignErr != nil {
		return assignErr
	}
	// NOTE: Cancellation may have terminated the job while it was empty.
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = io.WriteString(gate, "\n")
	return err
}
