package completions

import (
	"context"
	"errors"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/stretchr/testify/require"
)

func threeFileCompletions(t *testing.T) *Completions {
	t.Helper()

	c := newTestCompletions()
	c.SetItems([]FileCompletionValue{{Path: "a.go"}, {Path: "b.go"}, {Path: "c.go"}}, nil)
	return c
}

func TestRemotePanelFollowsReversedWindow(t *testing.T) {
	t.Parallel()
	c := newTestCompletions()
	files := make([]FileCompletionValue, maxHeight*2)
	for i := range files {
		files[i].Path = strconv.Itoa(i) + ".go"
	}
	files[0].Path = "\x1b[31mred\x1b[0m\u202e\n" + strings.Repeat("界", 512)
	c.SetItems(files, nil)
	first := c.RemotePanel()
	require.Len(t, first.Options, maxHeight)
	require.Equal(t, maxHeight-1, first.Selected)
	label := first.Options[first.Selected].Label
	require.True(t, strings.HasPrefix(label, "red界"))
	require.True(t, utf8.ValidString(label))
	require.LessOrEqual(t, len(label), 512)
	for range maxHeight {
		c.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	}
	scrolled := c.RemotePanel()
	require.Len(t, scrolled.Options, maxHeight)
	require.Equal(t, first.Options[0].ID, scrolled.Options[1].ID)
	require.Equal(t, 0, scrolled.Selected)
	require.True(t, scrolled.Options[0].Selected)
	msg, _ := c.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Equal(t, scrolled.Options[0].Label, msg.(SelectionMsg[FileCompletionValue]).Value.Path)
}

func TestUpdate_NotOpenReturnsFalse(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	msg, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	require.False(t, handled)
	require.Nil(t, msg)
}

// The completions list renders in reverse (SetReverse(true)), which
// inverts SelectNext/SelectPrev: "up" moves to a higher index and
// "down" moves to a lower one, wrapping at the index-0/highest-index
// boundary instead of the usual first/last.

func TestUpdate_DownWrapsToHighestIndex(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	require.Equal(t, 0, c.list.Selected())

	msg, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	require.True(t, handled)
	require.Nil(t, msg)
	require.Equal(t, 2, c.list.Selected(), "index 0 has no lower index to move down to, so it wraps to the highest")
}

func TestUpdate_UpMovesToHigherIndex(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	_, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	require.True(t, handled)
	require.Equal(t, 1, c.list.Selected())
}

func TestUpdate_UpWrapsFromHighestIndex(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	_, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyDown}) // wraps 0 -> 2
	require.True(t, handled)
	require.Equal(t, 2, c.list.Selected())

	_, handled = c.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	require.True(t, handled)
	require.Equal(t, 0, c.list.Selected(), "already at the highest index, up wraps back to 0")
}

func TestUpdate_SelectCommitsAndCloses(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	msg, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, handled)
	sel, ok := msg.(SelectionMsg[FileCompletionValue])
	require.True(t, ok, "expected a file selection, got %T", msg)
	require.Equal(t, "a.go", sel.Value.Path)
	require.False(t, sel.KeepOpen)
	require.False(t, c.IsOpen(), "a committed selection closes the popup")
}

func TestUpdate_UpInsertKeepsOpen(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	msg, handled := c.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	require.True(t, handled)
	sel, ok := msg.(SelectionMsg[FileCompletionValue])
	require.True(t, ok)
	require.True(t, sel.KeepOpen)
	require.True(t, c.IsOpen(), "insert selections keep the popup open")
	require.Equal(t, "b.go", sel.Value.Path, "ctrl+p moves to the next higher index before inserting")
}

func TestUpdate_DownInsertKeepsOpen(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	msg, handled := c.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	require.True(t, handled)
	sel, ok := msg.(SelectionMsg[FileCompletionValue])
	require.True(t, ok)
	require.True(t, sel.KeepOpen)
	require.Equal(t, "c.go", sel.Value.Path, "ctrl+n wraps from index 0 to the highest index before inserting")
}

func TestUpdate_CancelClosesAndEmitsClosedMsg(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	msg, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	require.True(t, handled)
	require.Equal(t, ClosedMsg{}, msg)
	require.False(t, c.IsOpen())
}

func TestUpdate_UnmatchedKeyReturnsFalse(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	msg, handled := c.Update(tea.KeyPressMsg{Code: 'z', Text: "z"})
	require.False(t, handled)
	require.Nil(t, msg)
}

func TestUpdate_SelectWithNoItemsReturnsNilMsg(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	c.SetItems(nil, nil)
	msg, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, handled)
	require.Nil(t, msg)
}

func TestUpdate_NavigationWithNoItemsIsNoop(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	c.SetItems(nil, nil)

	_, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	require.True(t, handled)
	_, handled = c.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	require.True(t, handled)
}

func TestUpdate_SelectResourceEmitsResourceSelection(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	c.SetItems(nil, []ResourceCompletionValue{{MCPName: "srv", Title: "doc", URI: "file:///x"}})

	msg, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, handled)
	sel, ok := msg.(SelectionMsg[ResourceCompletionValue])
	require.True(t, ok, "expected a resource selection, got %T", msg)
	require.Equal(t, "srv", sel.Value.MCPName)
}

// TestUpdate_SelectUnknownValueTypeReturnsNil exercises selectCurrent's
// default case directly: SetItems/SetAgents only ever produce the three
// known value types, so an unrecognized value has to be injected by hand.
func TestUpdate_SelectUnknownValueTypeReturnsNil(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	item := NewCompletionItem("weird", 42, lipgloss.NewStyle(), lipgloss.NewStyle(), lipgloss.NewStyle())
	c.open = true
	c.allItems = []list.FilterableItem{item}
	c.filtered = []list.FilterableItem{item}
	c.list.SetItems(c.filtered...)
	c.list.SelectFirst()

	msg, handled := c.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, handled)
	require.Nil(t, msg)
}

