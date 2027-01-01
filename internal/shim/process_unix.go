//go:build unix

package shim

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

func (s *Supervisor) spawn(args []string, f [3]*os.File, policy sandbox.Policy) (*process, error) {
	cmd := exec.CommandContext(context.Background(), s.image, args...)
	if policy.Enabled {
		var err error
		cmd, err = sandbox.WorkerCommand(context.Background(), s.image, args, s.options.Directory, policy.Config)
		if err != nil {
			return nil, err
		}
	}
	for _, file := range cmd.ExtraFiles {
		defer file.Close()
	}
	cmd.Dir, cmd.Env = s.options.Directory, s.bootstrap
	cmd.Stdin, cmd.Stdout, cmd.Stderr = f[0], f[1], f[2]
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// NOTE: One new session owns the worker and its separate job groups.
	cmd.SysProcAttr.Setsid = true
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	kill := func() error {
		// Target the worker handle, not a possibly recycled group number.
		// The exit path handles every group in the private session.
		err := cmd.Process.Kill()
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	wait := func() error {
		// Keep the exited leader waitable until the last session scan so its
		// PID cannot be reused as another session's ID.
		cleanup := waitAndDrainSession(cmd.Process.Pid)
		err := cmd.Wait()
		// NOTE: A nonzero exit is reported through the broken pipe. Only a
		// failure to reap or drain should prevent explicit recovery.
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = nil
		}
		return errors.Join(err, cleanup)
	}
	return newProcess(wait, kill), nil
}

func privateStreams() (*os.File, *os.File, error) {
	var streams [2]*os.File
	dev, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	defer dev.Close()
	for i := range streams {
		fd, err := unix.FcntlInt(uintptr(i), unix.F_DUPFD_CLOEXEC, 3)
		if err != nil {
			return nil, nil, err
		}
		if err := unix.SetNonblock(fd, true); err != nil {
			return nil, nil, err
		}
		streams[i] = os.NewFile(uintptr(fd), "worker pipe")
		if err := unix.Dup2(int(dev.Fd()), i); err != nil {
			return nil, nil, err
		}
	}
	return streams[0], streams[1], nil
}
