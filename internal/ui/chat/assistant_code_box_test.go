package chat

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

func assistantMessageWithCode(id string, thinking bool) *message.Message {
	parts := []message.ContentPart{}
	if thinking {
		parts = append(parts, message.ReasoningContent{Thinking: "Let me think about this first."})
	}
	parts = append(parts,
		message.TextContent{Text: "Here you go:\n\n```go\nfunc main() {}\n```\n\nAnd a second one:\n\n```sh\necho hi\n```\n"},
		message.Finish{Reason: message.FinishReasonEndTurn, Time: time.Now().Unix()},
	)
	return &message.Message{ID: id, Role: message.Assistant, Parts: parts}
}

func TestAssistantMessageItemCopyCodeBlockAt(t *testing.T) {
	t.Parallel()

	for _, withThinking := range []bool{false, true} {
		name := "without thinking"
		if withThinking {
			name = "with thinking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sty := styles.CharmtonePantera()
			item := NewAssistantMessageItem(&sty, assistantMessageWithCode("copy-at", withThinking)).(*AssistantMessageItem)
			rendered := item.RawRender(80)

			for _, label := range []string{"Copy 1", "Copy 2"} {
				row, col := locate(t, rendered, label)
				require.NotNil(t, item.CopyCodeBlockAt(col+MessageLeftPaddingTotal, row), label)
				require.Nil(t, item.CopyCodeBlockAt(col+MessageLeftPaddingTotal, row+1), "the row under %s is code", label)
				require.Nil(t, item.CopyCodeBlockAt(MessageLeftPaddingTotal, row), "the corner left of %s is not a button", label)
			}

			proseRow, proseCol := locate(t, rendered, "Here you go")
			require.Nil(t, item.CopyCodeBlockAt(proseCol+MessageLeftPaddingTotal, proseRow))
		})
	}
}

func TestExpandedSummaryCopyCodeBlockAtTheLabel(t *testing.T) {
	t.Parallel()

	item := newSummaryItem(finishedSummary("Here you go:\n\n```go\nfunc main() {}\n```\n"))
	item.SetSummaryFolded(false)
	rendered := item.RawRender(summaryTestWidth)

	row, col := locate(t, rendered, "Copy 1")
	require.NotNil(t, item.CopyCodeBlockAt(col+MessageLeftPaddingTotal, row))
	proseRow, proseCol := locate(t, rendered, "Here you go")
	require.Nil(t, item.CopyCodeBlockAt(proseCol+MessageLeftPaddingTotal, proseRow), "the header must not shift the label up onto the prose")
}

func TestAssistantMessageItemCopyCodeBlockAtWithoutCode(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewAssistantMessageItem(&sty, finishedAssistantMessage("plain", "No code in this reply.")).(*AssistantMessageItem)
	rendered := item.RawRender(80)

	row, col := locate(t, rendered, "code")
	require.Nil(t, item.CopyCodeBlockAt(col+MessageLeftPaddingTotal, row))
}

func TestAssistantMessageItemCopyCodeBlockByNumberKey(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewAssistantMessageItem(&sty, assistantMessageWithCode("copy-key", false)).(*AssistantMessageItem)
	item.RawRender(80)

	for _, key := range []string{"1", "2"} {
		handled, cmd := item.HandleKeyEvent(tea.KeyPressMsg{Code: rune(key[0]), Text: key})
		require.True(t, handled, key)
		require.NotNil(t, cmd, key)
	}
	for _, key := range []string{"0", "3", "9"} {
		handled, cmd := item.HandleKeyEvent(tea.KeyPressMsg{Code: rune(key[0]), Text: key})
		require.False(t, handled, "%s names no code block, so it falls through to the global keys", key)
		require.Nil(t, cmd, key)
	}
}

func TestAssistantMessageItemNumberKeyWithoutCode(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewAssistantMessageItem(&sty, finishedAssistantMessage("plain-key", "Nothing to copy.")).(*AssistantMessageItem)
	item.RawRender(80)

	handled, cmd := item.HandleKeyEvent(tea.KeyPressMsg{Code: '1', Text: "1"})
	require.False(t, handled)
	require.Nil(t, cmd)
}

func TestAssistantMessageItemStreamingCodeBlockGrows(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	msg := &message.Message{
		ID:    "streaming-code",
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "Look:\n\n```go\nfunc a() {}"}},
	}
	item := NewAssistantMessageItem(&sty, msg).(*AssistantMessageItem)
	before := item.RawRender(60)
	require.Contains(t, before, "Copy 1")

	item.SetMessage(&message.Message{
		ID:    "streaming-code",
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "Look:\n\n```go\nfunc a() {}\nfunc b() {}\n```\n\nDone."}},
	})
	after := item.RawRender(60)
	require.Greater(t, strings.Count(after, "\n"), strings.Count(before, "\n"))

	row, col := locate(t, after, "Copy 1")
	require.NotNil(t, item.CopyCodeBlockAt(col+MessageLeftPaddingTotal, row))
}

