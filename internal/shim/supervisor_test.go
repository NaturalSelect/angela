package shim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

type probe struct{ client Client }

func (p probe) Handle(ctx context.Context, method string, data []byte) ([]byte, error) {
	switch method {
	case "pid":
		return json.Marshal(os.Getpid())
	case "reverse":
		return p.client.Call(ctx, "answer", data)
	case "read":
		return os.ReadFile(string(data))
	case "crash":
		os.Exit(31)
	}
	return nil, errors.New("invalid probe")
}
func (probe) Idle() error                    { return nil }
func (probe) Shutdown(context.Context) error { return nil }

func TestMain(m *testing.M) {
	if IsWorker(os.Args) {
		if err := Serve(os.Args, func(_ context.Context, c Client) Runtime { return probe{c} }); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func newSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	s, err := Start(t.Context(), Options{Directory: t.TempDir(), Switchable: true}, sandbox.Policy{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSupervisorReplacement(t *testing.T) {
	s := newSupervisor(t)
	ctx := t.Context()
	idle := func() error { return nil }
	require.NoError(t, s.Bind(ctx, func(_ context.Context, method string, data []byte) ([]byte, error) {
		if method != "answer" {
			return nil, errors.New("unexpected callback")
		}
		return data, nil
	}, func(context.Context, Client) error { return nil }))
	var first, next int
	require.NoError(t, s.Request(ctx, "pid", nil, &first))
	require.NotEqual(t, os.Getpid(), first)
	require.NoError(t, s.Request(ctx, "reverse", first, &next))
	require.Equal(t, first, next)
	generation := s.Generation()
	release, err := s.Admit()
	require.NoError(t, err)
	require.ErrorIs(t, s.Change(ctx, generation, sandbox.Policy{}, idle), ErrActiveOperations)
	release()
	bad := sandbox.Policy{Enabled: true, Config: sandbox.Config{Deny: []string{"missing"}}}
	require.ErrorContains(t, s.Change(ctx, generation, bad, idle), "missing")
	require.Equal(t, Ready, s.State().Phase)
	require.NoError(t, s.Request(ctx, "pid", nil, &next))
	require.Equal(t, first, next)
	require.NoError(t, s.Change(ctx, generation, sandbox.Policy{}, idle))
	require.NoError(t, s.Request(ctx, "pid", nil, &next))
	require.NotEqual(t, first, next)
	require.ErrorContains(t, s.Change(ctx, generation, sandbox.Policy{}, idle), "review")
	_, err = s.callback(generation)(ctx, "answer", nil)
	require.ErrorIs(t, err, ErrUnavailable)
	require.NoError(t, s.Close())
	require.ErrorIs(t, s.Request(ctx, "pid", nil, &next), ErrUnavailable)
}

func TestSupervisorPinsInitialProtectedFiles(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	path := filepath.Join(cwd, "angela.json")
	policy := sandbox.Policy{Config: sandbox.Config{ProtectedFiles: []string{path}}}
	s, err := Start(t.Context(), Options{Directory: cwd, Switchable: true}, policy)
	require.NoError(t, err)
	defer s.Close()
	policy.Config.ProtectedFiles[0] = ""
	before := s.State()
	proposed := sandbox.Policy{Enabled: true, Config: sandbox.Config{ReadWrite: []string{cwd}}}
	err = s.Change(t.Context(), before.Generation, proposed, func() error { return nil })
	require.ErrorContains(t, err, "trusted configuration")
	require.Equal(t, before, s.State())
}

func TestSupervisorRejectsReplacedImage(t *testing.T) {
	s := newSupervisor(t)
	before := s.State()
	s.image = filepath.Join(t.TempDir(), "replacement")
	require.NoError(t, os.WriteFile(s.image, nil, 0o600))
	err := s.Change(t.Context(), before.Generation, sandbox.Policy{}, func() error { return nil })
	require.ErrorContains(t, err, "executable changed")
	require.Equal(t, before, s.State())
	require.NoError(t, s.Request(t.Context(), "pid", nil, nil))
}

func TestSupervisorClosesAdmissionBeforeIdleCheck(t *testing.T) {
	s := newSupervisor(t)
	ctx := t.Context()
	before := s.State()
	busy := errors.New("queued turn")
	err := s.Change(ctx, before.Generation, sandbox.Policy{}, func() error {
		require.Equal(t, Switching, s.State().Phase)
		_, err := s.Admit()
		require.ErrorIs(t, err, ErrUnavailable)
		require.ErrorIs(t, s.Request(ctx, "pid", nil, nil), ErrUnavailable)
		require.ErrorContains(t, s.Change(ctx, before.Generation, sandbox.Policy{}, nil), "in progress")
		return busy
	})
	require.ErrorIs(t, err, busy)
	require.Equal(t, before, s.State())
	require.NoError(t, s.Request(ctx, "pid", nil, nil))
}

func TestSupervisorAdmitsPendingWorkAfterChange(t *testing.T) {
	s := newSupervisor(t)
	for _, refuse := range []bool{true, false} {
		generation := s.Generation()
		started := make(chan struct{})
		admitted := make(chan func(), 1)
		busy := errors.New("not idle")
		err := s.Change(t.Context(), generation, sandbox.Policy{}, func() error {
			go func() {
				close(started)
				release, _ := s.AdmitAfterChange()
				admitted <- release
			}()
			<-started
			if refuse {
				return busy
			}
			return nil
		})
		if refuse {
			require.ErrorIs(t, err, busy)
		} else {
			require.NoError(t, err)
			generation++
		}
		release := <-admitted
		require.NotNil(t, release)
		require.Equal(t, generation, s.Generation())
		require.ErrorContains(t, s.Change(t.Context(), generation, sandbox.Policy{}, nil), "active")
		release()
	}
}

func TestSupervisorCanceledIdleRetainsWorker(t *testing.T) {
	t.Parallel()
	image, err := os.Executable()
	require.NoError(t, err)
	identity, err := os.Stat(image)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	parent, _ := peerPair(t, nil, func(ctx context.Context, method string, _ []byte) ([]byte, error) {
		if method == "worker.idle" {
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, nil
	})
	s := Supervisor{image: image, identity: identity, current: &process{peer: parent}, state: State{Generation: 1, Phase: Ready, Switchable: true}}
	before := s.State()
	err = s.Change(ctx, 1, sandbox.Policy{}, func() error { return nil })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, before, s.State())
	require.NoError(t, s.Request(t.Context(), "ping", nil, nil))
}

func TestSupervisorLiveControlTimeout(t *testing.T) {
	t.Parallel()
	image, err := os.Executable()
	require.NoError(t, err)
	identity, err := os.Stat(image)
	require.NoError(t, err)
	for _, method := range []string{"worker.idle", "app.env"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r1, w1 := io.Pipe()
				r2, w2 := io.Pipe()
				hold := make(chan struct{})
				defer close(hold)
				child := NewPeer(r1, w2, func(_ context.Context, name string, _ []byte) ([]byte, error) {
					if name != method {
						return nil, errors.New("unexpected method")
					}
					<-hold
					return nil, nil
				})
				defer child.Close()
				parent := NewPeer(r2, w1, nil)
				defer parent.Close()
				s := Supervisor{image: image, identity: identity, current: &process{peer: parent}, state: State{Generation: 1, Phase: Ready, Switchable: true}}
				var err error
				if method == "worker.idle" {
					err = s.Change(t.Context(), 1, sandbox.Policy{}, func() error { return nil })
				} else {
					err = s.Control(t.Context(), method, nil)
				}
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, Unavailable, s.State().Phase)
				require.ErrorIs(t, s.Request(t.Context(), "pid", nil, nil), ErrUnavailable)
			})
		})
	}
}

