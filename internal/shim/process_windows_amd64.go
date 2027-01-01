package shim

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/windows"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

type platformLaunch = sandbox.WindowsWorkerLaunch

func capturePlatformLaunch() platformLaunch {
	return sandbox.CaptureWindowsWorkerLaunch()
}

func (s *Supervisor) spawn(args []string, streams [3]*os.File, policy sandbox.Policy) (*process, error) {
	_, wait, kill, err := s.platform.Start(context.Background(), s.image, args, s.options.Directory, s.bootstrap, streams, policy)
	if err != nil {
		return nil, err
	}
	return newProcess(func() error {
		err := wait()
		var exit sandbox.WorkerExitError
		if errors.As(err, &exit) {
			return nil
		}
		return err
	}, kill), nil
}

func (s *Supervisor) preflight(cfg sandbox.Config) error {
	return s.platform.Preflight(s.options.Directory, cfg)
}

func privateStreams() (*os.File, *os.File, error) {
	if _, err := sandbox.AcceptWorkerStartup(); err != nil {
		return nil, nil, err
	}
	input, output := os.Stdin, os.Stdout
	for _, file := range []*os.File{input, output} {
		if err := windows.SetHandleInformation(windows.Handle(file.Fd()), windows.HANDLE_FLAG_INHERIT, 0); err != nil {
			return nil, nil, err
		}
	}
	dev, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	os.Stdin, os.Stdout = dev, dev
	for _, stream := range []uint32{windows.STD_INPUT_HANDLE, windows.STD_OUTPUT_HANDLE} {
		if err := windows.SetStdHandle(stream, windows.Handle(dev.Fd())); err != nil {
			return nil, nil, err
		}
	}
	return input, output, nil
}
