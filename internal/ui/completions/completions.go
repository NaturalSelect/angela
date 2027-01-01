package completions

import (
	"cmp"
	"context"
	"iter"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/ordered"
)

const (
	minHeight = 1
	maxHeight = 10
	minWidth  = 10
	maxWidth  = 100

	tierExactName = iota
	tierPrefixName
	tierPathSegment
	tierFallback
)

// SelectionMsg is sent when a completion is selected.
type SelectionMsg[T any] struct {
	Value    T
	KeepOpen bool // If true, insert without closing.
}

// ClosedMsg is sent when the completions are closed.
type ClosedMsg struct{}

// CompletionItemsLoadedMsg is sent when files have been loaded for completions.
type CompletionItemsLoadedMsg struct {
	Generation uint64
	Files      []FileCompletionValue
	Resources  []ResourceCompletionValue
}

// completionKind tells the popup what its current items are, which is
// what decides how they sort. Paths get the basename/extension tiers
// below; anything else keeps plain fuzzy relevance order.
type completionKind int

const (
	kindFile completionKind = iota
	kindAgent
	kindSkill
)

// Completions represents the completions popup component.
type Completions struct {
	// Popup dimensions
	width  int
	height int

	// State
	open    bool
	loading bool
	query   string
	kind    completionKind

	// Key bindings
	keyMap KeyMap

	// List component
	list *list.FilterableList

	// Styling
	normalStyle  lipgloss.Style
	focusedStyle lipgloss.Style
	matchStyle   lipgloss.Style

	listFiles     func(context.Context, int, int) ([]string, error)
	listResources func() iter.Seq2[string, []*mcp.Resource]

	allItems []list.FilterableItem
	filtered []list.FilterableItem

	generation    uint64
	filterVersion uint64
}

type namePriorityRule struct {
	tier  int
	match func(pathLower, baseLower, stemLower, queryLower string) bool
}

var namePriorityRules = []namePriorityRule{
	{
		tier: tierExactName,
		match: func(_ string, baseLower, stemLower, queryLower string) bool {
			return baseLower == queryLower || stemLower == queryLower
		},
	},
	{
		tier: tierPrefixName,
		match: func(_ string, baseLower, _ string, queryLower string) bool {
			return strings.HasPrefix(baseLower, queryLower)
		},
	},
	{
		tier: tierPathSegment,
		match: func(pathLower, _ string, _ string, queryLower string) bool {
			return hasPathSegment(pathLower, queryLower)
		},
	},
}

// New creates a new completions component.
func New(
	normalStyle, focusedStyle, matchStyle lipgloss.Style,
	listFiles func(context.Context, int, int) ([]string, error),
	listResources func() iter.Seq2[string, []*mcp.Resource],
) *Completions {
	l := list.NewFilterableList()
	l.SetGap(0)
	l.SetReverse(true)

	return &Completions{
		listFiles:     listFiles,
		listResources: listResources,
		keyMap:        DefaultKeyMap(),
		list:          l,
		normalStyle:   normalStyle,
		focusedStyle:  focusedStyle,
		matchStyle:    matchStyle,
	}
}

// SetStyles updates the styles used when rendering completion items.
// Existing items are not restyled; subsequent SetItems calls pick up the
// new styles.
func (c *Completions) SetStyles(normalStyle, focusedStyle, matchStyle lipgloss.Style) {
	c.normalStyle = normalStyle
	c.focusedStyle = focusedStyle
	c.matchStyle = matchStyle
}

// IsOpen returns whether the completions popup is open.
func (c *Completions) IsOpen() bool {
	return c.open
}

// Query returns the current filter query.
func (c *Completions) Query() string {
	return c.query
}

// Size returns the visible size of the popup.
func (c *Completions) Size() (width, height int) {
	visible := len(c.filtered)
	return c.width, min(visible, c.height)
}

// KeyMap returns the key bindings.
func (c *Completions) KeyMap() KeyMap {
	return c.keyMap
}

