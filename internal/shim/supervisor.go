package shim

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

const (
	Ready       = "ready"
	Switching   = "switching"
	Unavailable = "unavailable"

	controlTimeout = 35 * time.Second
)

var (
	ErrUnavailable      = errors.New("execution worker unavailable; check sandbox status before continuing")
	ErrActiveOperations = errors.New("wait for active turns, tools and service requests to finish")
)

type Options struct {
	Directory       string
	Home            string
	Required        []string
	Defaults        sandbox.Config
	Switchable      bool
	NoDockerSandbox bool

	// NOTE: Only worker state needs write grants. Required also includes
	// host files and the executable, which must not be explicitly denied.
	requiredWriteDirs []string
}

type Supervisor struct {
	options       Options
	image         string
	identity      os.FileInfo
	bootstrap     []string
	platform      platformLaunch
	transition    sync.Mutex
	mu            sync.Mutex
	state         State
	current       *process
	active        int
	preflightDone chan struct{}
	handler       Handler
	callbacks     sync.WaitGroup
	onLoss        func(State)
	configure     func(context.Context, Client) error
	closed        bool
	cleanupErr    error
}

func Start(ctx context.Context, opts Options, policy sandbox.Policy) (*Supervisor, error) {
	image, err := os.Executable()
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(image)
	if err != nil {
		return nil, err
	}
	opts.Required = append(slices.Clone(opts.Required), opts.Directory, image)
	opts.Defaults = cloneConfig(opts.Defaults)
	if len(policy.Config.ProtectedFiles) > 0 {
		opts.Defaults.ProtectedFiles = sandbox.DedupePaths(slices.Concat(opts.Defaults.ProtectedFiles, policy.Config.ProtectedFiles))
	}
	s := &Supervisor{options: opts, image: image, identity: info, bootstrap: bootstrapEnv(), platform: capturePlatformLaunch(), state: State{Phase: Switching, Switchable: opts.Switchable, Defaults: opts.Defaults}}
	prepared, err := s.prepare(policy)
	if err != nil {
		return nil, err
	}
	if err := s.launchAndActivate(ctx, prepared); err != nil {
		return nil, err
	}
	return s, nil
}

// NOTE: Initial config discovery uses the protected worker before the app exists.
func (s *Supervisor) Bind(ctx context.Context, handler Handler, configure func(context.Context, Client) error) error {
	s.transition.Lock()
	defer s.transition.Unlock()
	s.mu.Lock()
	s.handler, s.configure = handler, configure
	s.mu.Unlock()
	return configure(ctx, s)
}

// NOTE: Pin additional application state after protected project discovery.
// This can only add conflicts, never grant access.
func (s *Supervisor) RequirePaths(paths []string, writeDirs ...string) error {
	s.transition.Lock()
	defer s.transition.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil || s.state.Phase != Ready || s.configure != nil {
		return ErrUnavailable
	}
	for _, path := range paths {
		if s.state.Policy.Config.Denies(path) {
			return fmt.Errorf("sandbox deny conflicts with required path %q", path)
		}
	}
	for _, dir := range writeDirs {
		if s.state.Status.FilesystemRestricted && !s.state.Status.AllowsWriteDirectory(dir) {
			return missingWriteGrant(dir)
		}
	}
	s.options.Required = append(s.options.Required, paths...)
	s.options.requiredWriteDirs = append(s.options.requiredWriteDirs, writeDirs...)
	return nil
}

func missingWriteGrant(dir string) error {
	return fmt.Errorf("sandbox cannot write to the data directory %q; add a read-write directory grant or restart with --sandbox-rw %q", dir, dir)
}

func (s *Supervisor) OnLoss(notify func(State)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onLoss = notify
}

func (s *Supervisor) checkImage() error {
	fi, err := os.Stat(s.image)
	if err != nil || !os.SameFile(fi, s.identity) {
		return errors.New("the Angela executable changed; restart Angela before changing sandbox")
	}
	return nil
}

func (s *Supervisor) prepare(policy sandbox.Policy) (sandbox.Policy, error) {
	if err := s.checkImage(); err != nil {
		return sandbox.Policy{}, err
	}
	if !policy.Enabled {
		return sandbox.Policy{}, nil
	}
	// NOTE: Replacing the worker cannot change which files the host trusts.
	policy.Config.ProtectedFiles = s.options.Defaults.ProtectedFiles
	policy.Config = cloneConfig(policy.Config)
	prepared, err := sandbox.PreparePolicy(s.options.Directory, s.options.Home, policy, s.options.Required...)
	if err != nil {
		return sandbox.Policy{}, err
	}
	for _, dir := range s.options.requiredWriteDirs {
		if err := sandbox.CheckStatePath(dir); err != nil {
			return sandbox.Policy{}, err
		}
		if !prepared.Config.AllowsWriteDirectory(dir) {
			return sandbox.Policy{}, missingWriteGrant(dir)
		}
	}
	if err := s.preflight(prepared.Config); err != nil {
		return sandbox.Policy{}, err
	}
	return prepared, nil
}

