package chat

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

func TestPendingSideQuestionItemShowsQuestionNotAnswer(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewPendingSideQuestionItem(&sty, "what does this function do?")

	rendered := ansi.Strip(item.Render(80))
	require.Contains(t, rendered, "what does this function do?")
	require.False(t, item.Finished(), "freshly created item should be pending")
}

func TestSideQuestionItemWrapsLongQuestion(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	question := strings.Repeat("这是一个很长的问题", 8)
	item := NewPendingSideQuestionItem(&sty, question)
	item.Complete(message.SideExchange{Question: message.BilingualText{Working: question}, Answer: message.BilingualText{Working: "ok"}})

	rendered := ansi.Strip(item.Render(60))
	for _, line := range strings.Split(rendered, "\n") {
		require.LessOrEqual(t, ansi.StringWidth(line), 60)
	}
	require.Equal(t, 8, strings.Count(rendered, "这"), "the whole question must stay visible")
}

func TestSideQuestionItemCompleteRendersMarkdownAnswer(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewPendingSideQuestionItem(&sty, "why?")
	item.Complete(message.SideExchange{Question: message.BilingualText{Working: "why?", Communication: "为什么？"}, Answer: message.BilingualText{Working: "**bold** answer", Communication: "回答"}})

	rendered := ansi.Strip(item.Render(80))
	require.Contains(t, rendered, "bold")
	item.SetShowTranslation(true)
	rendered = ansi.Strip(item.Render(80))
	require.Contains(t, rendered, "为什么？")
	require.Contains(t, rendered, "回答")
	require.NotContains(t, rendered, "bold")
	item.SetShowTranslation(false)
	require.Contains(t, ansi.Strip(item.Render(80)), "bold")
	require.True(t, item.Finished())
}

func TestSideQuestionItemFailRendersError(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewPendingSideQuestionItem(&sty, "why?")
	item.Fail(errors.New("boom"))

	rendered := ansi.Strip(item.Render(80))
	require.Contains(t, rendered, "boom")
	require.True(t, item.Finished())
}

func TestSideQuestionItemHandleKeyEventCopiesToClipboard(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	item := NewPendingSideQuestionItem(&sty, "why?")
	item.Complete(message.SideExchange{Question: message.BilingualText{Working: "why?"}, Answer: message.BilingualText{Working: "because"}})

	handled, cmd := item.HandleKeyEvent(tea.KeyPressMsg{Code: 'c', Text: "c"})
	require.True(t, handled)
	require.NotNil(t, cmd)
}
