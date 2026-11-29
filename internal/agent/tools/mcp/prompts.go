package mcp

import (
	"context"
	"iter"
	"log/slog"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Prompt = mcp.Prompt

// Prompts returns all available MCP prompts.
func (clients *ClientSet) Prompts() iter.Seq2[string, []*Prompt] {
	return clients.allPrompts.Seq2()
}

// GetPromptMessages retrieves the content of an MCP prompt with the given arguments.
func (clients *ClientSet) GetPromptMessages(ctx context.Context, cfg *config.ConfigStore, clientName, promptName string, args map[string]string) ([]string, error) {
	c, err := clients.getOrRenewClient(ctx, cfg, clientName)
	if err != nil {
		return nil, err
	}
	result, err := c.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      promptName,
		Arguments: args,
	})
	if err != nil {
		return nil, err
	}

	var messages []string
	for _, msg := range result.Messages {
		if msg.Role != "user" {
			continue
		}
		if textContent, ok := msg.Content.(*mcp.TextContent); ok {
			messages = append(messages, textContent.Text)
		}
	}
	return messages, nil
}

// RefreshPrompts updates the prompts advertised by a server.
func (clients *ClientSet) RefreshPrompts(ctx context.Context, name string) {
	// NOTE: Read before the session; see RefreshTools.
	gen := clients.currentGen(name)
	session, ok := clients.sessions.Get(name)
	if !ok {
		slog.Warn("Refresh prompts: no session", "name", name)
		return
	}

	prompts, err := getPrompts(ctx, session)
	if err != nil {
		clients.failIfCurrent(name, gen, err)
		return
	}

	clients.commitIfCurrent(name, gen, func() {
		clients.updatePrompts(name, prompts)

		prev, _ := clients.states.Get(name)
		prev.Counts.Prompts = len(prompts)
		clients.updateState(name, StateConnected, nil, session, prev.Counts)
	})
}

func getPrompts(ctx context.Context, c *ClientSession) ([]*Prompt, error) {
	if c.InitializeResult().Capabilities.Prompts == nil {
		return nil, nil
	}
	result, err := c.ListPrompts(ctx, &mcp.ListPromptsParams{})
	if err != nil {
		return nil, err
	}
	return result.Prompts, nil
}

func (clients *ClientSet) updatePrompts(mcpName string, prompts []*Prompt) {
	if len(prompts) == 0 {
		clients.allPrompts.Del(mcpName)
		return
	}
	clients.allPrompts.Set(mcpName, prompts)
}

func Prompts() iter.Seq2[string, []*Prompt] {
	return defaultClients.Prompts()
}

func GetPromptMessages(ctx context.Context, cfg *config.ConfigStore, clientName, promptName string, args map[string]string) ([]string, error) {
	return defaultClients.GetPromptMessages(ctx, cfg, clientName, promptName, args)
}

func RefreshPrompts(ctx context.Context, name string) {
	defaultClients.RefreshPrompts(ctx, name)
}
