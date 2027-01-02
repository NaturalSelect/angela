package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NaturalSelect/angela/internal/config"
)

type Tool = mcp.Tool

var errToolDisabled = errors.New("MCP tool is disabled by configuration")

// ToolResult represents the result of running an MCP tool.
type ToolResult struct {
	Type      string
	Content   string
	Data      []byte
	MediaType string
	IsError   bool
}

// NOTE: A renewal can change the session without changing its identity.
type ToolSource struct {
	Name     string
	config   *config.MCPConfig
	inputs   *connectionInputs
	workerID string
}

// WorkerID identifies the advertised source across the shim. It survives a
// same-input renewal, but never a change of worker or connection inputs.
func (s ToolSource) WorkerID() string { return s.workerID }

func (s ToolSource) current(cfg *config.ConfigStore) bool {
	return s.config != nil && s.inputs != nil && s.inputs.current(cfg, s.Name, *s.config)
}

func (s ToolSource) matches(info ClientInfo) bool {
	return s.workerID == info.sourceID && info.inputs != nil && ConfigEqual(*s.config, info.Config) && s.inputs.same(info.inputs)
}

// NOTE: Snapshot each list and its source in the same publication window.
func (clients *ClientSet) Tools() iter.Seq2[ToolSource, []*Tool] {
	return func(yield func(ToolSource, []*Tool) bool) {
		for name := range clients.allTools.Seq2() {
			mu := clients.commitLock(name)
			mu.Lock()
			tools, ok := clients.allTools.Get(name)
			info, _ := clients.states.Get(name)
			mu.Unlock()
			m := info.Config
			if ok && !yield(ToolSource{Name: name, config: &m, inputs: info.inputs, workerID: info.sourceID}, tools) {
				return
			}
		}
	}
}

// RunTool runs an MCP tool with the given input parameters.
func (clients *ClientSet) RunTool(ctx context.Context, cfg *config.ConfigStore, name, toolName string, input string) (ToolResult, error) {
	return clients.runTool(ctx, cfg, name, toolName, input, nil)
}

func (clients *ClientSet) RunAdvertisedTool(ctx context.Context, cfg *config.ConfigStore, source ToolSource, toolName, input string) (ToolResult, error) {
	return clients.runTool(ctx, cfg, source.Name, toolName, input, &source)
}

func (clients *ClientSet) runTool(ctx context.Context, cfg *config.ConfigStore, name, toolName, input string, source *ToolSource) (ToolResult, error) {
	if clients.proxy != nil {
		return ToolResult{}, errors.New("MCP tools must be executed by the sandbox worker")
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return ToolResult{}, fmt.Errorf("error parsing parameters: %s", err)
	}

	// NOTE: Reject known changes before pinging. Recheck after renewal.
	if source != nil && !source.current(cfg) {
		return ToolResult{}, fmt.Errorf("mcp '%s' not available with the advertised configuration", name)
	}
	if !toolAllowed(cfg.Config().MCP[name], toolName) {
		return ToolResult{}, errToolDisabled
	}
	c, err := clients.getOrRenewClient(ctx, cfg, name)
	if err != nil {
		return ToolResult{}, err
	}
	mu := clients.commitLock(name)
	mu.Lock()
	current, _ := clients.sessions.Get(name)
	info, _ := clients.states.Get(name)
	mu.Unlock()
	if c != current || source != nil && !source.matches(info) {
		return ToolResult{}, context.Canceled
	}
	if !toolAllowed(info.Config, toolName) {
		return ToolResult{}, errToolDisabled
	}
	result, err := c.CallTool(ctx, &mcp.CallToolParams{
		Name:      toolName,
		Arguments: args,
	})
	if err != nil {
		return ToolResult{}, clients.operationError(ctx, name, c, c.safeError("tools/call", err))
	}

	var textParts []string
	var imageData []byte
	var imageMimeType string
	var audioData []byte
	var audioMimeType string

	for _, v := range result.Content {
		switch content := v.(type) {
		case *mcp.TextContent:
			textParts = append(textParts, content.Text)
		case *mcp.ImageContent:
			if imageData == nil {
				imageData = content.Data
				imageMimeType = content.MIMEType
			}
		case *mcp.AudioContent:
			if audioData == nil {
				audioData = content.Data
				audioMimeType = content.MIMEType
			}
		default:
			textParts = append(textParts, fmt.Sprintf("%v", v))
		}
	}

	out := ToolResult{Type: "text", Content: strings.Join(textParts, "\n"), IsError: result.IsError}

	// We need to make sure the data is base64
	// when using something like docker + playwright the data was not returned correctly.
	if imageData != nil {
		out.Type = "image"
		out.Data = ensureRawBytes(imageData)
		out.MediaType = imageMimeType
	} else if audioData != nil {
		out.Type = "media"
		out.Data = ensureRawBytes(audioData)
		out.MediaType = audioMimeType
	}
	return out, nil
}

