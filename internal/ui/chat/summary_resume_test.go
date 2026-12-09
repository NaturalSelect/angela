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

func newUserItem(prompt string) *UserMessageItem {
	sty := styles.CharmtonePantera()
	return NewUserMessageItem(&sty, &message.Message{
		ID:        "u1",
		Role:      message.User,
		CreatedAt: time.Now().Unix(),
		Parts:     []message.ContentPart{message.TextContent{Text: prompt}},
	}, nil).(*UserMessageItem)
}

func newResumeItem() *UserMessageItem {
	return newUserItem(message.WrapInterruptedPrompt("xyzzy"))
}

func renderedUser(item *UserMessageItem) string {
	return ansi.Strip(item.Render(summaryTestWidth))
}

const resumeWrapperText = "The previous session was interrupted"

// The folded prompt is not something the user typed, so it must not wear the
// user band: no prompt glyph, no timestamp, no padding rows.
func TestResumePromptFoldedIsOneSubtitleLineWithTheRequest(t *testing.T) {
	t.Parallel()
	item := newResumeItem()
	item.SetSummaryFolded(true)

	out := renderedUser(item)
	require.Equal(t, 1, countLines(out), "%q", out)
	require.Contains(t, out, resumeHeaderText+"xyzzy")
	require.NotContains(t, out, resumeWrapperText)
	require.NotContains(t, out, userPromptGlyph)
}

func TestResumePromptFoldedFlattensAndTruncatesTheRequest(t *testing.T) {
	t.Parallel()
	item := newUserItem(message.WrapInterruptedPrompt("first line\nsecond line " + strings.Repeat("x", 200)))
	item.SetSummaryFolded(true)

	out := renderedUser(item)
	require.Equal(t, 1, countLines(out), "%q", out)
	require.Contains(t, out, "first line second line")
	require.LessOrEqual(t, ansi.StringWidth(out), summaryTestWidth)
}

func TestResumePromptExpandedShowsWholePrompt(t *testing.T) {
	t.Parallel()
	item := newResumeItem()

	out := renderedUser(item)
	require.Contains(t, out, resumeWrapperText)
	require.Contains(t, out, "xyzzy")
	require.Contains(t, out, userPromptGlyph)
	require.NotContains(t, out, resumeHeaderText)
}

func TestResumePromptRenderFollowsFoldAfterCaching(t *testing.T) {
	t.Parallel()
	item := newResumeItem()

	require.Contains(t, renderedUser(item), resumeWrapperText)
	item.SetSummaryFolded(true)
	require.NotContains(t, renderedUser(item), resumeWrapperText)
	item.SetSummaryFolded(false)
	require.Contains(t, renderedUser(item), resumeWrapperText)
}

func TestResumePromptToggleAndClick(t *testing.T) {
	t.Parallel()
	item := newResumeItem()
	item.SetSummaryFolded(true)

	require.True(t, item.HandleMouseClick(ansi.MouseLeft, 3, 1))
	require.False(t, item.HandleMouseClick(ansi.MouseRight, 3, 1))

	var exp Expandable = item
	require.True(t, exp.ToggleExpanded(), "unfolding must report expanded")
	require.False(t, item.summaryFolded)
	require.False(t, exp.ToggleExpanded(), "folding must report collapsed")
	require.True(t, item.summaryFolded)
}

func TestSetSummaryFoldedBumpsResumePromptVersion(t *testing.T) {
	t.Parallel()
	item := newResumeItem()
	before := item.Version()

	item.SetSummaryFolded(true)
	require.NotEqual(t, before, item.Version())

	before = item.Version()
	item.SetSummaryFolded(true)
	require.Equal(t, before, item.Version(), "no change must not invalidate caches")
}

func TestTypedUserPromptIgnoresSummaryFold(t *testing.T) {
	t.Parallel()
	item := newUserItem("xyzzy")

	item.SetSummaryFolded(true)

	require.False(t, item.summaryFolded)
	require.Contains(t, renderedUser(item), "xyzzy")
	require.True(t, item.ToggleExpanded(), "a typed prompt reports expanded so the list does not scroll")
	require.False(t, item.HandleMouseClick(ansi.MouseLeft, 3, 1))
}
