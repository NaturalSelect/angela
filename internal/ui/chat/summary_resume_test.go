package chat

import (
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

func TestResumePromptFoldedIsOneLineWithHint(t *testing.T) {
	t.Parallel()
	item := newResumeItem()
	item.SetSummaryFolded(true)

	out := renderedUser(item)
	require.Contains(t, out, resumeHeaderText)
	require.Contains(t, out, "[click or space to expand]")
	require.NotContains(t, out, "The previous session was interrupted")
	require.NotContains(t, out, "xyzzy")
}

func TestResumePromptExpandedShowsWholePrompt(t *testing.T) {
	t.Parallel()
	item := newResumeItem()

	out := renderedUser(item)
	require.Contains(t, out, "The previous session was interrupted")
	require.Contains(t, out, "xyzzy")
	require.NotContains(t, out, resumeHeaderText)
}

func TestResumePromptRenderFollowsFoldAfterCaching(t *testing.T) {
	t.Parallel()
	item := newResumeItem()

	require.Contains(t, renderedUser(item), "xyzzy")
	item.SetSummaryFolded(true)
	require.NotContains(t, renderedUser(item), "xyzzy")
	item.SetSummaryFolded(false)
	require.Contains(t, renderedUser(item), "xyzzy")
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