// RefreshTools updates the tools advertised by a server.
func (clients *ClientSet) RefreshTools(ctx context.Context, cfg *config.ConfigStore, name string) {
	if clients.proxy != nil {
		clients.updateWorker(ctx, "mcp.refreshTools", workerRequest{Name: name})
		return
	}
	session, ok := clients.sessions.Get(name)
	if !ok {
		slog.Warn("Refresh tools: no session", "name", name)
		return
	}

	if !clients.currentSession(cfg, name, cfg.Config().MCP[name], session) {
		return
	}
	tools, err := getTools(ctx, session)
	if err != nil {
		clients.sessionFailed(ctx, name, session, err)
		return
	}

	clients.commitSession(name, session, func() {
		prev, _ := clients.states.Get(name)
		prev.Counts.Tools = clients.updateTools(prev.Config, name, tools)
		clients.updateState(name, StateConnected, nil, session, prev.Counts)
	})
}

func getTools(ctx context.Context, session *ClientSession) ([]*Tool, error) {
	// Always call ListTools to get the actual available tools.
	// The InitializeResult Capabilities.Tools field may be an empty object {},
	// which is valid per MCP spec, but we still need to call ListTools to discover tools.
	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		return nil, session.safeError("tools/list", err)
	}
	return result.Tools, nil
}

func (clients *ClientSet) updateTools(mcpCfg config.MCPConfig, name string, tools []*Tool) int {
	tools = filterTools(mcpCfg, tools)
	if len(tools) == 0 {
		clients.allTools.Del(name)
		return 0
	}
	clients.allTools.Set(name, tools)
	return len(tools)
}

// filterTools filters tools based on enabled_tools (allow list) and
// disabled_tools (deny list) from the MCP config.
func filterTools(mcpCfg config.MCPConfig, tools []*Tool) []*Tool {
	if len(mcpCfg.EnabledTools) == 0 && len(mcpCfg.DisabledTools) == 0 {
		return tools
	}
	filtered := make([]*Tool, 0, len(tools))
	for _, tool := range tools {
		if toolAllowed(mcpCfg, tool.Name) {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func toolAllowed(m config.MCPConfig, name string) bool {
	return (len(m.EnabledTools) == 0 || slices.Contains(m.EnabledTools, name)) && !slices.Contains(m.DisabledTools, name)
}

// ensureRawBytes normalizes MCP media data into raw binary bytes.
//
// The MCP Go SDK's json.Unmarshal normally base64-decodes
// ImageContent.Data into raw bytes automatically. However, some MCP
// transports (notably Docker over stdio) can deliver data in
// unexpected formats. This function handles both cases:
//
//   - If data looks like a valid base64 string (ASCII-only, decodable)
//     it is decoded and the raw bytes are returned.
//   - If data is already raw binary (contains bytes > 127) it is
//     returned as-is.
func ensureRawBytes(data []byte) []byte {
	if len(data) == 0 {
		return data
	}

	normalized := normalizeBase64Input(data)
	if decoded, ok := decodeBase64(normalized); ok {
		return decoded
	}

	// Already raw binary — return unchanged.
	return data
}

func normalizeBase64Input(data []byte) []byte {
	normalized := strings.Join(strings.Fields(string(data)), "")
	return []byte(normalized)
}

func decodeBase64(data []byte) ([]byte, bool) {
	if len(data) == 0 {
		return data, true
	}

	for _, b := range data {
		if b > 127 {
			return nil, false
		}
	}

	s := string(data)
	decoded, err := base64.StdEncoding.DecodeString(s)
	if err == nil {
		return decoded, true
	}
	decoded, err = base64.RawStdEncoding.DecodeString(s)
	if err == nil {
		return decoded, true
	}
	return nil, false
}
