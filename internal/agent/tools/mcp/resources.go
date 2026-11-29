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
	// NOTE: Read before the session; see RefreshTools.
	gen := clients.currentGen(name)
	session, err := clients.getOrRenewClient(ctx, cfg, name)
	if err != nil {
		return nil, err
	}

	resources, err := getResources(ctx, session)
	if err != nil {
		return nil, err
	}

	clients.commitIfCurrent(name, gen, func() {
		resourceCount := clients.updateResources(name, resources)
		prev, _ := clients.states.Get(name)
		prev.Counts.Resources = resourceCount
		clients.updateState(name, StateConnected, nil, session, prev.Counts)
	})
	return resources, nil
}

// ReadResource reads the contents of a resource from an MCP server.
func (clients *ClientSet) ReadResource(ctx context.Context, cfg *config.ConfigStore, name, uri string) ([]*ResourceContents, error) {
	session, err := clients.getOrRenewClient(ctx, cfg, name)
	if err != nil {
		return nil, err
	}
	result, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	return result.Contents, nil
}

// RefreshResources updates the resources advertised by a server.
func (clients *ClientSet) RefreshResources(ctx context.Context, name string) {
	// NOTE: Read before the session; see RefreshTools.
	gen := clients.currentGen(name)
	session, ok := clients.sessions.Get(name)
	if !ok {
		slog.Warn("Refresh resources: no session", "name", name)
		return
	}

	resources, err := getResources(ctx, session)
	if err != nil {
		clients.failIfCurrent(name, gen, err)
		return
	}

	clients.commitIfCurrent(name, gen, func() {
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
			slog.Warn("MCP server does not support resources/list", "error", err)
			return nil, nil
		}
		return nil, err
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

func Resources() iter.Seq2[string, []*Resource] {
	return defaultClients.Resources()
}

func ListResources(ctx context.Context, cfg *config.ConfigStore, name string) ([]*Resource, error) {
	return defaultClients.ListResources(ctx, cfg, name)
}

func ReadResource(ctx context.Context, cfg *config.ConfigStore, name, uri string) ([]*ResourceContents, error) {
	return defaultClients.ReadResource(ctx, cfg, name, uri)
}

func RefreshResources(ctx context.Context, name string) {
	defaultClients.RefreshResources(ctx, name)
}
