package shim

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

type process struct {
	peer    *Peer
	kill    func() error
	done    <-chan struct{}
	waitErr error
}

func newProcess(wait func() error, kill func() error) *process {
	done := make(chan struct{})
	p := &process{kill: kill, done: done}
	go func() {
		p.waitErr = wait()
		close(done)
	}()
	return p
}

func bootstrapEnv() []string {
	var env []string
	for _, key := range []string{"HOME", "USER", "TMPDIR", "TEMP", "TMP", "SYSTEMROOT", "WINDIR", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func (s *Supervisor) launch(ctx context.Context, generation uint64, policy sandbox.Policy) (*process, sandbox.Status, error) {
	var empty sandbox.Status
	var child, parent [3]*os.File
	owned := true
	defer func() {
		if owned {
			for _, file := range append(child[:], parent[:]...) {
				if file != nil {
					_ = file.Close()
				}
			}
		}
	}()
	for i := range child {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, empty, err
		}
		if i == 0 {
			child[i], parent[i] = r, w
		} else {
			child[i], parent[i] = w, r
		}
	}
	h := hello{protocolVersion, generation, rand.Text(), policy, s.options.NoDockerSandbox}
	// NOTE: Draining the previous worker may take seconds after preflight.
	if err := s.checkImage(); err != nil {
		return nil, empty, err
	}
	p, err := s.spawn([]string{workerArg, h.Nonce}, child, policy)
	if err != nil {
		return nil, empty, fmt.Errorf("launch execution worker: %w", err)
	}
	owned = false
	for _, file := range child {
		_ = file.Close()
	}
	var stderr bytes.Buffer
	drained := make(chan struct{})
	go func() {
		defer parent[2].Close()
		_, _ = io.Copy(&stderr, io.LimitReader(parent[2], 4096))
		close(drained)
		_, _ = io.Copy(io.Discard, parent[2])
	}()
	p.peer = NewPeer(parent[1], parent[0], s.callback(generation))
	go func() { <-p.done; _ = p.peer.Close(); _ = parent[2].Close() }()
	status, err := p.handshake(ctx, h)
	if err != nil {
		_ = p.peer.Close()
		err = errors.Join(err, s.checkCleanup(p.reap()))
		_ = parent[2].Close()
		<-drained
		if message := strings.TrimSpace(stderr.String()); message != "" {
			err = fmt.Errorf("%w: %q", err, message)
		}
		return nil, empty, fmt.Errorf("verify execution worker: %w", err)
	}
	return p, status, nil
}

func (p *process) handshake(ctx context.Context, h hello) (sandbox.Status, error) {
	var ack verified
	if err := p.control(ctx, "worker.hello", h, &ack); err != nil {
		return sandbox.Status{}, err
	}
	if ack.Version != h.Version || ack.Generation != h.Generation || ack.Nonce != h.Nonce {
		return sandbox.Status{}, errors.New("execution worker handshake mismatch")
	}
	if err := sandbox.VerifyWorkerStatus(h.Policy, ack.Status, h.NoDockerSandbox); err != nil {
		return sandbox.Status{}, err
	}
	var ready uint64
	if err := p.control(ctx, "worker.configure", os.Environ(), &ready); err != nil {
		return sandbox.Status{}, err
	}
	if ready != h.Generation {
		return sandbox.Status{}, errors.New("execution worker readiness mismatch")
	}
	return ack.Status, nil
}

func (p *process) stop() error {
	var err error
	select {
	case <-p.peer.Done():
	default:
		err = p.control(context.Background(), "worker.shutdown", nil, nil)
	}
	_ = p.peer.Close()
	return errors.Join(err, p.reap())
}

func (p *process) reap() error {
	select {
	case <-p.done:
		return p.waitErr
	case <-time.After(5 * time.Second):
	}
	if err := p.kill(); err != nil {
		return err
	}
	select {
	case <-p.done:
		return errors.Join(errors.New("worker required forced termination"), p.waitErr)
	case <-time.After(5 * time.Second):
		return errors.New("timed out reaping execution worker")
	}
}