func TestClose(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	require.True(t, c.IsOpen())
	c.Close()
	require.False(t, c.IsOpen())
}

func TestHasItems(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	require.False(t, c.HasItems())

	c.SetItems([]FileCompletionValue{{Path: "a.go"}}, nil)
	require.True(t, c.HasItems())
}

func TestSize(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	w, h := c.Size()
	require.Equal(t, c.width, w)
	require.Equal(t, 3, h, "3 visible items, well under maxHeight")
}

func TestKeyMapAccessor(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	require.Equal(t, DefaultKeyMap(), c.KeyMap())
}

func TestSetStyles(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	normal := lipgloss.NewStyle().Bold(true)
	focused := lipgloss.NewStyle().Italic(true)
	match := lipgloss.NewStyle().Underline(true)

	c.SetStyles(normal, focused, match)
	require.Equal(t, normal, c.normalStyle)
	require.Equal(t, focused, c.focusedStyle)
	require.Equal(t, match, c.matchStyle)
}

func TestRender_ClosedReturnsEmpty(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	c.Close()
	require.Empty(t, c.Render())
}

func TestRender_NoItemsReturnsEmpty(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	c.SetItems(nil, nil)
	require.Empty(t, c.Render())
}

func TestRender_WithItemsProducesOutput(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	require.NotEmpty(t, c.Render())
}

func TestSetItems_IncludesResources(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	c.SetItems(
		[]FileCompletionValue{{Path: "a.go"}},
		[]ResourceCompletionValue{{MCPName: "srv", Title: "doc", URI: "file:///x"}},
	)
	require.Len(t, c.filtered, 2)

	var texts []string
	for _, it := range c.filtered {
		texts = append(texts, it.(*CompletionItem).Text())
	}
	require.Contains(t, texts, "a.go")
	require.Contains(t, texts, "srv/doc")
}

func TestSetItems_ResourceFallsBackToURIWhenTitleEmpty(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	c.SetItems(nil, []ResourceCompletionValue{{MCPName: "srv", URI: "file:///x"}})
	require.Equal(t, "srv/file:///x", c.filtered[0].(*CompletionItem).Text())
}

func TestFilter_NoOpWhenClosed(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	c.Filter("anything")
	require.Empty(t, c.Query())
}

func TestFilter_NoOpWhenQueryUnchanged(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	c.Filter("a")
	first := c.filtered
	c.Filter("a")
	require.Equal(t, first, c.filtered)
}

func TestFilter_EmptyQueryResetsToAllItems(t *testing.T) {
	t.Parallel()

	c := threeFileCompletions(t)
	c.Filter("a")
	require.Less(t, len(c.filtered), 3)

	c.Filter("")
	require.Len(t, c.filtered, 3)
}

func TestNamePriorityTier_EmptyQueryIsFallback(t *testing.T) {
	t.Parallel()

	require.Equal(t, tierFallback, namePriorityTier("internal/ui/chat/user.go", ""))
}

func TestOpen_FileErrorKeepsMCPWithoutHostFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("host-only.txt", nil, 0o600))
	c := newTestCompletions()
	c.listFiles = func(context.Context, int, int) ([]string, error) {
		return []string{"partial.txt"}, errors.New("worker unavailable")
	}
	c.listResources = func() iter.Seq2[string, []*mcp.Resource] {
		return maps.All(map[string][]*mcp.Resource{"docs": {{Name: "guide", URI: "file:///guide"}}})
	}

	loaded := c.Open(1, 10)().(CompletionItemsLoadedMsg)
	require.Empty(t, loaded.Files)
	c.SetLoadedItems(loaded)
	require.Len(t, c.RemotePanel().Options, 1)
	require.Equal(t, "docs/guide", c.RemotePanel().Options[0].Label)
}

func TestLoadMCPResourcesEmpty(t *testing.T) {
	t.Parallel()

	require.Empty(t, loadMCPResources(emptyResources()))
}

func TestOpen(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	var depth, limit int
	c.listFiles = func(_ context.Context, d, n int) ([]string, error) {
		depth, limit = d, n
		return []string{filepath.FromSlash("./src/b.txt"), filepath.FromSlash("./src/"), filepath.FromSlash("./a.txt")}, nil
	}
	cmd := c.Open(2, 10)
	require.Zero(t, limit)
	loaded := cmd().(CompletionItemsLoadedMsg)
	require.Equal(t, 2, depth)
	require.Equal(t, 10, limit)
	require.Equal(t, []FileCompletionValue{
		{Path: "a.txt"}, {Path: filepath.FromSlash("src/")}, {Path: filepath.Join("src", "b.txt")},
	}, loaded.Files)
	require.Empty(t, loaded.Resources)
}

func TestSetLoadedItemsRejectsPreviousPopup(t *testing.T) {
	t.Parallel()

	c := newTestCompletions()
	old := c.Open(1, 10)
	c.Close()
	current := c.Open(1, 10)
	c.Filter("new")
	stale := old().(CompletionItemsLoadedMsg)
	stale.Files = []FileCompletionValue{{Path: "old.go"}}
	c.SetLoadedItems(stale)
	require.True(t, c.loading)
	loaded := current().(CompletionItemsLoadedMsg)
	loaded.Files = []FileCompletionValue{{Path: "new.go"}, {Path: "other.go"}}
	c.SetLoadedItems(loaded)
	c.SetLoadedItems(stale)
	require.Equal(t, "new", c.Query())
	require.Len(t, c.RemotePanel().Options, 1)
	require.Equal(t, "new.go", c.RemotePanel().Options[0].Label)
}