// NOTE: In-memory pipes let synctest control both the RPC and the reap.
func activationProcess(t *testing.T, handle Handler) *process {
	t.Helper()
	r1, w1 := io.Pipe()
	r2, w2 := io.Pipe()
	child := NewPeer(r1, w2, handle)
	parent := NewPeer(r2, w1, nil)
	t.Cleanup(func() {
		_ = parent.Close()
		_ = child.Close()
	})
	p := newProcess(func() error {
		<-child.Done()
		// NOTE: A disconnect alone must not count as reaping the worker.
		time.Sleep(time.Second)
		return nil
	}, func() error { return errors.New("unexpected forced termination") })
	p.peer = parent
	return p
}

func TestSupervisorActivationDeadline(t *testing.T) {
	t.Parallel()
	for _, stalled := range []string{"app.install", "skills.discover"} {
		t.Run(stalled, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				p := activationProcess(t, func(_ context.Context, method string, _ []byte) ([]byte, error) {
					switch method {
					case stalled:
						<-release
					case "app.install":
						time.Sleep(time.Second)
					default:
						return nil, fmt.Errorf("unexpected request: %s", method)
					}
					return nil, nil
				})
				s := &Supervisor{state: State{Phase: Switching, Generation: 2}}
				s.configure = func(ctx context.Context, client Client) error {
					require.Equal(t, uint64(2), Generation(client))
					if err := client.Request(ctx, "app.install", nil, nil); err != nil {
						return err
					}
					return client.Request(ctx, "skills.discover", nil, nil)
				}
				start := time.Now()
				err := s.activate(t.Context(), p, 2, sandbox.Policy{}, sandbox.Status{})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorIs(t, p.peer.Err(), context.DeadlineExceeded)
				require.Equal(t, controlTimeout+time.Second, time.Since(start))
				require.NoError(t, s.cleanupErr)
				require.Nil(t, s.current)
				require.Equal(t, Unavailable, s.State().Phase)
				require.ErrorIs(t, s.Request(t.Context(), "pid", nil, nil), ErrUnavailable)
				require.NoError(t, s.Close())
			})
		})
	}
}

