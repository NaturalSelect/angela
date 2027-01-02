package shim

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

const (
	workerArg       = "--angela-execution-worker"
	protocolVersion = 1
)

type hello struct {
	Version         int
	Generation      uint64
	Nonce           string
	Policy          sandbox.Policy
	NoDockerSandbox bool
}

type verified struct {
	Version    int
	Generation uint64
	Nonce      string
	Status     sandbox.Status
}

type scopedClient struct {
	*Peer
	generation uint64
}

func (c scopedClient) Generation() uint64 { return c.generation }

type Runtime interface {
	Handle(context.Context, string, []byte) ([]byte, error)
	Idle() error
	Shutdown(context.Context) error
}

type Factory func(context.Context, Client) Runtime

func IsWorker(args []string) bool { return len(args) > 1 && args[1] == workerArg }

func CanSetEnv(name string) bool {
	if name == "" || strings.EqualFold(name, "ANGELA_PSEC_STARTUP") {
		return false
	}
	if runtime.GOOS == "windows" && sandbox.Enforced() && (strings.EqualFold(name, "TEMP") || strings.EqualFold(name, "TMP")) {
		return false
	}
	return true
}

func Serve(args []string, factory Factory) error {
	if !IsWorker(args) || len(args) != 3 || len(args[2]) != len(rand.Text()) {
		return errors.New("invalid worker handoff")
	}
	input, output, err := privateStreams()
	if err != nil {
		return err
	}
	for _, file := range []*os.File{input, output} {
		info, err := file.Stat()
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			return errors.New("worker requires private pipes")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var runtime Runtime
	var generation uint64
	var stopped bool
	var peer *Peer
	mu.Lock()
	peer = NewPeer(input, output, func(call context.Context, method string, data []byte) ([]byte, error) {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return nil, ErrUnavailable
		}
		if generation == 0 {
			defer mu.Unlock()
			var h hello
			if method != "worker.hello" || json.Unmarshal(data, &h) != nil || h.Version != protocolVersion || h.Nonce != args[2] || h.Generation == 0 {
				return nil, errors.New("invalid worker hello")
			}
			if h.Policy.Enabled {
				if err := sandbox.EnterWorker(h.Policy.Config); err != nil {
					return nil, err
				}
			}
			generation = h.Generation
			status := sandbox.CurrentStatus(h.Policy.Enabled || h.NoDockerSandbox)
			return json.Marshal(verified{protocolVersion, generation, h.Nonce, status})
		}
		if runtime == nil {
			defer mu.Unlock()
			var env []string
			if method != "worker.configure" || json.Unmarshal(data, &env) != nil {
				return nil, errors.New("worker not configured")
			}
			for _, entry := range env {
				name, value, ok := strings.Cut(entry, "=")
				if !ok || !CanSetEnv(name) {
					continue
				}
				if err := os.Setenv(name, value); err != nil {
					return nil, err
				}
			}
			runtime = factory(ctx, scopedClient{peer, generation})
			return json.Marshal(generation)
		}
		r := runtime
		if method == "worker.shutdown" {
			stopped = true
		}
		mu.Unlock()
		switch method {
		case "worker.idle":
			return nil, r.Idle()
		case "worker.shutdown":
			return nil, shutdown(r)
		default:
			return r.Handle(call, method, data)
		}
	})
	mu.Unlock()
	<-peer.Done()
	cancel()
	mu.Lock()
	defer mu.Unlock()
	if runtime != nil && !stopped {
		return shutdown(runtime)
	}
	return nil
}

func shutdown(r Runtime) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := r.Shutdown(ctx); err != nil {
		return fmt.Errorf("stopping worker services: %w", err)
	}
	return ctx.Err()
}
