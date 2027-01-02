package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/shim"
)

type (
	authRequest struct{ ID, Command string }
	authURL     struct{ ID, URL string }
)

func (c *coordinator) removeScratch(id string) {
	if worker := c.cfg.Execution(); worker != nil {
		_ = worker.Request(context.Background(), "agent.cleanup", id, nil)
		return
	}
	removeWebFetchScratch(c.cfg.Config().Options.DataDirectory, id)
}

type authCallback struct {
	worker     *shim.Supervisor
	generation uint64
	id         string
}

var pendingURLs sync.Map

func runWorkerAuth(ctx context.Context, worker *shim.Supervisor, command string, publish func(string)) error {
	id := rand.Text()
	key := authCallback{worker, worker.Generation(), id}
	pendingURLs.Store(key, publish)
	defer pendingURLs.Delete(key)
	return worker.Request(ctx, "agent.auth", authRequest{id, command}, nil)
}

func WorkerAuthURL(worker *shim.Supervisor, data []byte) error {
	var msg authURL
	if err := json.Unmarshal(data, &msg); err != nil {
		return err
	}
	fn, ok := pendingURLs.LoadAndDelete(authCallback{worker, worker.Generation(), msg.ID})
	if !ok || msg.URL == "" || extractAWSSSOURL(msg.URL) != msg.URL {
		return errors.New("invalid auth callback")
	}
	fn.(func(string))(msg.URL)
	return nil
}

func WorkerRequest(ctx context.Context, peer shim.Client, store *config.ConfigStore, method string, data []byte) ([]byte, error) {
	switch method {
	case "agent.cleanup":
		var id string
		if err := json.Unmarshal(data, &id); err != nil {
			return nil, err
		}
		removeWebFetchScratch(store.Config().Options.DataDirectory, id)
		return nil, nil
	case "agent.environment":
		return json.Marshal(readTurnEnvironment(ctx, store.WorkingDir()))
	case "agent.generate":
		return shim.Handle(func(_ context.Context, in GeneratedAgent) (generatedResult, error) {
			a, path, err := saveGeneratedAgent(store.WorkingDir(), in)
			return generatedResult{a, path}, err
		})(ctx, data)
	case "agent.auth":
		var in authRequest
		if err := json.Unmarshal(data, &in); err != nil {
			return nil, err
		}
		return nil, runAuthCommand(ctx, store.WorkingDir(), in.Command, func(url string) { _ = peer.Request(ctx, "agent.authURL", authURL{in.ID, url}, nil) })
	}
	return nil, errors.New("unknown agent worker request")
}