func TestSupervisorCloseDuringActivation(t *testing.T) {
	s := newSupervisor(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	closed := make(chan error, 1)
	err := s.Bind(ctx, nil, func(ctx context.Context, client Client) error {
		if client == s {
			return nil
		}
		if err := client.Request(ctx, "pid", nil, nil); err != nil {
			return err
		}
		// NOTE: Shutdown can race the last successful reply.
		go func() { closed <- s.Close() }()
		cancel()
		return nil
	})
	require.NoError(t, err)
	err = s.Change(ctx, s.Generation(), sandbox.Policy{}, func() error { return nil })
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, awaitPeer(t, closed))
	require.Equal(t, Unavailable, s.State().Phase)
	require.NoError(t, s.cleanupErr)
}

func TestSupervisorActivationDisarmsDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := activationProcess(t, func(context.Context, string, []byte) ([]byte, error) { return nil, nil })
		s := &Supervisor{state: State{Phase: Switching, Generation: 2}}
		s.configure = func(ctx context.Context, client Client) error {
			return client.Request(ctx, "app.install", nil, nil)
		}
		require.NoError(t, s.activate(ctx, p, 2, sandbox.Policy{}, sandbox.Status{}))
		cancel()
		time.Sleep(2 * controlTimeout)
		require.NoError(t, s.Request(t.Context(), "ping", nil, nil))
		require.NoError(t, s.Close())
	})
}

