package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	mcptools "github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

type recordingMCPTool struct {
	*tools.Tool
	response fantasy.ToolResponse
	err      error
}

func (m *recordingMCPTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	m.response, m.err = m.Tool.Run(ctx, call)
	return m.response, m.err
}

func TestMCPToolResultHistory(t *testing.T) {
	t.Parallel()
	const name = "history"
	const text = "first line\nsecond line"
	image := []byte{0x89, 0x50, 0x4e, 0x47}
	type args struct {
		Fail  bool `json:"fail"`
		Image bool `json:"image"`
	}
	server := mcp.NewServer(&mcp.Implementation{Name: name}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "report"}, func(_ context.Context, _ *mcp.CallToolRequest, in args) (*mcp.CallToolResult, any, error) {
		content := []mcp.Content{&mcp.TextContent{Text: "first line"}, &mcp.TextContent{Text: "second line"}}
		if in.Image {
			content = append(content, &mcp.ImageContent{Data: image, MIMEType: "image/png"})
		}
		return &mcp.CallToolResult{IsError: in.Fail, Content: content}, nil, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	cfg := config.NewTestStore(&config.Config{
		Options: &config.Options{DataDirectory: t.TempDir()},
		MCP:     config.MCPs{name: {Type: config.MCPHttp, URL: httpServer.URL}},
	})
	clients := mcptools.NewClientSet()
	t.Cleanup(func() { require.NoError(t, clients.DisableSingle(cfg, name)) })
	require.NoError(t, clients.InitializeSingle(t.Context(), name, cfg))

	for _, tc := range []struct {
		name           string
		args           args
		supportsImages bool
	}{
		{name: "text"},
		{name: "text error", args: args{Fail: true}},
		{name: "image", args: args{Image: true}, supportsImages: true},
		{name: "image error", args: args{Fail: true, Image: true}, supportsImages: true},
		{name: "image error on text-only model", args: args{Fail: true, Image: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := testEnv(t)
			env.mcpClients = clients
			registered := tools.GetMCPTools(cfg, env.workingDir, clients)
			require.Len(t, registered, 1)
			tool := &recordingMCPTool{Tool: registered[0]}
			input, err := json.Marshal(tc.args)
			require.NoError(t, err)
			model := &singleToolCallModel{toolName: tool.Name(), toolInput: string(input)}
			sa, agent := testSessionAgent(env, model, nil, "", tool)
			agent.Model.CatwalkCfg.SupportsImages = tc.supportsImages
			sess, err := env.sessions.Create(t.Context(), "session")
			require.NoError(t, err)
			res, err := sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "report"})
			require.NoError(t, err)
			require.Equal(t, "done", res.Response.Content.Text())
			msgs, err := env.messages.List(t.Context(), sess.ID)
			require.NoError(t, err)
			result := findToolResult(t, msgs)
			require.NoError(t, tool.err)
			require.Equal(t, tc.args.Fail, tool.response.IsError)
			require.Equal(t, tool.response.IsError, result.IsError)
			require.Equal(t, tool.response.Content, result.Content)
			if tc.args.Image && tc.supportsImages {
				path, ok := strings.CutPrefix(result.Content, text+"\n\nThe file is saved at ")
				require.True(t, ok, "%s", result.Content)
				saved, err := os.ReadFile(strings.TrimSuffix(path, "."))
				require.NoError(t, err)
				require.Equal(t, image, saved)
				if !tc.args.Fail {
					require.Equal(t, "image/png", result.MIMEType)
					require.Equal(t, base64.StdEncoding.EncodeToString(image), result.Data)
				}
			} else {
				require.Equal(t, text, result.Content)
			}
		})
	}
}

func TestConvertToToolResult_InvalidBase64(t *testing.T) {
	t.Parallel()

	a := &sessionAgent{}
	result := fantasy.ToolResultContent{
		ToolCallID: "call_123",
		ToolName:   "test_tool",
		Result: fantasy.ToolResultOutputContentMedia{
			Data:      "abc\x80def",
			MediaType: "image/png",
		},
	}

	tr := a.convertToToolResult(result)
	require.True(t, tr.IsError)
	require.Empty(t, tr.Data)
	require.Contains(t, tr.Content, "invalid encoding")
	require.Equal(t, "call_123", tr.ToolCallID)
	require.Equal(t, "test_tool", tr.Name)
}

func TestConvertToToolResult_ValidMedia(t *testing.T) {
	t.Parallel()

	a := &sessionAgent{}
	validData := base64.StdEncoding.EncodeToString([]byte("test image data"))

	result := fantasy.ToolResultContent{
		ToolCallID: "call_456",
		ToolName:   "screenshot",
		Result: fantasy.ToolResultOutputContentMedia{
			Data:      validData,
			MediaType: "image/png",
			Text:      "Screenshot captured",
		},
	}

	tr := a.convertToToolResult(result)
	require.False(t, tr.IsError)
	require.Equal(t, validData, tr.Data)
	require.Equal(t, "image/png", tr.MIMEType)
	require.Equal(t, "Screenshot captured", tr.Content)
}

func TestConvertToToolResult_ValidMediaNoText(t *testing.T) {
	t.Parallel()

	a := &sessionAgent{}
	validData := base64.StdEncoding.EncodeToString([]byte("test image data"))

	result := fantasy.ToolResultContent{
		ToolCallID: "call_789",
		ToolName:   toolnames.Read,
		Result: fantasy.ToolResultOutputContentMedia{
			Data:      validData,
			MediaType: "image/jpeg",
		},
	}

	tr := a.convertToToolResult(result)
	require.False(t, tr.IsError)
	require.Equal(t, validData, tr.Data)
	require.Equal(t, "image/jpeg", tr.MIMEType)
	require.Equal(t, "Loaded image/jpeg content", tr.Content)
}

func TestConvertToToolResult_ASCIIButInvalidBase64(t *testing.T) {
	t.Parallel()

	a := &sessionAgent{}
	result := fantasy.ToolResultContent{
		ToolCallID: "call_abc",
		ToolName:   toolnames.MCPPrefix + "tool",
		Result: fantasy.ToolResultOutputContentMedia{
			Data:      "not-valid-base64!!!",
			MediaType: "image/png",
		},
	}

	tr := a.convertToToolResult(result)
	require.True(t, tr.IsError)
	require.Empty(t, tr.Data)
	require.Contains(t, tr.Content, "invalid encoding")
}
