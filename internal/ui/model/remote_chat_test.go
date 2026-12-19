package model

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

func TestRemoteChatViewport(t *testing.T) {
	t.Parallel()

	var c remoteChatCache
	m := NewChat(nil, "")
	m.SetSize(80, 4)
	require.Empty(t, c.viewport(nil, true))
	require.Equal(t, remote.Viewport{Follow: true}, c.viewport(m, true))

	var renders int
	row := func(id string) chat.MessageItem {
		return renderTrackingItem{id: id, lines: 2, renders: &renders}
	}
	m.SetMessages(row("a"), row("b"), row("c"), row("d"))
	m.list.SetSelected(3)
	before := renders
	first := c.viewport(m, true)
	require.Equal(t, []string{"c", "d"}, first.IDs)
	require.Equal(t, 1, first.Offset)
	require.Equal(t, "d", first.Selected)
	require.True(t, first.Follow)
	require.Len(t, first.Items, 2)
	require.Equal(t, before, renders)

	m.ScrollBy(-1)
	v := c.viewport(m, false)
	require.Equal(t, first.IDs, v.IDs)
	require.Zero(t, v.Offset)
	require.False(t, v.Follow)
	require.Empty(t, v.Items)

	m.ScrollToIndex(1)
	v = c.viewport(m, false)
	require.Equal(t, []string{"b", "c"}, v.IDs)
	require.Len(t, v.Items, 1)
	require.Equal(t, "b", v.Items[0].ID)
	m.ScrollToBottom()
	v = c.viewport(m, false)
	require.Len(t, v.Items, 1)
	require.Equal(t, "d", v.Items[0].ID)
	require.Len(t, c.viewport(m, true).Items, 2)
	require.Empty(t, c.viewport(nil, false))
	require.Len(t, c.viewport(m, false).Items, 2)
}

func TestRemoteChatChanges(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	m := NewChat(nil, "")
	m.SetSize(80, 40)
	tool := chat.NewToolMessageItem(&sty, "a", message.ToolCall{ID: "call", Name: "Read"}, nil, false, "")
	m.SetMessages(tool)
	m.SetQueued(chat.NewQueuedMessageItem(&sty, "one", nil, 0))
	var c remoteChatCache
	first := c.viewport(m, false)
	require.Equal(t, []string{"call", "queued-0"}, first.IDs)
	require.Len(t, first.Items, 2)
	require.Empty(t, c.viewport(m, false).Items)
	tool.(chat.Animatable).AdvanceFrame()
	c.advanceFrame()
	require.Empty(t, c.viewport(m, false).Items)
	tool.SetResult(&message.ToolResult{Content: "done"})
	v := c.viewport(m, false)
	require.Len(t, v.Items, 1)
	require.Empty(t, v.Items[0].Text)
	require.Equal(t, "success", v.Items[0].Status)
	require.Equal(t, tool.Version(), v.Items[0].Version)
	require.Empty(t, first.Items[0].Text)

	m.SetQueued(chat.NewQueuedMessageItem(&sty, "two", nil, 0))
	v = c.viewport(m, false)
	require.Equal(t, first.IDs, v.IDs)
	require.Len(t, v.Items, 1)
	require.Equal(t, "two", v.Items[0].Text)
	require.Equal(t, "one", first.Items[1].Text)
}

func TestRemoteChatDoesNotRender(t *testing.T) {
	t.Parallel()

	var c remoteChatCache
	var renders int
	m := NewChat(nil, "")
	m.SetSize(80, 10)
	m.ClearMessages()
	m.AppendMessages(renderTrackingItem{id: "cold", lines: 20, renders: &renders})
	m.list.RegisterRenderCallback(func(_, _ int, item list.Item) list.Item {
		t.Fatal("projection ran a render callback")
		return item
	})
	require.Equal(t, []string{"cold"}, c.viewport(m, true).IDs)
	require.Zero(t, renders)
}

func TestRemoteChatViewportBudget(t *testing.T) {
	t.Parallel()

	sty := styles.CharmtonePantera()
	m := NewChat(nil, "")
	m.SetSize(80, 150)
	items := make([]chat.MessageItem, 16)
	msgs := make([]message.Message, len(items))
	for i := range items {
		msgs[i] = message.Message{ID: string(rune('a' + i)), Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "short"}}}
		items[i] = chat.NewUserMessageItem(&sty, &msgs[i], nil)
	}
	m.SetMessages(items...)
	for i := range msgs {
		msgs[i].Parts[0] = message.TextContent{Text: strings.Repeat("large", 4500)}
	}
	var c remoteChatCache
	v := c.viewport(m, true)
	require.Equal(t, len(items), len(v.Items))
	var total int
	for _, item := range v.Items {
		require.NotEmpty(t, item.Text)
		total += len(item.Text)
	}
	require.Equal(t, 256<<10, total)
	require.Empty(t, c.viewport(m, false).Items)
}