func TestSupervisorRetainsEventsOnRefusedChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := &Supervisor{state: State{Generation: 1, Phase: Ready, Switchable: true}}
		s.handler = func(_ context.Context, method string, data []byte) ([]byte, error) {
			return []byte(s.State().Phase + ":" + method), nil
		}
		refused := errors.New("not idle")
		reply := make(chan result, 1)
		err := s.Change(t.Context(), 1, sandbox.Policy{}, func() error {
			go func() {
				body, err := s.callback(1)(t.Context(), "mcp.event", nil)
				reply <- result{body: body, err: err}
			}()
			synctest.Wait()
			require.Empty(t, reply)
			return refused
		})
		require.ErrorIs(t, err, refused)
		got := <-reply
		require.NoError(t, got.err)
		require.Equal(t, "ready:mcp.event", string(got.body))
	})
}

func TestSupervisorLaunchFailureAndRecovery(t *testing.T) {
	s := newSupervisor(t)
	ctx := t.Context()
	idle := func() error { return nil }
	err := s.Bind(ctx, nil, func(_ context.Context, client Client) error {
		if Generation(client) == 2 {
			return errors.New("configuration refused")
		}
		return nil
	})
	require.NoError(t, err)
	require.ErrorContains(t, s.Change(ctx, 1, sandbox.Policy{}, idle), "configuration refused")
	require.Equal(t, Unavailable, s.State().Phase)
	require.ErrorIs(t, s.Request(ctx, "pid", nil, nil), ErrUnavailable)
	require.NoError(t, s.Change(ctx, 2, sandbox.Policy{}, idle))
	require.Equal(t, Ready, s.State().Phase)
	reviewed := s.Generation()
	require.Error(t, s.Request(ctx, "crash", nil, nil))
	require.Eventually(t, func() bool { return s.State().Phase == Unavailable }, 3*time.Second, time.Millisecond)
	require.Contains(t, s.State().Failure, "uncertain")
	require.ErrorContains(t, s.Change(ctx, reviewed, sandbox.Policy{}, idle), "review")
	require.ErrorIs(t, s.Request(ctx, "pid", nil, nil), ErrUnavailable)
	generation := s.Generation()
	require.NoError(t, s.Change(ctx, generation, sandbox.Policy{}, idle))
	require.Equal(t, generation+1, s.Generation())
	require.NoError(t, s.Request(ctx, "pid", nil, nil))
}

func TestSupervisorRejectedSettingsBlockExecution(t *testing.T) {
	s := newSupervisor(t)
	ctx := t.Context()
	generation := s.Generation()
	notified := make(chan State, 1)
	s.OnLoss(func(st State) { notified <- st })
	s.RejectSettings(errors.New("invalid hook"))
	require.Equal(t, Unavailable, s.State().Phase)
	require.Contains(t, (<-notified).Failure, "invalid hook")
	s.callbacks.Wait()
	require.ErrorIs(t, s.Request(ctx, "pid", nil, nil), ErrUnavailable)
	require.ErrorContains(t, s.Change(ctx, generation, sandbox.Policy{}, func() error { return nil }), "review")
	require.NoError(t, s.Change(ctx, s.Generation(), sandbox.Policy{}, func() error { return nil }))
	require.NoError(t, s.Request(ctx, "pid", nil, nil))
}

func TestSupervisorNativeLandlock(t *testing.T) {
	if runtime.GOOS != "linux" || sandbox.CurrentStatus(true).LandlockABI == 0 {
		t.Skip("requires Landlock")
	}
	s := newSupervisor(t)
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "fixture")
	require.NoError(t, os.WriteFile(path, []byte("fixture"), 0o600))
	idle := func() error { return nil }
	policy := sandbox.Policy{Enabled: true, Config: sandbox.Config{ReadWrite: []string{s.options.Directory}, AllowNetwork: true}}
	require.NoError(t, s.Change(ctx, s.Generation(), policy, idle))
	require.True(t, s.State().Status.Active)
	_, err := s.Call(ctx, "read", []byte(path))
	require.Error(t, err)
	require.NoError(t, s.Change(ctx, s.Generation(), sandbox.Policy{}, idle))
	out, err := s.Call(ctx, "read", []byte(path))
	require.NoError(t, err)
	require.Equal(t, "fixture", string(out))
}
