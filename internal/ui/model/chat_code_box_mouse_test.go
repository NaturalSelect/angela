package model

import (
	"strings"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

// visiblePosition returns the screen row and column of needle in the chat's
// visible rows.
func visiblePosition(t *testing.T, u *UI, needle string) (row, col int) {
	t.Helper()
	rendered := ansi.Strip(u.chat.list.Render())
	for row, line := range strings.Split(rendered, "\n") {
		if idx := strings.Index(line, needle); idx >= 0 {
			return row, ansi.StringWidth(line[:idx])
		}
	}
	require.Failf(t, "text not on screen", "%q is not in:\n%s", needle, rendered)
	return 0, 0
}

func TestChatHandleMouseDownOnCodeBoxCopyLabel(t *testing.T) {
	t.Parallel()

	newChatWithCode := func() *UI {
		u := newTestUI()
		msg := &message.Message{
			ID:   "code-reply",
			Role: message.Assistant,
			Parts: []message.ContentPart{
				message.ReasoningContent{Thinking: "Planning the answer."},
				message.TextContent{Text: "Run this:\n\n```sh\necho hi\n```\n"},
				message.Finish{Reason: message.FinishReasonEndTurn, Time: time.Now().Unix()},
			},
		}
		u.chat.SetMessages(chat.NewAssistantMessageItem(u.com.Styles, msg))
		u.updateLayoutAndSize()
		return u
	}

	t.Run("clicking the label copies at once and starts no selection", func(t *testing.T) {
		t.Parallel()
		u := newChatWithCode()
		row, col := visiblePosition(t, u, "Copy 1")

		handled, cmd := u.chat.HandleMouseDown(col, row)

		require.True(t, handled)
		require.NotNil(t, cmd)
		require.False(t, u.chat.mouseDown, "a copy click must not begin a selection drag")
		require.Equal(t, 0, u.chat.clickCount, "the next click starts a fresh single click")
		require.Equal(t, 0, u.chat.list.Selected())
	})

	t.Run("clicking the code starts a selection as before", func(t *testing.T) {
		t.Parallel()
		u := newChatWithCode()
		row, col := visiblePosition(t, u, "echo hi")

		handled, cmd := u.chat.HandleMouseDown(col, row)

		require.True(t, handled)
		require.NotNil(t, cmd, "a single click still schedules the delayed click")
		require.True(t, u.chat.mouseDown)
		require.Equal(t, 1, u.chat.clickCount)
	})

	t.Run("clicking the thinking box still schedules its expansion", func(t *testing.T) {
		t.Parallel()
		u := newChatWithCode()
		row, col := visiblePosition(t, u, "Planning")

		handled, cmd := u.chat.HandleMouseDown(col, row)

		require.True(t, handled)
		require.NotNil(t, cmd)
		require.True(t, u.chat.mouseDown)
	})
}