// Open opens the completions with file items from the filesystem.
func (c *Completions) Open(depth, limit int) tea.Cmd {
	// NOTE: Claim Enter and Esc before any file rows arrive.
	c.generation++
	generation := c.generation
	c.setItems(nil, kindFile)
	c.loading = true
	return func() tea.Msg {
		msg := CompletionItemsLoadedMsg{Generation: generation}
		var wg sync.WaitGroup
		wg.Go(func() {
			msg.Files = c.loadFiles(depth, limit)
		})
		wg.Go(func() {
			msg.Resources = loadMCPResources(c.listResources())
		})
		wg.Wait()
		return msg
	}
}

// SetItems sets the files and MCP resources and rebuilds the merged list.
func (c *Completions) SetItems(files []FileCompletionValue, resources []ResourceCompletionValue) {
	items := make([]list.FilterableItem, 0, len(files)+len(resources))

	// Add files first.
	for _, file := range files {
		item := NewCompletionItem(
			file.Path,
			file,
			c.normalStyle,
			c.focusedStyle,
			c.matchStyle,
		)
		items = append(items, item)
	}

	// Add MCP resources.
	for _, resource := range resources {
		item := NewCompletionItem(
			resource.MCPName+"/"+cmp.Or(resource.Title, resource.URI),
			resource,
			c.normalStyle,
			c.focusedStyle,
			c.matchStyle,
		)
		items = append(items, item)
	}

	// NOTE: The query can change while files are loading.
	var query string
	if c.loading {
		query = c.query
	}
	c.setItems(items, kindFile)
	c.Filter(query)
}

// SetAgents sets the mentionable agents and rebuilds the list. Unlike
// SetItems this needs no loading step: the agents come from config that
// is already in memory.
func (c *Completions) SetAgents(agents []AgentCompletionValue) {
	items := make([]list.FilterableItem, 0, len(agents))
	for _, agent := range agents {
		item := NewCompletionItem(
			agent.ID,
			agent,
			c.normalStyle,
			c.focusedStyle,
			c.matchStyle,
		)
		items = append(items, item)
	}

	c.setItems(items, kindAgent)
}

// SetSkills sets the mentionable skills and rebuilds the list. Like
// SetAgents, the catalog is already loaded in memory, so there is no
// separate loading step. The display text is the skill name only —
// the description rides along on the value for later use, but stays
// out of Filter() so its words cannot outrank a name match.
func (c *Completions) SetSkills(skills []SkillCompletionValue) {
	items := make([]list.FilterableItem, 0, len(skills))
	for _, skill := range skills {
		item := NewCompletionItem(
			skill.Name,
			skill,
			c.normalStyle,
			c.focusedStyle,
			c.matchStyle,
		)
		items = append(items, item)
	}

	c.setItems(items, kindSkill)
}

func (c *Completions) setItems(items []list.FilterableItem, kind completionKind) {
	if kind != kindFile {
		c.generation++
	}
	c.open = true
	c.loading = false
	c.query = ""
	c.kind = kind
	c.allItems = items
	c.filtered = append([]list.FilterableItem(nil), items...)
	c.list.SetItems(c.filtered...)
	c.list.SetFilter("")
	c.list.Focus()

	c.width = maxWidth
	c.height = ordered.Clamp(len(items), int(minHeight), int(maxHeight))
	c.list.SetSize(c.width, c.height)
	c.list.SelectFirst()
	c.list.ScrollToSelected()

	c.updateSize()
}

// Close closes the completions popup.
func (c *Completions) Close() {
	c.open = false
	c.loading = false
}

func (c *Completions) SetLoadedItems(msg CompletionItemsLoadedMsg) {
	if c.loading && msg.Generation == c.generation {
		c.SetItems(msg.Files, msg.Resources)
	}
}

// Filter filters the completions with the given query.
func (c *Completions) Filter(query string) {
	if !c.open {
		return
	}

	if query == c.query {
		return
	}

	c.query = query
	c.filterVersion++
	c.applyFilter(query)

	c.updateSize()
}

