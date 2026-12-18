package chat

import (
	"strings"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

const summaryTestWidth = 100

func summaryMessage(parts ...message.ContentPart) *message.Message {
	return &message.Message{
		ID:               "summary",
		Role:             message.Assistant,
		IsSummaryMessage: true,
		CreatedAt:        time.Now().Unix(),
		Parts:            parts,
	}
}

func finishedSummary(body string) *message.Message {
	return summaryMessage(
		message.TextContent{Text: body},
		message.Finish{Reason: message.FinishReasonEndTurn, Time: testFinishTime},
	)
}

func newSummaryItem(msg *message.Message) *AssistantMessageItem {
	sty := styles.CharmtonePantera()
	return NewAssistantMessageItem(&sty, msg).(*AssistantMessageItem)
}

func renderedSummary(item *AssistantMessageItem) string {
	return ansi.Strip(item.RawRender(summaryTestWidth))
}

func TestSummaryProgressLinearThenSlows(t *testing.T) {
	t.Parallel()

	require.InDelta(t, 0.168, summaryProgress(2_800), 1e-9)
	require.InDelta(t, 0.288, summaryProgress(4_800), 1e-9)
	require.InDelta(t, 0.90, summaryProgress(15_000), 1e-9)

	before := summaryProgress(15_000) - summaryProgress(14_999)
	after := summaryProgress(15_001) - summaryProgress(15_000)
	require.InDelta(t, before, after, 1e-7)
	require.Less(t, summaryProgress(20_000)-summaryProgress(17_500),
		summaryProgress(17_500)-summaryProgress(15_000))
}

func TestSummaryProgressGrowsButNeverCompletes(t *testing.T) {
	t.Parallel()

	require.Zero(t, summaryProgress(0))
	prev := 0.0
	for _, tokens := range []int{1, 100, 1_500, 3_000, 15_000, 17_500, 20_000, 25_000} {
		got := summaryProgress(tokens)
		require.Greater(t, got, prev, "progress must grow with tokens (%d)", tokens)
		require.Less(t, got, summaryProgressCap)
		prev = got
	}
	require.InDelta(t, summaryProgressCap, summaryProgress(10_000_000), 1e-9)
}

func TestRenderSummaryProgressBar(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	bar := func(fraction float64) string {
		return ansi.Strip(renderSummaryProgressBar(&sty, fraction, 10))
	}
	require.Equal(t, strings.Repeat("▱", 10), bar(0))
	require.Equal(t, strings.Repeat("▰", 5)+strings.Repeat("▱", 5), bar(0.5))
	require.Equal(t, strings.Repeat("▰", 9)+"▱", bar(summaryProgressCap),
		"the capped fraction must leave the bar visibly incomplete")
	require.Equal(t, strings.Repeat("▰", 10), bar(1))
}

func TestSummaryProgressBarFillsWideLinesAndShrinksOnNarrowOnes(t *testing.T) {
	t.Parallel()

	barCells := func(width int) int {
		item := newSummaryItem(summaryMessage(message.TextContent{Text: "streamed-body-text"}))
		item.SetSummaryFolded(true)
		out := ansi.Strip(item.RawRender(width))
		require.Equal(t, 1, countLines(out), "width %d must not wrap: %q", width, out)
		return strings.Count(out, "▰") + strings.Count(out, "▱")
	}

	require.Equal(t, summaryProgressBarWidth, barCells(120))
	require.Equal(t, summaryProgressBarMinWidth, barCells(40))
	mid := barCells(60)
	require.Greater(t, mid, summaryProgressBarMinWidth)
	require.Less(t, mid, summaryProgressBarWidth)
}

func TestSummaryStreamingShowsProgressInsteadOfBody(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(summaryMessage(
		message.ReasoningContent{Thinking: "private reasoning", StartedAt: testStartedAt},
		message.TextContent{Text: "streamed-body-text"},
	))
	item.SetSummaryFolded(true)

	out := renderedSummary(item)
	require.True(t, strings.HasPrefix(out, "── "+styles.ToolPending+" Compacting "),
		"the divider opens with the pending icon, not a spinner: %q", out)
	require.Contains(t, out, "▱")
	require.Contains(t, out, "%")
	require.Contains(t, out, "↓")
	require.NotContains(t, out, "streamed-body-text")
	require.True(t, item.Animating(), "the progress line must keep animating once body text has streamed")
}

func TestSummaryExpandedWhileStreamingShowsBodyBelowProgress(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(summaryMessage(message.TextContent{Text: "streamed-body-text"}))

	out := renderedSummary(item)
	require.Contains(t, out, "Compacting")
	require.Contains(t, out, "streamed-body-text")
	require.Less(t, strings.Index(out, "Compacting"), strings.Index(out, "streamed-body-text"))
}

func TestSummaryFoldedFinishedIsOneLine(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(finishedSummary("finished-body-text"))
	item.SetSummaryFolded(true)

	out := renderedSummary(item)
	require.Contains(t, out, styles.FoldClosedIcon+" "+styles.ToolSuccess+" Context compacted")
	require.Contains(t, out, "tokens")
	require.NotContains(t, out, summaryExpandHint, "the hint is only for the selected summary")
	require.NotContains(t, out, "finished-body-text")
	require.Equal(t, 1, countLines(out))
	require.False(t, item.Animating())
}

func TestSummaryFoldedFocusedShowsHintAfterLabel(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(finishedSummary("finished-body-text"))
	item.SetSummaryFolded(true)
	item.SetFocused(true)

	out := renderedSummary(item)
	require.Contains(t, out, "tokens"+summaryExpandHint+" ─", "%q", out)
	require.Equal(t, 1, countLines(out))
}

// The header is a rule across the transcript.
func TestSummaryHeaderIsADividerFillingTheWidth(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(finishedSummary("finished-body-text"))
	item.SetSummaryFolded(true)

	out := renderedSummary(item)
	require.True(t, strings.HasPrefix(out, "── "+styles.FoldClosedIcon+" "+styles.ToolSuccess+" Context compacted"), "%q", out)
	require.True(t, strings.HasSuffix(out, "───"), "%q", out)
	require.Equal(t, cappedMessageWidth(summaryTestWidth), ansi.StringWidth(out))
}

func TestSummaryDividerDropsTheRuleWhenThereIsNoRoom(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()

	out := ansi.Strip(summaryDivider(&sty, "label", 10))
	require.Equal(t, "── label", out)
}

func TestSummaryExpandedFinishedShowsBodyWithoutHint(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(finishedSummary("finished-body-text"))

	item.SetFocused(true)

	out := renderedSummary(item)
	require.Contains(t, out, styles.FoldOpenIcon+" "+styles.ToolSuccess+" Context compacted")
	require.Contains(t, out, "finished-body-text")
	require.NotContains(t, out, summaryExpandHint)
}

func TestSummaryDoesNotRenderThinking(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(summaryMessage(
		message.ReasoningContent{Thinking: "private reasoning", StartedAt: testStartedAt, FinishedAt: testFinishedAt},
		message.TextContent{Text: "finished-body-text"},
		message.Finish{Reason: message.FinishReasonEndTurn, Time: testFinishTime},
	))

	require.NotContains(t, renderedSummary(item), "private reasoning")
}

func TestSummaryFailureShowsBannerWhetherFoldedOrNot(t *testing.T) {
	t.Parallel()

	for _, folded := range []bool{true, false} {
		item := newSummaryItem(summaryMessage(
			message.TextContent{Text: "partial-body-text"},
			message.Finish{Reason: message.FinishReasonError, Message: "boom", Time: testFinishTime},
		))
		item.SetSummaryFolded(folded)

		out := renderedSummary(item)
		require.Contains(t, out, "ERROR", "folded=%v", folded)
		require.Contains(t, out, "boom", "folded=%v", folded)
		require.NotContains(t, out, "Context compacted", "folded=%v", folded)
	}
}

func TestSummaryToggleExpandedFlipsFold(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(finishedSummary("finished-body-text"))
	item.SetSummaryFolded(true)

	var exp Expandable = item
	require.True(t, exp.ToggleExpanded(), "unfolding must report expanded")
	require.False(t, item.summaryFolded)
	require.Contains(t, renderedSummary(item), "finished-body-text")

	require.False(t, exp.ToggleExpanded(), "folding must report collapsed")
	require.True(t, item.summaryFolded)
	require.NotContains(t, renderedSummary(item), "finished-body-text")
}

func TestSummaryOnlyHeaderLineIsClickable(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(finishedSummary("finished-body-text"))

	require.True(t, item.HandleMouseClick(ansi.MouseLeft, 3, 0))
	require.False(t, item.HandleMouseClick(ansi.MouseLeft, 3, 2))
	require.False(t, item.HandleMouseClick(ansi.MouseRight, 3, 0))
}

func TestSetSummaryFoldedIgnoresOrdinaryMessages(t *testing.T) {
	t.Parallel()
	item := newSummaryItem(finishedAssistantMessage("a1", "ordinary reply"))

	item.SetSummaryFolded(true)

	require.False(t, item.summaryFolded)
	require.Contains(t, renderedSummary(item), "ordinary reply")
}

func extractedSummaryItem(t *testing.T, msg *message.Message, runActive bool) *AssistantMessageItem {
	t.Helper()
	sty := styles.CharmtonePantera()
	items := ExtractMessageItems(&sty, msg, nil, "", runActive)
	require.Len(t, items, 1)
	item, ok := items[0].(*AssistantMessageItem)
	require.True(t, ok)
	return item
}

// A summary still streaming when its run is gone, for example after a crash
// mid-compaction, will never finish. Reloading it must not show a progress
// bar and a timer counting up from the moment it was created.
func TestSummaryWithoutRunIsInterrupted(t *testing.T) {
	t.Parallel()
	msg := summaryMessage(message.TextContent{Text: "partial-body-text"})
	msg.CreatedAt = time.Now().Add(-3 * time.Hour).Unix()
	item := extractedSummaryItem(t, msg, false)
	item.SetSummaryFolded(true)

	out := renderedSummary(item)
	require.Contains(t, out, "Compaction interrupted")
	require.NotContains(t, out, "Compacting")
	require.NotContains(t, out, "▱")
	require.NotContains(t, out, "%")
	require.NotContains(t, out, "partial-body-text")
	require.Equal(t, 1, countLines(out))
	require.False(t, item.Animating(), "nothing is streaming, so nothing may animate")
	require.True(t, item.Finished(), "an interrupted summary is terminal and may be frozen")
}

func TestSummaryInterruptedShowsPartialBodyWhenExpanded(t *testing.T) {
	t.Parallel()
	item := extractedSummaryItem(t, summaryMessage(message.TextContent{Text: "partial-body-text"}), false)

	out := renderedSummary(item)
	require.Contains(t, out, "Compaction interrupted")
	require.Contains(t, out, "partial-body-text")
	require.Less(t, strings.Index(out, "Compaction interrupted"), strings.Index(out, "partial-body-text"))
}

func TestSummaryWithActiveRunKeepsProgress(t *testing.T) {
	t.Parallel()
	item := extractedSummaryItem(t, summaryMessage(message.TextContent{Text: "streamed-body-text"}), true)

	out := renderedSummary(item)
	require.Contains(t, out, "Compacting")
	require.NotContains(t, out, "Compaction interrupted")
	require.True(t, item.Animating())
	require.False(t, item.Finished())
}

// The run being gone says nothing about a summary that has its own outcome.
func TestSummaryThatFinishedIsNotInterruptedWhenRunIsOver(t *testing.T) {
	t.Parallel()

	done := extractedSummaryItem(t, finishedSummary("finished-body-text"), false)
	require.Contains(t, renderedSummary(done), "Context compacted")
	require.NotContains(t, renderedSummary(done), "interrupted")
	require.True(t, done.Finished())

	failed := extractedSummaryItem(t, summaryMessage(
		message.TextContent{Text: "partial-body-text"},
		message.Finish{Reason: message.FinishReasonError, Message: "boom", Time: testFinishTime},
	), false)
	out := renderedSummary(failed)
	require.Contains(t, out, "boom")
	require.NotContains(t, out, "interrupted")
}

// Only a summary can be interrupted this way: an ordinary reply that was
// still streaming keeps the behavior it already had.
func TestOrdinaryUnfinishedReplyIsNotShownAsInterruptedSummary(t *testing.T) {
	t.Parallel()
	msg := &message.Message{
		ID:    "a1",
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "ordinary reply"}},
	}
	item := extractedSummaryItem(t, msg, false)

	require.NotContains(t, ansi.Strip(item.RawRender(summaryTestWidth)), "Compaction interrupted")
}
