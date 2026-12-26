package chat

import (
	"image/color"
	"strings"
	"testing"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	qrcode "github.com/skip2/go-qrcode"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

func TestRemotePairingIsLocalMarkdown(t *testing.T) {
	t.Parallel()
	sty := styles.AngelaTeal()
	link := "ws://127.0.0.1:4567/ws#local-only"
	browser := remote.BrowserLink(link)
	symbol, err := qrcode.New(browser, qrcode.Medium)
	require.NoError(t, err)
	qr := strings.TrimSuffix(symbol.ToSmallString(false), "\n")
	item := NewPairingItem(&sty, link, qr, remote.Local).(*pairingItem)
	require.Empty(t, RemoteID(item))
	require.Empty(t, RemoteItem(item, 32768))
	require.Contains(t, item.Message().Content().Text, "```qr\n"+qr+"\n```\n\n```WebSocket\n"+link+"\n```\n\n```Browser\n"+browser+"\n```")
	for _, width := range []int{100, 28, 100} {
		rendered := item.Render(width)
		view := ansi.Strip(rendered)
		lines := strings.Split(view, "\n")
		scr := uv.NewScreenBuffer(width, len(lines))
		uv.NewStyledString(rendered).Draw(scr, scr.Bounds())
		var clickable strings.Builder
		for y := range lines {
			for x := range width {
				cell := scr.CellAt(x, y)
				if cell.Link.URL != "" {
					require.Equal(t, browser, cell.Link.URL)
					clickable.WriteString(cell.Content)
				}
			}
		}
		require.Equal(t, browser, clickable.String())
		if width == 28 {
			require.Contains(t, view, "Widen the terminal")
			require.NotContains(t, view, "█")
		} else {
			rows := strings.Split(qr, "\n")
			require.Greater(t, len(lines), len(rows))
			prefix, _, found := strings.Cut(lines[1], "█")
			require.True(t, found)
			x := ansi.StringWidth(prefix)
			for i, row := range rows {
				require.Equal(t, row, ansi.Cut(lines[i+1], x, x+ansi.StringWidth(row)))
			}
			pixels := scr.CellAt(x, 1).Style
			require.Equal(t, color.White, color.Gray16Model.Convert(pixels.Fg))
			require.Equal(t, color.Black, color.Gray16Model.Convert(pixels.Bg))
			require.Contains(t, view, link)
		}
		code, ok := item.reply.codeBlock(1)
		require.True(t, ok)
		require.Equal(t, qr, code)
		code, ok = item.reply.codeBlock(2)
		require.True(t, ok)
		require.Equal(t, link, code)
		code, ok = item.reply.codeBlock(3)
		require.True(t, ok)
		require.Equal(t, browser, code)
	}
}

func TestRemoteChatPublicFields(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	msg := &message.Message{
		ID: "a", Role: message.Assistant, Model: "private", Provider: "private",
		Parts: []message.ContentPart{
			message.ReasoningContent{
				Thinking: "\x1b[31mchecking\x1b[0m\x00\u202e <system-reminder> tags", StartedAt: 10, FinishedAt: 17,
				Signature: "private", ThoughtSignature: "private", ToolID: "private",
				ResponsesItems: []message.ResponsesReasoningItem{{
					ItemID: "private", EncryptedContent: new("private"), Summary: []string{"private"},
				}},
			},
			message.TextContent{Text: "public"},
			message.ToolCall{ID: "call", Input: "private"},
			message.Finish{Message: "private", Details: "private"},
		},
	}
	a := NewAssistantMessageItem(&sty, msg).(*AssistantMessageItem)
	require.Equal(t, remote.ChatItem{
		ID: "a", Role: "assistant", Text: "public", Thinking: "checking <system-reminder> tags", ThinkingSeconds: 7,
	}, RemoteItem(a, 1024))
	public := remote.ChatItem{ID: "a", Role: "assistant", Text: "public"}
	reasoning := msg.ReasoningContent()
	reasoning.Thinking = ""
	msg.Parts[0] = reasoning
	require.Equal(t, public, RemoteItem(a, 1024), "provider metadata is not a fallback for missing text")
	msg.IsSummaryMessage = true
	reasoning.Thinking = "private"
	msg.Parts[0] = reasoning
	require.Equal(t, public, RemoteItem(a, 1024))
	a.SetSummaryFolded(true)
	require.Equal(t, remote.ChatItem{ID: "a", Version: a.Version(), Role: "assistant", Status: "summary"}, RemoteItem(a, 1024))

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

func TestRemoteThinkingBudget(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()
	msg := &message.Message{ID: "a", Role: message.Assistant, Parts: []message.ContentPart{
		message.ReasoningContent{Thinking: strings.Repeat("界", 12000) + "最新", StartedAt: 10},
		message.TextContent{Text: "answer"},
	}}
	item := NewAssistantMessageItem(&sty, msg)
	got := RemoteItem(item, 64<<10)
	require.Equal(t, "answer", got.Text)
	require.True(t, strings.HasPrefix(got.Thinking, "…"))
	require.True(t, strings.HasSuffix(got.Thinking, "最新"))
	require.True(t, utf8.ValidString(got.Thinking))
	require.InDelta(t, 32<<10, len(got.Text)+len(got.Thinking), 2)
	require.Zero(t, got.ThinkingSeconds)
	require.Equal(t, "…最新", RemoteItem(item, len("answer…最新")+1).Thinking)
	require.Empty(t, RemoteItem(item, len("answer")+2).Thinking)
	require.Equal(t, remote.ChatItem{ID: "a", Role: "assistant", Text: "ans"}, RemoteItem(item, 3))
}

func TestRemoteChatTools(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	tool := NewToolMessageItem(&sty, "a", message.ToolCall{
		ID: "call", Name: "Read", Input: `{"file_path":"/private/file.go",`,
	}, nil, false, "")
	require.Equal(t, remote.ChatItem{ID: "call", Role: "tool", Tool: "Read", Status: "running"}, RemoteItem(tool, 1024))
	tool.SetToolCall(message.ToolCall{ID: "call", Name: "Read", Input: `{"file_path":"/private/file.go","description":"private"}`})
	require.Equal(t, "file", RemoteItem(tool, len("Readfile")).Target)
	tool.SetToolCall(message.ToolCall{ID: "call", Name: "Read", Input: `{"file_path":"/private/\u001b[31mfile.go\u001b[0m\u202e","description":"private"}`})
	tool.SetStatus(ToolStatusAwaitingPermission)
	require.Equal(t, "awaiting_permission", RemoteItem(tool, 1024).Status)
	result := &message.ToolResult{Content: "\x1b[31mvisible\x1b[0m\x00" + reminder.Wrap("private"), Data: "private", Metadata: "private"}
	tool.SetResult(result)
	got := RemoteItem(tool, 1024)
	require.Equal(t, remote.ChatItem{ID: "call", Version: tool.Version(), Role: "tool", Tool: "Read", Target: "file.go", Status: "success"}, got)
	tool.SetResult(&message.ToolResult{IsError: true, Content: "error"})
	require.Equal(t, "error", RemoteItem(tool, 1024).Status)

	shell := NewShellItem(&sty, "git diff --exit-code", "private output", 1)
	got = RemoteItem(shell, 1024)
	require.NotContains(t, got.ID, "git")
	require.Equal(t, RemoteID(shell), got.ID)
	require.Equal(t, "git diff --exit-code", got.Text)
	require.Equal(t, "error", got.Status)
}

func TestRemoteBashCommand(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()
	call := message.ToolCall{ID: "call", Name: "Bash", Input: `{"command":"incomplete`}
	item := NewToolMessageItem(&sty, "a", call, nil, false, "")
	require.Empty(t, RemoteItem(item, 1024).Text)
	call.Input = `{"command":"echo 界\ngit status","description":"private","working_dir":"/private"}`
	call.Finished = true
	item.SetToolCall(call)
	item.SetStatus(ToolStatusAwaitingPermission)
	got := RemoteItem(item, 1024)
	require.Equal(t, "echo 界\ngit status", got.Text)
	require.Empty(t, got.Target)
	require.Equal(t, "awaiting_permission", got.Status)
	item.SetResult(&message.ToolResult{Content: "private", Metadata: "private"})
	require.Equal(t, got.Text, RemoteItem(item, 1024).Text)
	budget := len(got.Tool) + len("echo …") + 1
	require.Equal(t, "echo …", RemoteItem(item, budget).Text)
	item.SetToolCall(message.ToolCall{ID: call.ID, Name: "Other", Input: `{"command":"private"}`})
	require.Empty(t, RemoteItem(item, 1024).Text)
}

func TestRemoteBashHookRewrite(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()
	call := message.ToolCall{ID: "call", Name: "Bash", Input: `{"command":"git status"}`, Finished: true}
	result := &message.ToolResult{
		Content:  "private output",
		Metadata: `{"hook":{"input_rewrite":true,"reason":"private reason","hooks":[{"name":"private hook"}]}}`,
	}
	item := NewToolMessageItem(&sty, "a", call, nil, false, "")
	require.False(t, RemoteItem(item, 1024).InputRewritten)
	item.SetResult(result)
	stored := NewToolMessageItem(&sty, "a", call, result, false, "")
	for _, tool := range []ToolMessageItem{item, stored} {
		require.Equal(t, remote.ChatItem{
			ID: "call", Version: tool.Version(), Role: "tool", Tool: "Bash", Status: "success",
			Text: "git status", InputRewritten: true,
		}, RemoteItem(tool, 1024))
	}
}

func TestRemoteCommandKeepsLiteralTags(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()
	const command = `git log --grep='<system-reminder>|<system_reminder>|<loaded_skill>' --oneline`
	call := message.ToolCall{ID: "call", Name: "Bash", Input: `{"command":"` + command + `"}`, Finished: true}
	for _, item := range []MessageItem{
		NewToolMessageItem(&sty, "a", call, nil, false, ""),
		NewShellItem(&sty, "\x1b[31m"+command+"\x1b[0m\u202e", "private", 0),
	} {
		got := RemoteItem(item, 1024)
		require.Equal(t, command, got.Text)
		require.Empty(t, RemoteItem(item, len(got.Tool)+2).Text)
	}
	require.Equal(t, "hello", remoteText("hello<system-reminder>private", 1024))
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
