package mcp

import (
	"context"
	"log/slog"
	"slices"

	"github.com/NaturalSelect/angela/internal/config"
)

// NOTE: Stops each container server for which reason returns an error and leaves it in StateError with that error, which is the one a restart would meet. It does not wait for the containers to go; containermcp.WaitIdle does.
func (clients *ClientSet) StopContainerServers(cfg *config.ConfigStore, reason func(name string) error) []string {
	if reason == nil {
		return nil
	}
	current := cfg.Config().MCP
	var stopped []string
	for name, info := range clients.states.Copy() {
		var m config.MCPConfig
		switch info.State {
		case StateStarting:
			if info.PendingConfig != nil {
				m = *info.PendingConfig
			} else {
				m = current[name]
			}
		case StateConnected:
			m = info.Config
		default:
			continue
		}
		if m.Type != config.MCPContainer {
			continue
		}
		err := reason(name)
		if err == nil {
			continue
		}
		if clients.proxy != nil {
			stopped = append(stopped, name)
			continue
		}
		slog.Info("Stopping container MCP server before the sandbox is entered", "name", name)
		gen := clients.teardown(name)
		clients.failIfCurrent(name, gen, err)
		stopped = append(stopped, name)
	}
	if clients.proxy != nil && len(stopped) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), workerControlTimeout)
		defer cancel()
		reply, err := clients.requestWorker(ctx, "mcp.stopContainers", workerRequest{Names: stopped})
		if err != nil {
			slog.Error("Failed to stop container MCP servers in sandbox worker")
			return nil
		}
		return reply.Stopped
	}
	slices.Sort(stopped)
	return stopped
}