func TestAssistantMessageItemCopyFlipsTheButtonToCopiedAndBack(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewAssistantMessageItem(&sty, assistantMessageWithCode("copied", false)).(*AssistantMessageItem)
	before := item.RawRender(80)
	require.Contains(t, ansi.Strip(item.Render(80)), "Copy 1", "warms the prefixed render cache")

	row, col := locate(t, before, "Copy 1")
	require.NotNil(t, item.CopyCodeBlockAt(col+MessageLeftPaddingTotal, row))

	copied := item.RawRender(80)
	plain := ansi.Strip(copied)
	require.Contains(t, plain, "Copied")
	require.NotContains(t, plain, "Copy 1")
	require.Contains(t, plain, "Copy 2", "only the copied box flips")
	copiedRow, copiedCol := locate(t, copied, "Copied")
	require.Equal(t, row, copiedRow)
	require.Equal(t, col, copiedCol, "the button stays where it was")
	require.Contains(t, ansi.Strip(item.Render(80)), "Copied", "the prefixed render cache must not serve the old button")

	item.ExpireCodeBlockCopied(item.copiedSeq)
	restored := ansi.Strip(item.RawRender(80))
	require.Contains(t, restored, "Copy 1")
	require.NotContains(t, restored, "Copied")
	require.Contains(t, ansi.Strip(item.Render(80)), "Copy 1")
}

func TestAssistantMessageItemNumberKeyFlipsTheButtonToCopied(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewAssistantMessageItem(&sty, assistantMessageWithCode("copied-key", false)).(*AssistantMessageItem)
	item.RawRender(80)

	handled, cmd := item.HandleKeyEvent(tea.KeyPressMsg{Code: '2', Text: "2"})
	require.True(t, handled)
	require.NotNil(t, cmd)

	plain := ansi.Strip(item.RawRender(80))
	require.Contains(t, plain, "Copied")
	require.Contains(t, plain, "Copy 1")
	require.NotContains(t, plain, "Copy 2")
}

func TestAssistantMessageItemStaleCopiedExpiryIsIgnored(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewAssistantMessageItem(&sty, assistantMessageWithCode("copied-stale", false)).(*AssistantMessageItem)
	item.RawRender(80)

	require.NotNil(t, item.copyCodeBlock(1))
	first := item.copiedSeq
	require.NotNil(t, item.copyCodeBlock(2))

	item.ExpireCodeBlockCopied(first)
	plain := ansi.Strip(item.RawRender(80))
	require.Contains(t, plain, "Copy 1")
	require.NotContains(t, plain, "Copy 2", "the second copy keeps its full duration")
	require.Contains(t, plain, "Copied")

	item.ExpireCodeBlockCopied(item.copiedSeq)
	require.NotContains(t, ansi.Strip(item.RawRender(80)), "Copied")
}

func TestExpandedSummaryCopyFlipsTheButtonToCopied(t *testing.T) {
	t.Parallel()

	item := newSummaryItem(finishedSummary("Here you go:\n\n```go\nfunc main() {}\n```\n"))
	item.SetSummaryFolded(false)
	rendered := item.RawRender(summaryTestWidth)

	row, col := locate(t, rendered, "Copy 1")
	require.NotNil(t, item.CopyCodeBlockAt(col+MessageLeftPaddingTotal, row))
	require.Contains(t, ansi.Strip(item.RawRender(summaryTestWidth)), "Copied")
}

// A folded summary skips the content render, so the layout of the last
// expanded render stays behind and must not answer copy requests.
func TestFoldedSummaryDoesNotCopyItsHiddenCodeBlocks(t *testing.T) {
	t.Parallel()

	item := newSummaryItem(finishedSummary("Here you go:\n\n```go\nfunc main() {}\n```\n"))
	item.SetSummaryFolded(true)
	item.RawRender(summaryTestWidth)
	item.SetSummaryFolded(false)
	row, col := locate(t, item.RawRender(summaryTestWidth), "Copy 1")
	item.SetSummaryFolded(true)
	item.RawRender(summaryTestWidth)

	handled, cmd := item.HandleKeyEvent(tea.KeyPressMsg{Code: '1', Text: "1"})
	require.False(t, handled)
	require.Nil(t, cmd)
	require.Nil(t, item.CopyCodeBlockAt(col+MessageLeftPaddingTotal, row))
	require.Zero(t, item.reply.copied, "no hidden box may be marked copied")

	item.SetSummaryFolded(false)
	item.RawRender(summaryTestWidth)
	handled, cmd = item.HandleKeyEvent(tea.KeyPressMsg{Code: '1', Text: "1"})
	require.True(t, handled, "expanding again brings the copy keys back")
	require.NotNil(t, cmd)
}
