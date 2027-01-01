package mcp

import (
	"context"
	"errors"
	"iter"
	"log/slog"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Resource = mcp.Resource

type ResourceContents = mcp.ResourceContents

// Resources returns all available MCP resources.
func (clients *ClientSet) Resources() iter.Seq2[string, []*Resource] {
	return clients.allResources.Seq2()
}

// ListResources returns the current resources for an MCP server.
func (clients *ClientSet) ListResources(ctx context.Context, cfg *config.ConfigStore, name string) ([]*Resource, error) {
	if clients.proxy != nil {
		reply, err := clients.requestWorker(ctx, "mcp.listResources", workerRequest{Name: name, ConfigID: configID(cfg.Config().MCP[name])})
		return reply.Resources, err
	}
	session, err := clients.getOrRenewClient(ctx, cfg, name)
	if err != nil {
		return nil, err
	}

	resources, err := getResources(ctx, session)
	if err != nil {
		return nil, clients.operationError(ctx, name, session, err)
	}

	clients.commitSession(name, session, func() {
		resourceCount := clients.updateResources(name, resources)
		prev, _ := clients.states.Get(name)
		prev.Counts.Resources = resourceCount
		clients.updateState(name, StateConnected, nil, session, prev.Counts)
	})
	return resources, nil
}

// ReadResource reads the contents of a resource from an MCP server.
func (clients *ClientSet) ReadResource(ctx context.Context, cfg *config.ConfigStore, name, uri string) ([]*ResourceContents, error) {
	if clients.proxy != nil {
		reply, err := clients.requestWorker(ctx, "mcp.readResource", workerRequest{Name: name, ConfigID: configID(cfg.Config().MCP[name]), URI: uri})
		return reply.Contents, err
	}
	session, err := clients.getOrRenewClient(ctx, cfg, name)
	if err != nil {
		return nil, err
	}
	result, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, clients.operationError(ctx, name, session, session.safeError("resources/read", err))
	}
	return result.Contents, nil
}

// RefreshResources updates the resources advertised by a server.
func (clients *ClientSet) RefreshResources(ctx context.Context, name string) {
	if clients.proxy != nil {
		clients.updateWorker(ctx, "mcp.refreshResources", workerRequest{Name: name})
		return
	}
	session, ok := clients.sessions.Get(name)
	if !ok {
		slog.Warn("Refresh resources: no session", "name", name)
		return
	}

	resources, err := getResources(ctx, session)
	if err != nil {
		clients.sessionFailed(ctx, name, session, err)
		return
	}

	clients.commitSession(name, session, func() {
		resourceCount := clients.updateResources(name, resources)

		prev, _ := clients.states.Get(name)
		prev.Counts.Resources = resourceCount
		clients.updateState(name, StateConnected, nil, session, prev.Counts)
	})
}

func getResources(ctx context.Context, c *ClientSession) ([]*Resource, error) {
	if c.InitializeResult().Capabilities.Resources == nil {
		return nil, nil
	}
	result, err := c.ListResources(ctx, &mcp.ListResourcesParams{})
	if err != nil {
		// Handle "Method not found" errors from MCP servers that don't support resources/list.
		if isMethodNotFoundError(err) {
			slog.Warn("MCP server does not support resources/list", "error", c.safeError("resources/list", err))
			return nil, nil
		}
		return nil, c.safeError("resources/list", err)
	}
	return result.Resources, nil
}

// isMethodNotFoundError checks if the error is a JSON-RPC "Method not found" error.
func isMethodNotFoundError(err error) bool {
	var rpcErr *jsonrpc.Error
	return errors.As(err, &rpcErr) && rpcErr != nil && rpcErr.Code == jsonrpc.CodeMethodNotFound
}

func (clients *ClientSet) updateResources(name string, resources []*Resource) int {
	if len(resources) == 0 {
		clients.allResources.Del(name)
		return 0
	}
	clients.allResources.Set(name, resources)
	return len(resources)
}
