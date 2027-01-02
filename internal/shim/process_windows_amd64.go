package shim

import (
	"context"
	"crypto/rand"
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

// NOTE: PSEC cannot nest. The launcher owns both jobs and passes only the
// worker's private streams to the separately confined application.
func StartFixedWorker(cwd, data string, cfg sandbox.Config) (*sandbox.PSECExecution, func() error, error) {
	image, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	dev, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return nil, nil, err
	}
	defer dev.Close()
	input, send, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer input.Close()
	receive, output, err := os.Pipe()
	if err != nil {
		send.Close()
		return nil, nil, err
	}
	defer output.Close()
	s := Supervisor{image: image, options: Options{Directory: cwd}, bootstrap: bootstrapEnv(), platform: capturePlatformLaunch()}
	nonce := rand.Text()
	p, err := s.spawn([]string{workerArg, nonce}, [3]*os.File{input, output, dev}, sandbox.Policy{Enabled: true, Config: cfg})
	if err != nil {
		receive.Close()
		send.Close()
		return nil, nil, err
	}
	worker := &sandbox.PSECExecution{Config: cfg, Nonce: nonce, DataDir: data, Pipes: [2]*os.File{receive, send}}
	return worker, p.reap, nil
}

func AttachFixedWorker(ctx context.Context, worker *sandbox.PSECExecution) (*Supervisor, error) {
	const generation = 1
	s := &Supervisor{state: State{Generation: generation, Phase: Switching}}
	policy := sandbox.Policy{Enabled: true, Config: worker.Config}
	peer := NewPeer(worker.Pipes[0], worker.Pipes[1], s.callback(generation))
	// NOTE: Only the launcher can reap this process. The command owns the
	// connection and must never start a replacement.
	p := &process{peer: peer, done: peer.Done(), kill: peer.Close}
	status, err := p.handshake(ctx, hello{protocolVersion, generation, worker.Nonce, policy, true})
	if err != nil {
		peer.Close()
		return nil, err
	}
	if err := s.activate(ctx, p, generation, policy, status); err != nil {
		return nil, err
	}
	return s, nil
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