func (s *Supervisor) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state
	st.Defaults = cloneConfig(st.Defaults)
	st.Policy.Config = cloneConfig(st.Policy.Config)
	st.Status.ReadDirs = slices.Clone(st.Status.ReadDirs)
	st.Status.WriteDirs = slices.Clone(st.Status.WriteDirs)
	st.Status.ReadFiles = slices.Clone(st.Status.ReadFiles)
	st.Status.WriteFiles = slices.Clone(st.Status.WriteFiles)
	st.Status.Deny = slices.Clone(st.Status.Deny)
	st.Status.UnixSockets = slices.Clone(st.Status.UnixSockets)
	return st
}

func cloneConfig(c sandbox.Config) sandbox.Config {
	c.ReadOnly = slices.Clone(c.ReadOnly)
	c.ReadWrite = slices.Clone(c.ReadWrite)
	c.ReadOnlyFiles = slices.Clone(c.ReadOnlyFiles)
	c.ReadWriteFiles = slices.Clone(c.ReadWriteFiles)
	c.UnixSockets = slices.Clone(c.UnixSockets)
	c.Deny = slices.Clone(c.Deny)
	c.ProtectedFiles = slices.Clone(c.ProtectedFiles)
	return c
}

func (s *Supervisor) Generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Generation
}

func (s *Supervisor) acquire() (*process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.state.Phase != Ready || s.current == nil {
		return nil, ErrUnavailable
	}
	s.active++
	return s.current, nil
}

func (s *Supervisor) release() {
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
}

func (s *Supervisor) Admit() (func(), error) {
	_, err := s.acquire()
	if err != nil {
		return nil, err
	}
	return s.release, nil
}

// NOTE: Pending notices have not resolved any tools yet. They can use
// whichever generation survives a concurrent switch.
func (s *Supervisor) AdmitAfterChange() (func(), error) {
	s.transition.Lock()
	defer s.transition.Unlock()
	return s.Admit()
}

func (s *Supervisor) Call(ctx context.Context, method string, body []byte) ([]byte, error) {
	p, err := s.acquire()
	if err != nil {
		return nil, err
	}
	defer s.release()
	return p.peer.Call(ctx, method, body)
}

func (s *Supervisor) Request(ctx context.Context, method string, in, out any) error {
	p, err := s.acquire()
	if err != nil {
		return err
	}
	defer s.release()
	return p.peer.Request(ctx, method, in, out)
}

// NOTE: Control is for short worker updates, not ordinary tools that can
// wait for user input or take an arbitrary amount of time.
func (s *Supervisor) Control(ctx context.Context, method string, in any) error {
	p, err := s.acquire()
	if err != nil {
		return err
	}
	defer s.release()
	return s.liveControl(ctx, p, method, in)
}

func (s *Supervisor) liveControl(ctx context.Context, p *process, method string, in any) error {
	// NOTE: Caller cancellation requests a reply. Only a missed hard
	// deadline should disconnect an otherwise healthy worker.
	deadline := time.AfterFunc(controlTimeout, func() {
		_ = p.peer.shutdown(context.DeadlineExceeded)
	})
	err := p.peer.Request(ctx, method, in, nil)
	if !deadline.Stop() {
		s.unavailable(p, "worker control timed out; the update was not confirmed")
		return context.DeadlineExceeded
	}
	if p.peer.Err() != nil {
		s.disconnected(p)
	}
	return err
}

func (s *Supervisor) callback(generation uint64) Handler {
	return func(ctx context.Context, method string, data []byte) ([]byte, error) {
		s.mu.Lock()
		// NOTE: A refused switch keeps this worker and its pending events.
		for s.preflightDone != nil && s.state.Generation == generation {
			done := s.preflightDone
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
			}
			s.mu.Lock()
		}
		if s.closed || s.state.Phase != Ready || s.state.Generation != generation || s.handler == nil {
			s.mu.Unlock()
			return nil, ErrUnavailable
		}
		h := s.handler
		s.active++
		s.callbacks.Add(1)
		s.mu.Unlock()
		defer s.callbacks.Done()
		defer s.release()
		return h(ctx, method, data)
	}
}

// NOTE: A failed reap blocks later attempts even if startup never finished.
func (s *Supervisor) checkCleanup(err error) error {
	if err == nil {
		return nil
	}
	s.cleanupErr = fmt.Errorf("could not verify execution worker cleanup: %w", err)
	return s.cleanupErr
}

func (s *Supervisor) launchAndActivate(ctx context.Context, policy sandbox.Policy) error {
	s.mu.Lock()
	s.state.Generation++
	generation := s.state.Generation
	s.mu.Unlock()
	p, status, err := s.launch(ctx, generation, policy)
	if err != nil {
		return s.failTransition(err)
	}
	return s.activate(ctx, p, generation, policy, status)
}

