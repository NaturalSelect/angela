package chat

import (
	"encoding/json"
	"testing"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

func TestChatMCPIdentity(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, data, want string }{
		{"server underscore", `{"name":"MCP_team_docs_search","mcp_server":"team_docs","mcp_tool":"search"}`, "team_docs " + styles.ArrowRightIcon + " search"},
		{"tool underscore", `{"name":"MCP_team_docs_search","mcp_server":"team","mcp_tool":"docs_search"}`, "team " + styles.ArrowRightIcon + " docs_search"},
		{"legacy", `{"name":"MCP_team_docs_search"}`, "MCP_team_docs_search"},
		{"not docker", `{"name":"MCP_docker_docs_search","mcp_server":"docker_docs","mcp_tool":"search"}`, "docker_docs " + styles.ArrowRightIcon + " search"},
		{"legacy docker prefix", `{"name":"MCP_docker_docs_search"}`, "MCP_docker_docs_search"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sty := styles.CharmtonePantera()
			var call message.ToolCall
			require.NoError(t, json.Unmarshal([]byte(tc.data), &call))
			call.Input, call.Finished = "{}", true
			item := NewToolMessageItem(&sty, "msg", call, nil, false, "")
			require.Contains(t, ansi.Strip(item.Render(100)), tc.want)
		})
	}
}

func TestMCPToolWithoutIdentityShowsRawName(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "onlyoneseg", Input: `{}`, Finished: true}
	item := NewMCPToolMessageItem(&sty, toolCall, nil, false)

	out := ansi.Strip(item.Render(100))
	require.Contains(t, out, toolCall.Name)
}

func TestMCPToolPending(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "github_search_issues", MCPServer: "github", MCPTool: "search_issues", Input: `{"query":"bug"}`}
	item := NewMCPToolMessageItem(&sty, toolCall, nil, false)

	out := ansi.Strip(item.Render(100))
	require.Contains(t, out, "github "+styles.ArrowRightIcon+" search_issues")
}

func TestMCPToolInvalidParams(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "github_search_issues", Input: `not-json`, Finished: true}
	item := NewMCPToolMessageItem(&sty, toolCall, nil, false)

	out := ansi.Strip(item.Render(100))
	require.Contains(t, out, "Invalid parameters")
}

func TestMCPToolHeaderShowsMCPAndToolNames(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "github_search_issues", MCPServer: "github", MCPTool: "search_issues", Input: `{"query":"bug"}`, Finished: true}
	item := NewMCPToolMessageItem(&sty, toolCall, nil, false)

	out := ansi.Strip(item.Render(100))
	require.Contains(t, out, "github "+styles.ArrowRightIcon+" search_issues")
	require.Contains(t, out, "query")
	require.Contains(t, out, "bug")
}

func TestMCPToolCompactShowsHeaderOnly(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "github_search_issues", Input: `{}`, Finished: true}
	result := &message.ToolResult{ToolCallID: "m1", Content: "distinctive mcp result"}
	item := NewMCPToolMessageItem(&sty, toolCall, result, false)

	compactable, ok := item.(Compactable)
	require.True(t, ok, "tool items must implement Compactable")
	compactable.SetCompact(true)

	out := ansi.Strip(item.Render(100))
	require.NotContains(t, out, "distinctive mcp result")
}

func TestMCPToolEmptyResultShowsHeaderOnly(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "github_search_issues", Input: `{}`, Finished: true}
	result := &message.ToolResult{ToolCallID: "m1", Content: ""}
	item := NewMCPToolMessageItem(&sty, toolCall, result, false)

	out := ansi.Strip(item.Render(100))
	require.Contains(t, out, toolCall.Name)
}

func TestMCPToolCollapsedHidesBody(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "github_search_issues", Input: `{}`, Finished: true}
	result := &message.ToolResult{ToolCallID: "m1", Content: "distinctive mcp result"}
	item := NewMCPToolMessageItem(&sty, toolCall, result, false)

	out := ansi.Strip(item.Render(100))
	require.NotContains(t, out, "distinctive mcp result")
}

func TestMCPToolExpandedShowsBody(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "github_search_issues", Input: `{}`, Finished: true}
	result := &message.ToolResult{ToolCallID: "m1", Content: "distinctive mcp result"}
	item := NewMCPToolMessageItem(&sty, toolCall, result, false)

	expandable, ok := item.(Expandable)
	require.True(t, ok, "tool items must implement Expandable")
	require.True(t, expandable.ToggleExpanded())

	out := ansi.Strip(item.Render(100))
	require.Contains(t, out, "distinctive mcp result")
}

func TestMCPToolExpandedImageOnlyShowsImageLine(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "xiaohongshu_get_login_qrcode", Input: `{}`, Finished: true}
	result := &message.ToolResult{ToolCallID: "m1", Data: "aGVsbG8=", MIMEType: "image/png"}
	item := NewMCPToolMessageItem(&sty, toolCall, result, false)

	expandable, ok := item.(Expandable)
	require.True(t, ok, "tool items must implement Expandable")
	require.True(t, expandable.ToggleExpanded())

	out := ansi.Strip(item.Render(100))
	require.Contains(t, out, "Loaded Image")
	require.Contains(t, out, "image/png")
}

func TestMCPToolExpandedTextAndImageShowsBoth(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "xiaohongshu_get_login_qrcode", Input: `{}`, Finished: true}
	result := &message.ToolResult{ToolCallID: "m1", Content: "scan before the deadline", Data: "aGVsbG8=", MIMEType: "image/png"}
	item := NewMCPToolMessageItem(&sty, toolCall, result, false)

	expandable, ok := item.(Expandable)
	require.True(t, ok, "tool items must implement Expandable")
	require.True(t, expandable.ToggleExpanded())

	out := ansi.Strip(item.Render(100))
	require.Contains(t, out, "scan before the deadline")
	require.Contains(t, out, "Loaded Image")
}

func TestMCPToolCollapsedHidesImageLine(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	toolCall := message.ToolCall{ID: "m1", Name: toolnames.MCPPrefix + "xiaohongshu_get_login_qrcode", Input: `{}`, Finished: true}
	result := &message.ToolResult{ToolCallID: "m1", Data: "aGVsbG8=", MIMEType: "image/png"}
	item := NewMCPToolMessageItem(&sty, toolCall, result, false)

	out := ansi.Strip(item.Render(100))
	require.NotContains(t, out, "Loaded Image")
}