func (c *Completions) applyFilter(query string) {
	if query == "" {
		c.filtered = append([]list.FilterableItem(nil), c.allItems...)
		c.list.SetItems(c.filtered...)
		return
	}

	c.list.SetItems(c.allItems...)
	c.list.SetFilter(query)
	raw := c.list.FilteredItems()
	filtered := make([]list.FilterableItem, 0, len(raw))
	for _, item := range raw {
		filterable, ok := item.(list.FilterableItem)
		if !ok {
			continue
		}
		filtered = append(filtered, filterable)
	}

	// The tiers below read a path: basename, extension stem, slash-separated
	// segments. An agent id has none of those, so it keeps the fuzzy
	// relevance order the list already produced.
	if c.kind == kindFile {
		queryLower := strings.ToLower(strings.TrimSpace(query))
		slices.SortStableFunc(filtered, func(a, b list.FilterableItem) int {
			return namePriorityTier(a.Filter(), queryLower) - namePriorityTier(b.Filter(), queryLower)
		})
	}
	c.filtered = filtered
	c.list.SetItems(c.filtered...)
}

func namePriorityTier(path, queryLower string) int {
	if queryLower == "" {
		return tierFallback
	}

	pathLower := strings.ToLower(path)
	baseLower := strings.ToLower(filepath.Base(strings.ReplaceAll(path, `\`, `/`)))
	stemLower := strings.TrimSuffix(baseLower, filepath.Ext(baseLower))
	for _, rule := range namePriorityRules {
		if rule.match(pathLower, baseLower, stemLower, queryLower) {
			return rule.tier
		}
	}
	return tierFallback
}

func hasPathSegment(pathLower, queryLower string) bool {
	return slices.Contains(strings.FieldsFunc(pathLower, func(r rune) bool {
		return r == '/' || r == '\\'
	}), queryLower)
}

func (c *Completions) updateSize() {
	items := c.filtered
	start, end := c.list.VisibleItemIndices()
	width := 0
	for i := start; i <= end; i++ {
		item := c.list.ItemAt(i)
		if item == nil {
			continue
		}
		s := item.(interface{ Text() string }).Text()
		width = max(width, ansi.StringWidth(s))
	}
	c.width = ordered.Clamp(width+2, int(minWidth), int(maxWidth))
	c.height = ordered.Clamp(len(items), int(minHeight), int(maxHeight))
	c.list.SetSize(c.width, c.height)
	c.list.SelectFirst()
	c.list.ScrollToSelected()
}

// HasItems returns whether there are visible items.
func (c *Completions) HasItems() bool {
	return len(c.filtered) > 0
}

// NOTE: Only share display labels, not the values behind them.
func (c *Completions) RemotePanel() remote.Panel {
	p := remote.Panel{ID: "completions", RequestID: "completions:" + strconv.FormatUint(c.generation, 10), Selected: -1}
	switch c.kind {
	case kindAgent:
		p.Title = "Agents"
	case kindSkill:
		p.Title = "Skills"
	case kindFile:
		p.Title = "Files and resources"
	}
	if c.loading {
		p.Text = "Loading… Esc to dismiss."
		return p
	}
	if !c.open || !c.HasItems() {
		p.Text = "No matches. Esc to dismiss."
		return p
	}

	// NOTE: Reverse the rows so Up moves toward the top in both clients.
	start := max(0, c.list.OffsetIndex())
	end := min(len(c.filtered), start+maxHeight)
	selected := c.list.Selected()
	p.Text = "Enter to insert · Esc to dismiss"
	p.Options = make([]remote.Option, 0, end-start)
	for i := end - 1; i >= start; i-- {
		if i == selected {
			p.Selected = len(p.Options)
		}
		p.Options = append(p.Options, remote.Option{
			ID: strconv.FormatUint(c.filterVersion, 10) + ":" + strconv.Itoa(i), Label: remoteLabel(c.filtered[i].Filter()), Selected: i == selected,
		})
	}
	return p
}

func remoteLabel(label string) string {
	const limit = 512
	label = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, ansi.Strip(label))
	if len(label) > limit {
		return strings.ToValidUTF8(label[:limit-len("…")], "") + "…"
	}
	return cmp.Or(label, "…")
}

// Update handles key events for the completions.
func (c *Completions) Update(msg tea.KeyPressMsg) (tea.Msg, bool) {
	if !c.open {
		return nil, false
	}

	switch {
	case key.Matches(msg, c.keyMap.Up):
		c.selectPrev()
		return nil, true

	case key.Matches(msg, c.keyMap.Down):
		c.selectNext()
		return nil, true

	case key.Matches(msg, c.keyMap.UpInsert):
		c.selectPrev()
		return c.selectCurrent(true), true

	case key.Matches(msg, c.keyMap.DownInsert):
		c.selectNext()
		return c.selectCurrent(true), true

	case key.Matches(msg, c.keyMap.Select):
		return c.selectCurrent(false), true

	case key.Matches(msg, c.keyMap.Cancel):
		c.Close()
		return ClosedMsg{}, true
	}

	return nil, false
}

// selectPrev selects the previous item with circular navigation.
func (c *Completions) selectPrev() {
	items := c.filtered
	if len(items) == 0 {
		return
	}
	if !c.list.SelectPrev() {
		c.list.WrapToEnd()
	}
	c.list.ScrollToSelected()
}

// selectNext selects the next item with circular navigation.
func (c *Completions) selectNext() {
	items := c.filtered
	if len(items) == 0 {
		return
	}
	if !c.list.SelectNext() {
		c.list.WrapToStart()
	}
	c.list.ScrollToSelected()
}

// selectCurrent returns a command with the currently selected item.
func (c *Completions) selectCurrent(keepOpen bool) tea.Msg {
	items := c.filtered
	if len(items) == 0 {
		return nil
	}

	selected := c.list.Selected()
	if selected < 0 || selected >= len(items) {
		return nil
	}

	item, ok := items[selected].(*CompletionItem)
	if !ok {
		return nil
	}

	if !keepOpen {
		c.open = false
	}

	switch item := item.Value().(type) {
	case ResourceCompletionValue:
		return SelectionMsg[ResourceCompletionValue]{
			Value:    item,
			KeepOpen: keepOpen,
		}
	case FileCompletionValue:
		return SelectionMsg[FileCompletionValue]{
			Value:    item,
			KeepOpen: keepOpen,
		}
	case AgentCompletionValue:
		return SelectionMsg[AgentCompletionValue]{
			Value:    item,
			KeepOpen: keepOpen,
		}
	case SkillCompletionValue:
		return SelectionMsg[SkillCompletionValue]{
			Value:    item,
			KeepOpen: keepOpen,
		}
	default:
		return nil
	}
}

// SelectAt selects the item at viewport-relative row y — the same
// coordinate space list.List.ItemIndexAtPosition expects, which walks
// items in un-reversed (insertion) order regardless of how Render()
// displays them — and returns what Enter would have returned for that
// item. This lets a mouse click on the popup share the exact insert
// path keyboard selection uses. The caller is responsible for flipping
// a reversed-list screen row into this coordinate space first.
func (c *Completions) SelectAt(y int) tea.Msg {
	idx, _ := c.list.ItemIndexAtPosition(0, y)
	if idx < 0 {
		return nil
	}
	c.list.SetSelected(idx)
	return c.selectCurrent(false)
}

// Render renders the completions popup.
func (c *Completions) Render() string {
	if !c.open {
		return ""
	}

	items := c.filtered
	if len(items) == 0 {
		return ""
	}

	return c.list.List.Render()
}

func (c *Completions) loadFiles(depth, limit int) []FileCompletionValue {
	files, err := c.listFiles(context.Background(), depth, limit)
	if err != nil {
		slog.Debug("Failed to list completion files", "error", err)
		return nil
	}
	slices.Sort(files)
	result := make([]FileCompletionValue, 0, len(files))
	for _, file := range files {
		result = append(result, FileCompletionValue{
			Path: strings.TrimPrefix(file, "."+string(filepath.Separator)),
		})
	}
	return result
}

func loadMCPResources(listed iter.Seq2[string, []*mcp.Resource]) []ResourceCompletionValue {
	var resources []ResourceCompletionValue
	for mcpName, mcpResources := range listed {
		for _, r := range mcpResources {
			resources = append(resources, ResourceCompletionValue{
				MCPName:  mcpName,
				URI:      r.URI,
				Title:    r.Name,
				MIMEType: r.MIMEType,
			})
		}
	}
	return resources
}
