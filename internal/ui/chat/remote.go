package chat

import (
	"cmp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

const PairingItemID = "local:remote-pairing"

// NOTE: Reuse Markdown and copy controls without publishing a chat message.
type pairingItem struct{ *AssistantMessageItem }

func NewPairingItem(sty *styles.Styles, link, qr string) MessageItem {
	scope := "Trusted WSS proxy"
	if strings.HasPrefix(link, "ws://") {
		scope = "Local connections only"
	}
	browser := remote.BrowserLink(link)
	text := "```qr\n" + qr + "\n```\n\n" +
		"```WebSocket\n" + link + "\n```\n\n" +
		"```Browser\n" + browser + "\n```\n\n" +
		"**" + scope + "** · Keep private · Esc to hide and resume control"
	msg := &message.Message{ID: PairingItemID, Role: message.System, Parts: []message.ContentPart{
		message.TextContent{Text: text}, message.Finish{Reason: message.FinishReasonEndTurn},
	}}
	item := newAssistantMessageItem(sty, msg, false)
	item.reply.pairingURL = browser
	return &pairingItem{item}
}

func RemoteID(item MessageItem) string {
	switch m := item.(type) {
	case nil, *pairingItem:
		return ""
	case *UserMessageItem:
		if m.message.IsReminder() {
			return ""
		}
	case *ShellItem:
		// NOTE: The local ID includes the command after the sequence number.
		seq, _, _ := strings.Cut(strings.TrimPrefix(m.id, "shell-"), "-")
		return "shell-" + seq
	}
	id := item.ID()
	if len(id) > 256 || !utf8.ValidString(id) || strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return ""
	}
	return id
}

const remoteAttachmentLimit = 32

func remoteAttachmentName(path string, budget int) string {
	name := path[strings.LastIndexAny(path, `/\`)+1:]
	return remoteText(name, min(256, budget))
}

func RemoteAttachmentNames(atts []message.Attachment, budget int) ([]string, int) {
	var names []string
	for _, a := range atts[:min(remoteAttachmentLimit, len(atts))] {
		name := remoteAttachmentName(cmp.Or(a.FileName, a.FilePath), budget)
		if name != "" {
			names = append(names, name)
			budget -= len(name)
		}
	}
	return names, budget
}

func RemoteItem(item MessageItem, budget int) remote.ChatItem {
	id := RemoteID(item)
	if id == "" {
		return remote.ChatItem{}
	}
	out := remote.ChatItem{ID: id, Version: item.Version()}
	budget = min(budget, 32<<10)
	var text string
	switch m := item.(type) {
	case *UserMessageItem:
		out.Role = "user"
		text = m.message.Content().Text
		if request, ok := m.message.InterruptedResumeRequest(); ok {
			text = request
		}
		for _, part := range m.message.Parts {
			if len(out.Attachments) >= remoteAttachmentLimit || budget <= 0 {
				break
			}
			if a, ok := part.(message.BinaryContent); ok {
				if name := remoteAttachmentName(a.Path, budget); name != "" {
					out.Attachments = append(out.Attachments, name)
					budget -= len(name)
				}
			}
		}
	case *QueuedMessageItem:
		out.Role, out.Status = "user", "queued"
		text = m.prompt
		out.Attachments, budget = RemoteAttachmentNames(m.atts, budget)
	case *AssistantMessageItem:
		out.Role = "assistant"
		if m.summaryFolded {
			out.Status = "summary"
		} else {
			text = m.message.Content().Text
		}
	case *SystemNoticeItem:
		out.Role, text = "system", m.text
	case *SideQuestionItem:
		out.Role = "side_question"
		out.Text = remoteText(m.question, budget)
		if m.pending {
			out.Status = "running"
		} else if m.err != nil {
			out.Status = "error"
		} else if len(out.Text) < budget {
			out.Text += "\n" + remoteText(m.answer, budget-len(out.Text)-1)
		}
		return out
	case *ShellItem:
		out.Role, out.Tool = "tool", "shell"
		out.Status = "success"
		if m.pending {
			out.Status = "running"
		} else if m.exitCode != 0 {
			out.Status = "error"
		}

	case ToolMessageItem:
		out.Role = "tool"
		out.Tool = remoteText(m.ToolCall().Name, min(256, budget))
		budget -= len(out.Tool)
		out.Status = remoteToolStatus(m.Status())

	default:
		out.Role = "info"
	}
	out.Text = remoteText(text, budget)
	return out
}

func remoteToolStatus(status ToolStatus) string {
	switch status {
	case ToolStatusAwaitingPermission:
		return "awaiting_permission"
	case ToolStatusRunning:
		return "running"
	case ToolStatusSuccess:
		return "success"
	case ToolStatusError:
		return "error"
	case ToolStatusCanceled:
		return "canceled"
	default:
		return ""
	}
}

func remoteText(s string, budget int) string {
	if budget <= 0 || s == "" {
		return ""
	}
	// NOTE: Limit work before sanitizing a potentially large message.
	s = strings.ToValidUTF8(s[:min(len(s), budget)], "")
	if strings.Contains(s, "\x1b") {
		s = ansi.Strip(s)
	}
	for _, tag := range []string{"<system-reminder>", "<system_reminder>", "<loaded_skill>"} {
		s, _, _ = strings.Cut(s, tag)
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
	return strings.Clone(s)
}
