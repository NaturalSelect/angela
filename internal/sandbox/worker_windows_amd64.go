package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync/atomic"

	"github.com/NaturalSelect/angela/internal/sandbox/internal/psec"
)

type WorkerExitError uint32

func (e WorkerExitError) Error() string { return fmt.Sprintf("worker exited with status %d", e) }

// WindowsWorkerLaunch keeps automatic grants and the host temp comparison
// local to the supervisor, independent of worker policy and environment.
type WindowsWorkerLaunch struct {
	hostTemp string
	tools    []psecToolDirectory
}

// CaptureWindowsWorkerLaunch must run before reading any project input,
// even when the first worker will be unconfined.
func CaptureWindowsWorkerLaunch() WindowsWorkerLaunch {
	temp := os.TempDir()
	return WindowsWorkerLaunch{hostTemp: temp, tools: psecToolDirectories(temp)}
}

// Start starts a worker in a kill-on-close job. Args excludes
// the executable. The caller owns the streams and can close the child ends
// immediately after this returns.
func (w WindowsWorkerLaunch) Start(ctx context.Context, executable string, args []string, cwd string, env []string, streams [3]*os.File, policy Policy) (pid int, wait func() error, kill func() error, err error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, nil, err
	}
	launch := psecLaunch{
		args:     append([]string{executable}, args...),
		environ:  env,
		hostTemp: w.hostTemp,
		streams:  streams,
		startup:  PSECStartup{WorkingDir: cwd},
	}
	child, err := w.startWorker(ctx, launch, policy)
	if err != nil {
		return 0, nil, nil, err
	}

	// Reap even if the caller is still trying to read the worker's hello.
	// A surviving descendant could otherwise hold the IPC pipe open.
	stop := context.AfterFunc(ctx, func() { _ = child.kill() })
	done := make(chan struct{})
	var result error
	go func() {
		defer close(done)
		defer stop()
		code, err := child.wait(ctx)
		if err == nil && code != 0 {
			err = WorkerExitError(code)
		}
		result = err
	}()
	wait = func() error {
		<-done
		return result
	}
	return child.pid, wait, child.kill, nil
}

func (w WindowsWorkerLaunch) startWorker(ctx context.Context, launch psecLaunch, policy Policy) (*psecProcess, error) {
	if !policy.Enabled {
		return launch.startJob(ctx, nil)
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if launch.args[0] != self {
		return nil, errors.New("PSEC worker must use the supervisor executable")
	}
	api, err := psecForLaunch()
	if err != nil {
		return nil, err
	}
	launch.startup.OriginalDir, err = os.Getwd()
	if err != nil {
		return nil, err
	}
	prepared, err := w.preparePolicy(launch.startup.WorkingDir, policy.Config, api.support)
	if err != nil {
		return nil, err
	}
	launch.startup.WorkingDir = prepared.workingDir
	launch.grants = prepared.grants
	launch.workerConfig = &policy.Config
	return launch.spawn(ctx, api, prepared.wire)
}

func (w WindowsWorkerLaunch) preparePolicy(cwd string, cfg Config, support psec.Support) (psecPolicy, error) {
	if w.hostTemp == "" {
		return psecPolicy{}, errors.New("missing PSEC host temporary directory")
	}
	return preparePSECPolicy(cwd, cfg, w.tools, support)
}

// Preflight checks the same captured tool directories that Start reopens.
func (w WindowsWorkerLaunch) Preflight(cwd string, cfg Config) error {
	api, err := psecForLaunch()
	if err != nil {
		return err
	}
	_, err = w.preparePolicy(cwd, cfg, api.support)
	return err
}

var workerStartup atomic.Pointer[Config]

// AcceptWorkerStartup verifies the supervisor and restores IPC stdin before
// the worker exchanges its hello. An unconfined worker has no handoff.
func AcceptWorkerStartup() (bool, error) {
	var cfg Config
	_, received, err := acceptPSECStartup(&cfg)
	if received {
		workerStartup.Store(&cfg)
	}
	return received, err
}

// EnterWorker verifies that IPC requested the policy applied at creation.
// Windows cannot enter or change PSEC in a running process.
func EnterWorker(cfg Config) error {
	startup := workerStartup.Load()
	if startup == nil {
		return fmt.Errorf("missing verified PSEC worker startup: %w", ErrNotSupported)
	}
	if !reflect.DeepEqual(cfg, *startup) {
		return errors.New("worker policy does not match PSEC startup")
	}
	return nil
}
