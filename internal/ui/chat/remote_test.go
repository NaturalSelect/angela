package chat

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

func TestRemoteChatPublicFields(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	msg := &message.Message{
		ID: "a", Role: message.Assistant, Model: "private", Provider: "private",
		Parts: []message.ContentPart{
			message.ReasoningContent{Thinking: "private"},
			message.TextContent{Text: "public"},
			message.ToolCall{ID: "call", Input: "private"},
			message.Finish{Message: "private", Details: "private"},
		},
	}
	a := NewAssistantMessageItem(&sty, msg)
	require.Equal(t, remote.ChatItem{ID: "a", Role: "assistant", Text: "public"}, RemoteItem(a, 1024))

	user := &message.Message{ID: "u", Role: message.User, Parts: []message.ContentPart{
		message.TextContent{Text: message.WrapInterruptedPrompt("prompt")},
		message.BinaryContent{Path: "/private/notes.md", Data: []byte("private")},
		message.BinaryContent{Path: `C:\private\photo.png`, Data: []byte("private")},
	}}
	item := NewUserMessageItem(&sty, user, nil)
	got := RemoteItem(item, 1024)
	require.Equal(t, remote.ChatItem{ID: "u", Role: "user", Text: "prompt", Attachments: []string{"notes.md", "photo.png"}}, got)
	user.Parts[1] = message.BinaryContent{Path: "new.md"}
	require.Equal(t, "notes.md", got.Attachments[0])

	user.Parts = []message.ContentPart{message.TextContent{Text: reminder.Wrap("private")}}
	require.Empty(t, RemoteID(item))
	require.Empty(t, RemoteItem(item, 1024))
	user.Parts = []message.ContentPart{message.TextContent{Text: "<loaded_skill><instructions>private</instructions></loaded_skill>"}}
	require.Empty(t, RemoteItem(item, 1024).Text)
}

func TestRemoteChatTools(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	tool := NewToolMessageItem(&sty, "a", message.ToolCall{ID: "call", Name: "Read", Input: "private"}, nil, false, "")
	require.Equal(t, remote.ChatItem{ID: "call", Role: "tool", Tool: "Read", Status: "running"}, RemoteItem(tool, 1024))
	tool.SetStatus(ToolStatusAwaitingPermission)
	require.Equal(t, "awaiting_permission", RemoteItem(tool, 1024).Status)
	result := &message.ToolResult{Content: "\x1b[31mvisible\x1b[0m\x00" + reminder.Wrap("private"), Data: "private", Metadata: "private"}
	tool.SetResult(result)
	got := RemoteItem(tool, 1024)
	require.Equal(t, remote.ChatItem{ID: "call", Version: tool.Version(), Role: "tool", Tool: "Read", Status: "success"}, got)
	tool.SetResult(&message.ToolResult{IsError: true, Content: "error"})
	require.Equal(t, "error", RemoteItem(tool, 1024).Status)

	shell := NewShellItem(&sty, "private-command", "output", 1)
	got = RemoteItem(shell, 1024)
	require.NotContains(t, got.ID, "private")
	require.Equal(t, RemoteID(shell), got.ID)
	require.Empty(t, got.Text)
	require.Equal(t, "error", got.Status)
}

func TestRemoteChatTextBudget(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	prompt := strings.Repeat("界", 100000)
	item := NewQueuedMessageItem(&sty, prompt, []message.Attachment{{FileName: "a.md", Content: []byte("private")}}, 0)
	got := RemoteItem(item, len(prompt))
	require.Equal(t, []string{"a.md"}, got.Attachments)
	require.True(t, utf8.ValidString(got.Text))
	require.InDelta(t, 32<<10, len(got.Text)+len(got.Attachments[0]), 2)
	require.Equal(t, "界", RemoteItem(item, 8).Text)
}
