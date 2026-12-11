package model

import (
	"testing"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

const summaryFoldHint = styles.FoldClosedIcon + " " + styles.ToolSuccess + " Context compacted"

func newFinishedSummaryItem(u *UI, id string) chat.MessageItem {
	return chat.NewAssistantMessageItem(u.com.Styles, &message.Message{
		ID:               id,
		Role:             message.Assistant,
		IsSummaryMessage: true,
		Parts: []message.ContentPart{
			message.TextContent{Text: "summary body"},
			message.Finish{Reason: message.FinishReasonEndTurn, Time: 1},
		},
	})
}

func newFinishedReplyItem(u *UI, id string) chat.MessageItem {
	return chat.NewAssistantMessageItem(u.com.Styles, &message.Message{
		ID:   id,
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: "ordinary reply"},
			message.Finish{Reason: message.FinishReasonEndTurn, Time: 1},
		},
	})
}

func renderedItem(item chat.MessageItem) string {
	return ansi.Strip(item.Render(100))
}

func TestChatSummaryFoldedAppliesToItemsAddedLater(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		add  func(u *UI, items ...chat.MessageItem)
	}{
		{"SetMessages", func(u *UI, items ...chat.MessageItem) { u.chat.SetMessages(items...) }},
		{"AppendMessages", func(u *UI, items ...chat.MessageItem) { u.chat.AppendMessages(items...) }},
		{"PrependMessages", func(u *UI, items ...chat.MessageItem) {
			u.chat.SetMessages(newFinishedReplyItem(u, "seed"))
			u.chat.PrependMessages(items...)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u := newTestUI()
			u.chat.SetSummaryFolded(true)

			summary := newFinishedSummaryItem(u, "summary")
			reply := newFinishedReplyItem(u, "reply")
			tt.add(u, summary, reply)

			require.Contains(t, renderedItem(summary), summaryFoldHint)
			require.NotContains(t, renderedItem(summary), "summary body")
			require.Contains(t, renderedItem(reply), "ordinary reply",
				"an ordinary assistant message must not fold")
		})
	}
}

func TestChatSetSummaryFoldedUpdatesItemsAlreadyShown(t *testing.T) {
	t.Parallel()
	u := newTestUI()
	summary := newFinishedSummaryItem(u, "summary")
	u.chat.SetMessages(summary)
	require.Contains(t, renderedItem(summary), "summary body")

	u.chat.SetSummaryFolded(true)
	require.True(t, u.chat.SummaryFolded())
	require.Contains(t, renderedItem(summary), summaryFoldHint)
	require.NotContains(t, renderedItem(summary), "summary body")

	u.chat.SetSummaryFolded(false)
	require.False(t, u.chat.SummaryFolded())
	require.Contains(t, renderedItem(summary), "summary body")
	require.NotContains(t, renderedItem(summary), summaryFoldHint)
}

func newUserPromptItem(u *UI, id, text string) chat.MessageItem {
	return chat.NewUserMessageItem(u.com.Styles, &message.Message{
		ID:    id,
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: text}},
	}, nil)
}

func TestChatSummaryFoldedAlsoFoldsResumePrompt(t *testing.T) {
	t.Parallel()
	u := newTestUI()
	u.chat.SetSummaryFolded(true)

	resume := newUserPromptItem(u, "resume", message.WrapInterruptedPrompt("xyzzy"))
	typed := newUserPromptItem(u, "typed", "plain-typed-prompt")
	u.chat.AppendMessages(resume, typed)

	const wrapper = "The previous session was interrupted"
	require.Contains(t, renderedItem(resume), "Resumed: xyzzy")
	require.NotContains(t, renderedItem(resume), wrapper)
	require.Contains(t, renderedItem(typed), "plain-typed-prompt")

	u.chat.SetSummaryFolded(false)
	require.Contains(t, renderedItem(resume), wrapper)
	require.NotContains(t, renderedItem(resume), "Resumed:")
}