func (s *Supervisor) activate(ctx context.Context, p *process, generation uint64, policy sandbox.Policy, status sandbox.Status) error {
	if s.configure != nil {
		err := p.withControlDeadline(ctx, func(ctx context.Context) error {
			return s.configure(ctx, scopedClient{p.peer, generation})
		})
		if err != nil {
			cleanupErr := s.checkCleanup(p.stop())
			return s.failTransition(errors.Join(err, cleanupErr))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = p
	s.state.Phase, s.state.Failure = Ready, ""
	s.state.Policy, s.state.Status = policy, status
	go s.watch(p)
	return nil
}

func (s *Supervisor) failTransition(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Phase, s.state.Failure = Unavailable, err.Error()
	return err
}

func (s *Supervisor) watch(p *process) {
	<-p.peer.Done()
	s.disconnected(p)
}

func (s *Supervisor) disconnected(p *process) {
	s.unavailable(p, fmt.Sprintf("worker disconnected: %v; effects of interrupted operations are uncertain, inspect files before retrying", p.peer.Err()))
}

// NOTE: Once the parent publishes new settings an old worker cannot be used.
func (s *Supervisor) RejectSettings(cause error) {
	s.mu.Lock()
	p := s.current
	s.mu.Unlock()
	s.unavailable(p, "worker settings were not confirmed: "+cause.Error())
}

func (s *Supervisor) unavailable(p *process, failure string) {
	s.mu.Lock()
	if s.current != p || s.closed || s.state.Phase == Unavailable {
		s.mu.Unlock()
		return
	}
	// NOTE: A review of a live worker cannot authorize recovery after loss.
	s.state.Generation++
	s.state.Phase = Unavailable
	s.state.Status = sandbox.Status{}
	s.state.Failure = failure
	notify := s.onLoss
	if notify != nil {
		s.active++
		s.callbacks.Add(1)
	}
	s.mu.Unlock()
	if notify != nil {
		// NOTE: Rejection can hold the config write lock. Loss handlers may
		// need that lock, but admission must close synchronously.
		go func() {
			defer s.callbacks.Done()
			defer s.release()
			notify(s.State())
		}()
	}
}

func (s *Supervisor) Change(ctx context.Context, expected uint64, policy sandbox.Policy, checkIdle func() error) error {
	if !s.transition.TryLock() {
		return errors.New("sandbox transition in progress")
	}
	defer s.transition.Unlock()
	s.mu.Lock()
	switch {
	case s.closed || !s.state.Switchable:
		s.mu.Unlock()
		return errors.New("this workspace has a fixed sandbox policy")
	case s.cleanupErr != nil:
		s.mu.Unlock()
		return s.cleanupErr
	case expected != s.state.Generation:
		s.mu.Unlock()
		return errors.New("sandbox changed; review the current policy again")
	case s.active != 0:
		s.mu.Unlock()
		return ErrActiveOperations
	}
	old, previous := s.current, s.state.Phase
	s.preflightDone = make(chan struct{})
	s.state.Phase = Switching
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.preflightDone != nil {
			if s.state.Phase == Switching {
				s.state.Phase = previous
			}
			close(s.preflightDone)
			s.preflightDone = nil
		}
		s.mu.Unlock()
	}()
	if err := checkIdle(); err != nil {
		return err
	}
	prepared, err := s.prepare(policy)
	if err != nil {
		return err
	}
	if old != nil && previous == Ready {
		if err := s.liveControl(ctx, old, "worker.idle", nil); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.state.Phase != Switching {
		s.mu.Unlock()
		return ErrUnavailable
	}
	// NOTE: Release pending callbacks before shutdown joins their senders.
	close(s.preflightDone)
	s.preflightDone = nil
	s.current = nil
	s.state.Status = sandbox.Status{}
	s.mu.Unlock()
	if old != nil {
		if err := s.checkCleanup(old.stop()); err != nil {
			return s.failTransition(err)
		}
	}
	return s.launchAndActivate(ctx, prepared)
}

func (s *Supervisor) Close() error {
	s.transition.Lock()
	defer s.transition.Unlock()
	s.mu.Lock()
	p := s.current
	s.closed, s.current, s.state.Phase = true, nil, Unavailable
	s.mu.Unlock()
	var err error
	if p != nil {
		err = p.stop()
	}
	s.callbacks.Wait()
	return err
}

func (p *process) control(ctx context.Context, method string, in, out any) error {
	return p.withControlDeadline(ctx, func(ctx context.Context) error {
		return p.peer.Request(ctx, method, in, out)
	})
}

// NOTE: Only startup and shutdown can close the peer on cancellation.
// A dispatched call would otherwise wait for a terminal reply.
func (p *process) withControlDeadline(ctx context.Context, run func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = p.peer.shutdown(ctx.Err()) })
	err := run(ctx)
	stop()
	if cause := ctx.Err(); cause != nil {
		// NOTE: A successful reply can race the cancellation callback.
		_ = p.peer.shutdown(cause)
		return cause
	}
	return err
}
