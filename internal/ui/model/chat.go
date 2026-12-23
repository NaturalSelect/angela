package model

import (
	"image"
	"log/slog"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/anim"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/clipperhouse/displaywidth"
	"github.com/clipperhouse/uax29/v2/words"
)

// Constants for multi-click detection.
const (
	doubleClickThreshold = 400 * time.Millisecond // 0.4s is typical double-click threshold
	clickTolerance       = 2                      // x,y tolerance for double/tripple click
)

// DelayedClickMsg is sent after the double-click threshold to trigger a
// single-click action (like expansion) if no double-click occurred.
type DelayedClickMsg struct {
	ClickID int
	ItemIdx int
	X, Y    int
}

// scrollbarHideMsg is sent to hide the scrollbar after the timeout period.
type scrollbarHideMsg struct {
	seq int // sequence number to ignore stale messages
}

// scrollbarHideCmd returns a command that sends a scrollbarHideMsg after the timeout.
func scrollbarHideCmd(seq int) tea.Cmd {
	return tea.Tick(scrollbarHideDuration, func(_ time.Time) tea.Msg {
		return scrollbarHideMsg{seq: seq}
	})
}

// resizeSettleDuration is how long after the last resize event the chat
// waits before it starts warming the message cache it skipped mid-drag.
const resizeSettleDuration = 120 * time.Millisecond

// warmBatchSize caps how many messages the chat renders into the width cache
// per warming step.
const warmBatchSize = 25

// warmStepBudget is the wall-clock time a warming step may spend rendering
// before it yields, so one step blocks the UI thread for about a frame even
// when individual messages are slow to render.
const warmStepBudget = 8 * time.Millisecond

// chatWarmMsg drives one incremental cache-warming step. The first one is
// delayed until the resize settles; the rest fire immediately, one per
// batch, so warming spreads across frames instead of blocking.
type chatWarmMsg struct {
	seq int // guards against stale timers from superseded resizes
}

// chatWarmCmd schedules the next warming step after delay (zero fires as
// soon as the runtime delivers it).
func chatWarmCmd(seq int, delay time.Duration) tea.Cmd {
	if delay <= 0 {
		return func() tea.Msg { return chatWarmMsg{seq: seq} }
	}
	return tea.Tick(delay, func(_ time.Time) tea.Msg {
		return chatWarmMsg{seq: seq}
	})
}

// Chat represents the chat UI model that handles chat interactions and
// messages.
type Chat struct {
	com      *common.Common
	list     *list.List
	idInxMap map[string]int // Map of message IDs to their indices in the list

	// Animation visibility optimization: track animations paused due to items
	// being scrolled out of view. When items become visible again, their
	// animations are restarted.
	pausedAnimations map[string]struct{}

	// NOTE: Only the leader runs a tick chain; it steps the followers.
	animLeader    string
	animLeaderAt  time.Time
	animFollowers map[string]struct{}

	// Mouse state
	mouseDown     bool
	mouseDownItem int // Item index where mouse was pressed
	mouseDownX    int // X position in item content (character offset)
	mouseDownY    int // Y position in item (line offset)
	mouseDragItem int // Current item index being dragged over
	mouseDragX    int // Current X in item content
	mouseDragY    int // Current Y in item

	// Click tracking for double/triple clicks
	lastClickTime time.Time
	lastClickX    int
	lastClickY    int
	clickCount    int

	// Pending single click action (delayed to detect double-click)
	pendingClickID int // Incremented on each click to invalidate old pending clicks

	// follow is a flag to indicate whether the view should auto-scroll to
	// bottom on new messages.
	follow bool

	// queued holds the prompts waiting their turn, parked at the end of
	// the list so the transcript indices above them stay stable.
	queued []chat.MessageItem

	// drawCache memoizes the decoded form of the last list.Render output so
	// repeat frames with byte-identical content skip the per-cell ANSI
	// reparse that uv.StyledString.Draw performs every call. See F9
	// (docs/notes/2026-05-12-chat-rendering-perf.md §4.8). Bounded to one
	// entry; invalidated implicitly by string inequality on the next Draw.
	drawCache *chatDrawCache

	// Scrollbar visibility state
	scrollbarVisible bool
	scrollbarHideSeq int    // current sequence number for hide timer
	scrollbarMode    string // "default", "always", or "never"

	// resizing suppresses the O(N) total-height scan while a resize is in
	// flight (and during the incremental warm afterward), so a drag only
	// reflows the visible items. resizeSettleSeq guards stale settle/warm
	// timers; warmNext tracks warming progress through the message list.
	resizing        bool
	resizeSettleSeq int
	warmNext        int
	warmStartedAt   time.Time

	// imageCaps is the terminal's current image-rendering capabilities,
	// applied to every chat.ImageItem so it knows whether and how to
	// render an inline Kitty preview. See SetImageCaps.
	imageCaps chat.ImageCaps

	// summaryFolded folds every summary message to its header line. See
	// SetSummaryFolded.
	summaryFolded   bool
	showTranslation bool
}

// scrollbarHideDuration is how long the scrollbar remains visible after scroll activity.
const scrollbarHideDuration = 2 * time.Second

// chatDrawCache holds the pre-decoded form of the last list.Render output.
// The cache is keyed by the rendered string and the screen's width method
// (graphemes vs wcwidth pick different decoders inside ultraviolet's
// printString, so a cached buffer is only valid for the method it was
// decoded with). The cached buffer is independent of the draw area, so
// resize / scroll changes that produce the same string still hit. We cannot
// use uv.StyledString.Lines because it bottoms out at the first iteration
// against a zero-bounds rectangle (see ultraviolet styled.go line 45 — the
// shared printString loop's `y >= bounds.Max.Y` exit applies to the
// line-building branch too). A Buffer of the rendered text's natural
// dimensions is the cheapest correct shape: StyledString.Draw runs once on
// miss to populate it, and Buffer.Draw is an O(cells) cell copy with no
// ANSI re-parse on hit.
type chatDrawCache struct {
	rendered string
	method   ansi.Method
	buf      uv.ScreenBuffer
}

// NewChat creates a new instance of [Chat] that handles chat interactions and
// messages.
func NewChat(com *common.Common, scrollbarMode string) *Chat {
	c := &Chat{
		com:              com,
		idInxMap:         make(map[string]int),
		pausedAnimations: make(map[string]struct{}),
		animFollowers:    make(map[string]struct{}),
		scrollbarMode:    scrollbarMode,
	}
	l := list.NewList()
	l.SetGap(1)
	l.RegisterRenderCallback(c.applyHighlightRange)
	l.RegisterRenderCallback(list.FocusedRenderCallback(l))
	c.list = l
	c.mouseDownItem = -1
	c.mouseDragItem = -1
	return c
}

// Height returns the height of the chat view port.
func (m *Chat) Height() int {
	return m.list.Height()
}

// Draw renders the chat UI component to the screen and the given area.
//
// The list's rendered output is cached in decoded form (see chatDrawCache) so
// that frames with byte-identical content skip the ANSI reparse that
// uv.StyledString.Draw performs on every call. The cache is keyed by the
// rendered string and the screen's width method; area / scroll changes do not
// invalidate it.
func (m *Chat) Draw(scr uv.Screen, area uv.Rectangle) {
	// Determine scrollbar visibility. Skip it entirely while resizing: the
	// thumb needs the exact total height (O(N) after a width change), which
	// is the dominant resize cost. It returns once the resize settles and
	// the cache has been warmed. The needs-scrollbar test itself uses the
	// cheap bounded overflow check.
	listHeight := m.list.Height() - 1
	needsScrollbar := false
	if !m.resizing {
		needsScrollbar = m.list.Overflows(m.list.Height())
	}

	// Determine visibility based on scrollbar mode.
	showScrollbar := false
	switch m.scrollbarMode {
	case config.ScrollbarAlways:
		showScrollbar = needsScrollbar
	case config.ScrollbarDefault:
		showScrollbar = needsScrollbar && m.scrollbarVisible
	case config.ScrollbarNever:
		showScrollbar = false
	}

	// Reserve space for scrollbar only when visible.
	scrollbarWidth := 0
	if showScrollbar {
		scrollbarWidth = 1
	}

	// Adjust list width to reserve space for scrollbar.
	listArea := area
	if scrollbarWidth > 0 {
		listArea.Max.X -= scrollbarWidth
	}

	rendered := m.list.Render()
	// If we're in follow mode but the render revealed we're no longer at
	// the bottom (e.g. streaming content grew an item), re-anchor and
	// re-render so the view stays pinned to the end.
	if m.follow && !m.list.AtBottom() {
		m.list.ScrollToBottom()
		rendered = m.list.Render()
	}
	method, ok := scr.WidthMethod().(ansi.Method)
	if !ok {
		// Width method isn't an ansi.Method (unlikely in practice — both
		// TerminalScreen and ScreenBuffer store ansi.Method). Fall back
		// to the uncached path so behavior matches upstream exactly.
		uv.NewStyledString(rendered).Draw(scr, listArea)
	} else {
		if m.drawCache == nil ||
			m.drawCache.rendered != rendered ||
			m.drawCache.method != method {
			m.drawCache = newChatDrawCache(rendered, method)
		}
		drawCachedBuffer(scr, listArea, m.drawCache.buf)
	}

	// Draw scrollbar if visible and needed. Only reached when not resizing
	// (showScrollbar requires it), so TotalHeight is already computed and
	// cached above.
	if scrollbarWidth > 0 {
		scrollbar := common.Scrollbar(m.com.Styles, listHeight, m.list.TotalHeight()-1, listHeight, m.list.Offset())
		if scrollbar != "" {
			scrollbarArea := image.Rectangle{
				Min: image.Point{X: area.Max.X - scrollbarWidth, Y: area.Min.Y},
				Max: image.Point{X: area.Max.X, Y: area.Max.Y},
			}
			uv.NewStyledString(scrollbar).Draw(scr, scrollbarArea)
		}
	}
}

// newChatDrawCache builds a chatDrawCache for the given rendered string by
// running uv.StyledString.Draw into a fresh buffer sized to the text's
// natural bounds under the active width method. This is the only place
// ANSI decoding happens for cached frames — subsequent draws reuse buf
// via drawCachedBuffer.
//
// We can't use uv.StyledString.Bounds() here: it is hard-coded to
// ansi.GraphemeWidth, while StyledString.Draw lays cells using the
// destination buffer's WidthMethod (which we capture in `method`). For
// strings where graphemes and wcwidth disagree (emoji ZWJ sequences,
// some CJK, certain combining marks) the two answers diverge, leaving
// the cached buffer either too small (trailing cells dropped on hit) or
// too large (dead cells past the live content). Computing dimensions
// with `method.StringWidth` per line matches what printString tallies
// cell-by-cell, since both decode ANSI sequences and use the same width
// method.
func newChatDrawCache(rendered string, method ansi.Method) *chatDrawCache {
	w, h := renderedBounds(rendered, method)
	if w <= 0 {
		w = 1
	}
	if h <= 0 {
		h = 1
	}
	buf := uv.NewScreenBuffer(w, h)
	buf.Method = method
	uv.NewStyledString(rendered).Draw(buf, buf.Bounds())
	return &chatDrawCache{
		rendered: rendered,
		method:   method,
		buf:      buf,
	}
}

// renderedBounds returns the (width, height) cell extent of rendered
// when laid out by method. Width is the widest line's StringWidth (which
// strips ANSI sequences and tallies cells via method, exactly like
// printString); height is the line count. Both match what
// uv.StyledString.Draw will write into a buffer whose WidthMethod is
// method, so the cache buffer is always sized to fit the live content.
func renderedBounds(rendered string, method ansi.Method) (w, h int) {
	for line := range strings.SplitSeq(rendered, "\n") {
		w = max(w, method.StringWidth(line))
		h++
	}
	return w, h
}

// drawCachedBuffer blits a previously-decoded buffer into scr at area,
// mirroring uv.StyledString.Draw's screen-mode behavior for the default
// Wrap=false, Tail="" case. The clear loop matches StyledString.Draw line
// 51-56; the buf.Draw call replaces the per-cell ANSI decode that
// printString does on every uncached frame with a pure cell copy.
func drawCachedBuffer(scr uv.Screen, area uv.Rectangle, buf uv.ScreenBuffer) {
	// Clear the area first to match StyledString.Draw — leftover cells
	// from a previous frame outside the new content must be zeroed,
	// because Buffer.Draw skips empty cells (it doesn't clear).
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			scr.SetCell(x, y, nil)
		}
	}
	buf.Draw(scr, area)
}

// BeginResize marks the chat as actively resizing so the next draws skip
// the full-height scan (and the scrollbar), reflowing only the visible
// items. It returns a command that, once resizing settles, starts warming
// the cache so the scrollbar can recompute without blocking.
func (m *Chat) BeginResize() tea.Cmd {
	return m.beginWarm(resizeSettleDuration)
}

// BeginWarm starts incremental cache warming right away, for a freshly
// loaded transcript. Like BeginResize it suppresses the scrollbar until every
// message is cached, but it does not wait for a resize to settle.
func (m *Chat) BeginWarm() tea.Cmd {
	return m.beginWarm(0)
}

func (m *Chat) beginWarm(delay time.Duration) tea.Cmd {
	m.resizing = true
	m.resizeSettleSeq++
	m.warmNext = 0
	m.warmStartedAt = time.Now()
	return chatWarmCmd(m.resizeSettleSeq, delay)
}

// WarmStep renders the next batch of messages into the width cache and
// returns a command to continue warming plus whether warming finished. On
// completion the resize suppression is cleared so the next draw recomputes
// the (now instant) total height and scrollbar. A stale seq — from a resize
// that has since been superseded — is a no-op returning (nil, false).
func (m *Chat) WarmStep(seq int) (cmd tea.Cmd, done bool) {
	if seq != m.resizeSettleSeq {
		return nil, false
	}
	m.warmNext = m.list.Prewarm(m.warmNext, warmBatchSize, warmStepBudget)
	if m.warmNext >= m.list.Len() {
		m.resizing = false
		slog.Debug("Warmed chat cache", "items", m.list.Len(), "duration", time.Since(m.warmStartedAt))
		return nil, true
	}
	return chatWarmCmd(seq, 0), false
}

// SetSize sets the size of the chat view port.
func (m *Chat) SetSize(width, height int) {
	// Reserve a column for the scrollbar when content overflows, decided
	// with a cheap bounded overflow check rather than the O(N) total height.
	// The final width is applied in a single SetSize so that an unchanged
	// width is a no-op — critical after warming, where re-setting the same
	// width would otherwise drop the freshly warmed cache and reintroduce
	// the blocking full render.
	// Capture whether we should stay pinned to the bottom *before* the size
	// change. A width change rewraps every item, so the list's line offsets
	// (offsetIdx/offsetLine) become stale and AtBottom() can no longer be
	// trusted afterward. follow short-circuits the AtBottom() walk in the
	// common streaming case.
	wasFollowing := m.follow || m.AtBottom()
	listWidth := width
	if m.list.Overflows(height) {
		listWidth = max(0, width-1)
	}
	m.list.SetSize(listWidth, height)
	// Re-anchor to bottom if we were pinned there before the resize.
	if wasFollowing {
		m.ScrollToBottom()
	}
}

// Len returns the number of items in the chat list.
func (m *Chat) Len() int {
	return m.list.Len()
}

// AgentToolItems returns the top-level agent tool calls in transcript order.
// Calls nested inside another agent's run are left out: they belong to the
// sub-session behind that agent, not to this one.
func (m *Chat) AgentToolItems() []*chat.AgentToolMessageItem {
	var items []*chat.AgentToolMessageItem
	for i := range m.list.Len() {
		if item, ok := m.list.ItemAt(i).(*chat.AgentToolMessageItem); ok {
			items = append(items, item)
		}
	}
	return items
}

// InvalidateRenderCaches drops cached rendered output on every message
// item so the next draw re-renders with the current styles.
func (m *Chat) InvalidateRenderCaches() {
	items := make([]chat.MessageItem, 0, m.list.Len())
	for i := range m.list.Len() {
		if item, ok := m.list.ItemAt(i).(chat.MessageItem); ok {
			items = append(items, item)
		}
	}
	chat.ClearItemCaches(items)
}

// SetMessages sets the chat messages to the provided list of message items.
func (m *Chat) SetMessages(msgs ...chat.MessageItem) tea.Cmd {
	m.idInxMap = make(map[string]int)
	m.resetAnimations()
	m.scrollbarVisible = false // Reset scrollbar visibility on new session load
	m.queued = nil             // The whole list is replaced, tail included.

	items := make([]list.Item, len(msgs))
	for i, msg := range msgs {
		m.idInxMap[msg.ID()] = i
		// Register nested tool IDs for tools that contain nested tools.
		if container, ok := msg.(chat.NestedToolContainer); ok {
			for _, nested := range container.NestedTools() {
				m.idInxMap[nested.ID()] = i
			}
		}
		m.applyDisplaySettings(msg)
		items[i] = msg
	}
	m.list.SetItems(items...)
	m.ScrollToBottom()
	return nil
}

// AppendMessages appends a new message item to the chat list.
func (m *Chat) AppendMessages(msgs ...chat.MessageItem) {
	// Real messages belong above whatever is still waiting to be sent, so
	// lift the queued tail out of the way and put it back afterwards.
	queued := m.queued
	m.dropQueuedTail()

	items := make([]list.Item, len(msgs))
	indexOffset := m.list.Len()
	for i, msg := range msgs {
		m.idInxMap[msg.ID()] = indexOffset + i
		// Register nested tool IDs for tools that contain nested tools.
		if container, ok := msg.(chat.NestedToolContainer); ok {
			for _, nested := range container.NestedTools() {
				m.idInxMap[nested.ID()] = indexOffset + i
			}
		}
		m.applyDisplaySettings(msg)
		items[i] = msg
	}
	m.list.AppendItems(items...)
	m.appendQueuedTail(queued)
}

// FirstVisibleIndex returns the index of the first item the viewport shows.
func (m *Chat) FirstVisibleIndex() int {
	return m.list.OffsetIndex()
}

// PrependMessages inserts older messages above the ones already shown and
// keeps the viewport on the content it was showing. The cached renders of
// the existing items stay valid, so only the new ones cost anything to draw.
func (m *Chat) PrependMessages(msgs ...chat.MessageItem) {
	if len(msgs) == 0 {
		return
	}
	if m.list.Len() == 0 {
		m.SetMessages(msgs...)
		return
	}

	n := len(msgs)
	for id, idx := range m.idInxMap {
		m.idInxMap[id] = idx + n
	}
	if m.mouseDownItem >= 0 {
		m.mouseDownItem += n
	}
	if m.mouseDragItem >= 0 {
		m.mouseDragItem += n
	}

	items := make([]list.Item, n)
	for i, msg := range msgs {
		m.idInxMap[msg.ID()] = i
		if container, ok := msg.(chat.NestedToolContainer); ok {
			for _, nested := range container.NestedTools() {
				m.idInxMap[nested.ID()] = i
			}
		}
		m.applyDisplaySettings(msg)
		items[i] = msg
	}
	m.list.PrependItems(items...)
}

// Apply display settings on insertion, even for pages built off-thread
// before the most recent toggle.
func (m *Chat) applyDisplaySettings(msg chat.MessageItem) {
	if item, ok := msg.(chat.ImageItem); ok {
		item.SetImageCaps(m.imageCaps)
	}
	m.applySummaryFolded(msg)
	m.applyShowTranslation(msg)
}

// SetShowTranslation selects the text for existing and future messages.
func (m *Chat) SetShowTranslation(show bool) {
	if m.showTranslation == show {
		return
	}
	m.showTranslation = show
	for i := range m.list.Len() {
		m.applyShowTranslation(m.list.ItemAt(i))
	}
	if m.follow {
		m.ScrollToBottom()
	}
}

func (m *Chat) updateTranslation(id, text string) tea.Cmd {
	item, ok := m.MessageItem(id).(*chat.AssistantMessageItem)
	if !ok {
		return nil
	}
	item.SetTranslation(text)
	if m.showTranslation && m.follow {
		return m.ScrollToBottom()
	}
	return nil
}

// ShowTranslation reports whether the chat prefers translated text.
func (m *Chat) ShowTranslation() bool {
	return m.showTranslation
}

func (m *Chat) applyShowTranslation(item list.Item) {
	if translatable, ok := item.(chat.TranslationShowable); ok {
		translatable.SetShowTranslation(m.showTranslation)
	}
}

// SetSummaryFolded folds or expands every summary message in the chat, and
// makes summaries added later start in the same state.
func (m *Chat) SetSummaryFolded(folded bool) {
	m.summaryFolded = folded
	for i := range m.list.Len() {
		m.applySummaryFolded(m.list.ItemAt(i))
	}
}

// SummaryFolded reports whether summary messages are folded to their header.
func (m *Chat) SummaryFolded() bool {
	return m.summaryFolded
}

func (m *Chat) applySummaryFolded(item list.Item) {
	if foldable, ok := item.(chat.SummaryFoldable); ok {
		foldable.SetSummaryFolded(m.summaryFolded)
	}
}

// SetImageCaps updates the terminal capabilities every chat.ImageItem in
// the chat renders against, immediately propagating the change to items
// already in the list. New items pick up the current value in
// SetMessages/AppendMessages.
func (m *Chat) SetImageCaps(caps chat.ImageCaps) {
	if m.imageCaps == caps {
		return
	}
	m.imageCaps = caps
	for i := range m.list.Len() {
		if item, ok := m.list.ItemAt(i).(chat.ImageItem); ok {
			item.SetImageCaps(caps)
		}
	}
}

// ImageTransmitCmds collects the transmit commands for every chat.ImageItem
// in the chat whose current grid size is not yet on the terminal (or not
// yet in flight), so a resize or a newly detected capability can
// (re)start inline previews across the whole transcript.
func (m *Chat) ImageTransmitCmds() tea.Cmd {
	width := m.list.Width()
	var cmds []tea.Cmd
	for i := range m.list.Len() {
		item, ok := m.list.ItemAt(i).(chat.ImageItem)
		if !ok {
			continue
		}
		if cmd := item.ImageTransmitCmd(width); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

// SetImageReady marks the item identified by itemID's grid size as
// transmitted, so its next render draws the Kitty placeholder grid
// instead of the plain-text fallback.
func (m *Chat) SetImageReady(itemID, key string) {
	idx, ok := m.idInxMap[itemID]
	if !ok {
		return
	}
	if item, ok := m.list.ItemAt(idx).(chat.ImageItem); ok {
		item.SetImageReady(key)
	}
}

// dropQueuedTail removes the queued entries parked at the end of the
// list, leaving the transcript above them untouched.
func (m *Chat) dropQueuedTail() {
	for range m.queued {
		m.list.RemoveItem(m.list.Len() - 1)
	}
	m.queued = nil
}

// appendQueuedTail parks queued entries at the end of the list.
func (m *Chat) appendQueuedTail(queued []chat.MessageItem) {
	if len(queued) == 0 {
		m.queued = nil
		return
	}
	items := make([]list.Item, len(queued))
	for i, q := range queued {
		items[i] = q
	}
	m.list.AppendItems(items...)
	m.queued = queued
}

// SetQueued shows the prompts that are waiting their turn at the end of
// the transcript. They are not real messages: they carry no session
// history and are replaced wholesale whenever the queue changes.
func (m *Chat) SetQueued(queued ...chat.MessageItem) tea.Cmd {
	if len(queued) == 0 && len(m.queued) == 0 {
		return nil
	}
	m.dropQueuedTail()
	m.appendQueuedTail(queued)
	if m.follow {
		m.list.ScrollToBottom()
	}
	return nil
}

// UpdateNestedToolIDs updates the ID map for nested tools within a container.
// Call this after modifying nested tools to ensure animations work correctly.
// SelectedItem returns the focused item, or nil when nothing is focused.
func (m *Chat) SelectedItem() chat.MessageItem {
	item, ok := m.list.SelectedItem().(chat.MessageItem)
	if !ok {
		return nil
	}
	return item
}

func (m *Chat) UpdateNestedToolIDs(containerID string) {
	idx, ok := m.idInxMap[containerID]
	if !ok {
		return
	}

	item, ok := m.list.ItemAt(idx).(chat.MessageItem)
	if !ok {
		return
	}

	container, ok := item.(chat.NestedToolContainer)
	if !ok {
		return
	}

	// Register all nested tool IDs to point to the container's index.
	for _, nested := range container.NestedTools() {
		m.idInxMap[nested.ID()] = idx
	}
}

// NOTE: A leader silent for longer than this loses the clock.
var animLeaderLease = 500 * time.Millisecond

func (m *Chat) resetAnimations() {
	m.pausedAnimations = make(map[string]struct{})
	m.animFollowers = make(map[string]struct{})
	m.animLeader = ""
}

// Animate animates items in the chat list. The first chain to tick leads and
// steps every other animating item, so N spinners cost one frame per tick.
func (m *Chat) Animate(msg anim.StepMsg) tea.Cmd {
	idx, ok := m.idInxMap[msg.ID]
	if !ok {
		if msg.ID == m.animLeader {
			startIdx, endIdx := m.list.VisibleItemIndices()
			return m.passClock(startIdx, endIdx)
		}
		return nil
	}

	animatable, ok := m.list.ItemAt(idx).(chat.Animatable)
	if !ok {
		return nil
	}

	if m.animLeader != "" && m.animLeader != msg.ID && time.Since(m.animLeaderAt) < animLeaderLease {
		if animatable.Animating() {
			m.animFollowers[msg.ID] = struct{}{}
		} else {
			delete(m.animFollowers, msg.ID)
		}
		return nil
	}

	startIdx, endIdx := m.list.VisibleItemIndices()
	if idx < startIdx || idx > endIdx {
		m.pausedAnimations[msg.ID] = struct{}{}
		delete(m.animFollowers, msg.ID)
		return m.passClock(startIdx, endIdx)
	}

	delete(m.pausedAnimations, msg.ID)
	cmd := animatable.Animate(msg)
	if cmd == nil && animatable.Animating() {
		// NOTE: A stale tick from a superseded chain must not move the clock.
		return nil
	}
	m.animLeader, m.animLeaderAt = msg.ID, time.Now()
	delete(m.animFollowers, msg.ID)
	m.advanceFollowers(startIdx, endIdx)
	if cmd != nil {
		return cmd
	}
	return m.passClock(startIdx, endIdx)
}

func (m *Chat) advanceFollowers(startIdx, endIdx int) {
	for id := range m.animFollowers {
		idx, ok := m.idInxMap[id]
		var follower chat.Animatable
		if ok {
			follower, ok = m.list.ItemAt(idx).(chat.Animatable)
		}
		if !ok || !follower.Animating() {
			delete(m.animFollowers, id)
			continue
		}
		if idx >= startIdx && idx <= endIdx {
			follower.AdvanceFrame()
		}
	}
}

func (m *Chat) passClock(startIdx, endIdx int) tea.Cmd {
	m.animLeader = ""

	var next chat.Animatable
	nextID, nextIdx := "", -1
	for id := range m.animFollowers {
		idx, ok := m.idInxMap[id]
		var follower chat.Animatable
		if ok {
			follower, ok = m.list.ItemAt(idx).(chat.Animatable)
		}
		if !ok || !follower.Animating() {
			delete(m.animFollowers, id)
			continue
		}
		if idx >= startIdx && idx <= endIdx && (nextIdx == -1 || idx < nextIdx) {
			next, nextID, nextIdx = follower, id, idx
		}
	}

	if next != nil {
		if cmd := next.StartAnimation(); cmd != nil {
			delete(m.animFollowers, nextID)
			delete(m.pausedAnimations, nextID)
			m.animLeader, m.animLeaderAt = nextID, time.Now()
			return cmd
		}
	}

	// NOTE: Parked as paused so scrolling back into view restarts them.
	for id := range m.animFollowers {
		m.pausedAnimations[id] = struct{}{}
	}
	clear(m.animFollowers)
	return nil
}

// RestartPausedVisibleAnimations restarts animations for items that were paused
// due to being scrolled out of view but are now visible again.
func (m *Chat) RestartPausedVisibleAnimations() tea.Cmd {
	if len(m.pausedAnimations) == 0 {
		return nil
	}

	startIdx, endIdx := m.list.VisibleItemIndices()
	var cmds []tea.Cmd

	for id := range m.pausedAnimations {
		idx, ok := m.idInxMap[id]
		if !ok {
			// Item no longer exists.
			delete(m.pausedAnimations, id)
			continue
		}

		if idx >= startIdx && idx <= endIdx {
			// Item is now visible - restart its animation.
			if animatable, ok := m.list.ItemAt(idx).(chat.Animatable); ok {
				if cmd := animatable.StartAnimation(); cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
			delete(m.pausedAnimations, id)
		}
	}

	if len(cmds) == 0 {
		return nil
	}
	return tea.Batch(cmds...)
}

// StartAnimations starts the animation of every item that has work in
// flight. Items with nothing to animate return no command, and starting an
// item that already animates supersedes its old tick chain.
func (m *Chat) StartAnimations() tea.Cmd {
	var cmds []tea.Cmd
	for i := range m.list.Len() {
		if animatable, ok := m.list.ItemAt(i).(chat.Animatable); ok {
			if cmd := animatable.StartAnimation(); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
	}
	return tea.Batch(cmds...)
}

// Focus sets the focus state of the chat component.
func (m *Chat) Focus() {
	m.list.Focus()
}

// Blur removes the focus state from the chat component.
func (m *Chat) Blur() {
	m.list.Blur()
}

// AtBottom returns whether the chat list is currently scrolled to the bottom.
func (m *Chat) AtBottom() bool {
	return m.list.AtBottom()
}

// AtTop returns whether the chat list is currently scrolled to the top.
func (m *Chat) AtTop() bool {
	return m.list.AtTop()
}

// Follow returns whether the chat view is in follow mode (auto-scroll to
// bottom on new messages).
func (m *Chat) Follow() bool {
	return m.follow
}

// ScrollToBottom scrolls the chat view to the bottom.
// Does not trigger scrollbar visibility (auto-scroll to show new content).
func (m *Chat) ScrollToBottom() tea.Cmd {
	m.list.ScrollToBottom()
	m.follow = true
	return nil
}

// ScrollToTop scrolls the chat view to the top.
func (m *Chat) ScrollToTop() tea.Cmd {
	m.list.ScrollToTop()
	m.follow = false // Disable follow mode when user scrolls up
	return m.showScrollbar()
}

// ScrollBy scrolls the chat view by the given number of line deltas.
func (m *Chat) ScrollBy(lines int) tea.Cmd {
	m.list.ScrollBy(lines)
	// Follow mode tracks whether the view ends at the latest content: it
	// ends when the user scrolls away from the bottom and resumes once they
	// are back. A scroll that cannot leave the bottom changes nothing.
	m.follow = m.AtBottom()
	return m.showScrollbar()
}

// ScrollToSelected scrolls the chat view to the selected item.
func (m *Chat) ScrollToSelected() tea.Cmd {
	m.list.ScrollToSelected()
	m.follow = m.AtBottom() // Disable follow mode if user scrolls up
	return m.showScrollbar()
}

// ScrollToIndex scrolls the chat view to the item at the given index.
func (m *Chat) ScrollToIndex(index int) tea.Cmd {
	m.list.ScrollToIndex(index)
	m.follow = m.AtBottom() // Disable follow mode if user scrolls up
	return m.showScrollbar()
}

// showScrollbar makes the scrollbar visible and returns a command to hide it after timeout.
func (m *Chat) showScrollbar() tea.Cmd {
	// Only start timer for "default" mode
	if m.scrollbarMode != config.ScrollbarDefault {
		return nil
	}
	m.scrollbarVisible = true
	m.scrollbarHideSeq++
	return scrollbarHideCmd(m.scrollbarHideSeq)
}

// HideScrollbar hides the scrollbar if the sequence matches.
func (m *Chat) HideScrollbar(seq int) {
	// Only hide scrollbar for "default" mode
	if m.scrollbarMode != config.ScrollbarDefault {
		return
	}
	if seq == m.scrollbarHideSeq {
		m.scrollbarVisible = false
	}
}

// ScrollToTopAndAnimate scrolls the chat view to the top and returns a command to restart
// any paused animations that are now visible.
func (m *Chat) ScrollToTopAndAnimate() tea.Cmd {
	return tea.Batch(m.ScrollToTop(), m.RestartPausedVisibleAnimations())
}

// ScrollToTopAndSelectFirst scrolls the chat view to the top, selects the
// first item, and returns a command to restart any paused animations that
// are now visible.
func (m *Chat) ScrollToTopAndSelectFirst() tea.Cmd {
	cmd := m.ScrollToTopAndAnimate()
	m.SelectFirst()
	return cmd
}

// ScrollToBottomAndAnimate scrolls the chat view to the bottom and returns a command to
// restart any paused animations that are now visible.
func (m *Chat) ScrollToBottomAndAnimate() tea.Cmd {
	return tea.Batch(m.ScrollToBottom(), m.RestartPausedVisibleAnimations())
}

// ScrollToBottomAndSelectLast scrolls the chat view to the bottom, selects
// the last item, and returns a command to restart any paused animations that
// are now visible.
func (m *Chat) ScrollToBottomAndSelectLast() tea.Cmd {
	cmd := m.ScrollToBottomAndAnimate()
	m.SelectLast()
	return cmd
}

// ScrollToLatestUserMessage scrolls the chat view to the most recent user
// message, selects it, and returns a command to restart any paused
// animations that are now visible. It is a no-op if the chat has no user
// message.
func (m *Chat) ScrollToLatestUserMessage() tea.Cmd {
	for i := m.list.Len() - 1; i >= 0; i-- {
		if _, ok := m.list.ItemAt(i).(*chat.UserMessageItem); ok {
			cmd := m.ScrollToIndex(i)
			m.SetSelected(i)
			return tea.Batch(cmd, m.RestartPausedVisibleAnimations())
		}
	}
	return nil
}

// ScrollByAndAnimate scrolls the chat view by the given number of line deltas and returns
// a command to restart any paused animations that are now visible.
func (m *Chat) ScrollByAndAnimate(lines int) tea.Cmd {
	return tea.Batch(m.ScrollBy(lines), m.RestartPausedVisibleAnimations())
}

// ScrollToSelectedAndAnimate scrolls the chat view to the selected item and returns a
// command to restart any paused animations that are now visible.
func (m *Chat) ScrollToSelectedAndAnimate() tea.Cmd {
	return tea.Batch(m.ScrollToSelected(), m.RestartPausedVisibleAnimations())
}

// SelectedItemInView returns whether the selected item is currently in view.
func (m *Chat) SelectedItemInView() bool {
	return m.list.SelectedItemInView()
}

func (m *Chat) isSelectable(index int) bool {
	item := m.list.ItemAt(index)
	if item == nil {
		return false
	}
	_, ok := item.(list.Focusable)
	return ok
}

// SetSelected sets the selected message index in the chat list.
func (m *Chat) SetSelected(index int) {
	m.list.SetSelected(index)
	if index < 0 || index >= m.list.Len() {
		return
	}
	for {
		if m.isSelectable(m.list.Selected()) {
			return
		}
		if m.list.SelectNext() {
			continue
		}
		// If we're at the end and the last item isn't selectable, walk backwards
		// to find the nearest selectable item.
		for {
			if !m.list.SelectPrev() {
				return
			}
			if m.isSelectable(m.list.Selected()) {
				return
			}
		}
	}
}

// SelectPrev selects the previous message in the chat list.
func (m *Chat) SelectPrev() {
	for {
		if !m.list.SelectPrev() {
			return
		}
		if m.isSelectable(m.list.Selected()) {
			return
		}
	}
}

// SelectNext selects the next message in the chat list.
func (m *Chat) SelectNext() {
	for {
		if !m.list.SelectNext() {
			return
		}
		if m.isSelectable(m.list.Selected()) {
			return
		}
	}
}

// SelectFirst selects the first message in the chat list.
func (m *Chat) SelectFirst() {
	if !m.list.SelectFirst() {
		return
	}
	if m.isSelectable(m.list.Selected()) {
		return
	}
	for {
		if !m.list.SelectNext() {
			return
		}
		if m.isSelectable(m.list.Selected()) {
			return
		}
	}
}

// SelectLast selects the last message in the chat list.
func (m *Chat) SelectLast() {
	if !m.list.SelectLast() {
		return
	}
	if m.isSelectable(m.list.Selected()) {
		return
	}
	for {
		if !m.list.SelectPrev() {
			return
		}
		if m.isSelectable(m.list.Selected()) {
			return
		}
	}
}

// SelectFirstInView selects the first message currently in view.
func (m *Chat) SelectFirstInView() {
	startIdx, endIdx := m.list.VisibleItemIndices()
	for i := startIdx; i <= endIdx; i++ {
		if m.isSelectable(i) {
			m.list.SetSelected(i)
			return
		}
	}
}

// SelectLastInView selects the last message currently in view.
func (m *Chat) SelectLastInView() {
	startIdx, endIdx := m.list.VisibleItemIndices()
	for i := endIdx; i >= startIdx; i-- {
		if m.isSelectable(i) {
			m.list.SetSelected(i)
			return
		}
	}
}

// SelectClosestInView moves the selection onto the nearest selectable item
// inside the viewport when it has scrolled out of view, without moving the
// viewport itself. It is a no-op while the selection is still visible.
func (m *Chat) SelectClosestInView() {
	if m.list.SelectedItemInView() {
		return
	}
	startIdx, _ := m.list.VisibleItemIndices()
	if m.list.Selected() < startIdx {
		m.SelectFirstInView()
		return
	}
	m.SelectLastInView()
}

// ClearMessages removes all messages from the chat list.
func (m *Chat) ClearMessages() {
	m.idInxMap = make(map[string]int)
	m.resetAnimations()
	m.scrollbarVisible = false
	m.queued = nil
	m.list.SetItems()
	m.ClearMouse()
}

// RemoveMessage removes a message from the chat list by its ID.
func (m *Chat) RemoveMessage(id string) {
	idx, ok := m.idInxMap[id]
	if !ok {
		return
	}

	// Remove from list
	m.list.RemoveItem(idx)

	// Remove from index map
	delete(m.idInxMap, id)

	// Rebuild index map for all items after the removed one
	for i := idx; i < m.list.Len(); i++ {
		if item, ok := m.list.ItemAt(i).(chat.MessageItem); ok {
			m.idInxMap[item.ID()] = i
		}
	}

	// Clean up any paused animations for this message
	delete(m.pausedAnimations, id)
	delete(m.animFollowers, id)
}

// RemoveMessageWithToolCalls removes a message and all tool call items that
// belong to it from the chat list.
func (m *Chat) RemoveMessageWithToolCalls(messageID string) {
	// Collect tool call IDs belonging to this message before removing anything,
	// since RemoveMessage rebuilds the index map on every removal.
	var toolIDs []string
	for i := 0; i < m.list.Len(); i++ {
		item, ok := m.list.ItemAt(i).(chat.ToolMessageItem)
		if ok && item.MessageID() == messageID {
			toolIDs = append(toolIDs, item.ID())
		}
	}
	m.RemoveMessage(messageID)
	m.RemoveMessage(chat.AssistantInfoID(messageID))
	for _, id := range toolIDs {
		m.RemoveMessage(id)
	}
}

// RemoveOrphanedToolCalls removes tool items belonging to messageID whose
// tool call is no longer present in keepIDs. A provider-level retry can
// reset an assistant message's streamed content mid-step (see
// message.Message.ResetStreamedContent), which wipes tool calls the model
// had already started emitting from the message. Without this, the item
// already rendered for such a call would sit stuck forever with no
// result while a fresh item appears for the retried call, making the
// same tool call look like it rendered twice.
func (m *Chat) RemoveOrphanedToolCalls(messageID string, keepIDs map[string]struct{}) {
	var orphaned []string
	for i := 0; i < m.list.Len(); i++ {
		item, ok := m.list.ItemAt(i).(chat.ToolMessageItem)
		if !ok || item.MessageID() != messageID {
			continue
		}
		if _, ok := keepIDs[item.ID()]; !ok {
			orphaned = append(orphaned, item.ID())
		}
	}
	for _, id := range orphaned {
		m.RemoveMessage(id)
	}
}

// MessageItem returns the message item with the given ID, or nil if not found.
func (m *Chat) MessageItem(id string) chat.MessageItem {
	idx, ok := m.idInxMap[id]
	if !ok {
		return nil
	}
	item, ok := m.list.ItemAt(idx).(chat.MessageItem)
	if !ok {
		return nil
	}
	return item
}

type codeBlockCopier interface {
	CopyCodeBlockAt(x, y int) tea.Cmd
	ExpireCodeBlockCopied(seq int)
}

// ExpireCodeBlockCopied turns a "Copied" code box button back into "Copy N".
// The message may arrive after its item left the transcript, which is a no-op.
func (m *Chat) ExpireCodeBlockCopied(msg chat.CodeBlockCopiedExpiredMsg) {
	if item, ok := m.MessageItem(msg.ItemID).(codeBlockCopier); ok {
		item.ExpireCodeBlockCopied(msg.Seq)
	}
}

// LastPendingTool returns the most recent tool call still running or awaiting
// permission. It backs the turn status line's "what is it doing right now".
// A background agent is passed over: its call already returned, and what it
// is doing is not what the turn is waiting on.
func (m *Chat) LastPendingTool() (message.ToolCall, bool) {
	for i := m.list.Len() - 1; i >= 0; i-- {
		item, ok := m.list.ItemAt(i).(chat.ToolMessageItem)
		if !ok || backgroundAgentRunning(item) {
			continue
		}
		switch item.Status() {
		case chat.ToolStatusRunning, chat.ToolStatusAwaitingPermission:
			return item.ToolCall(), true
		}
	}
	return message.ToolCall{}, false
}

// ToggleExpandedSelectedItem expands the selected message item if it is expandable.
func (m *Chat) ToggleExpandedSelectedItem() {
	if expandable, ok := m.list.SelectedItem().(chat.Expandable); ok {
		wasFollowing := m.follow
		if !expandable.ToggleExpanded() {
			m.ScrollToIndex(m.list.Selected())
		}
		if wasFollowing {
			m.ScrollToBottom()
		}
	}
}

// IsSelectedShellItem returns true if the currently selected item is a
// ShellItem (bang-mode result).
func (m *Chat) IsSelectedShellItem() bool {
	_, ok := m.list.SelectedItem().(*chat.ShellItem)
	return ok
}

// ScrollSelectedShellHorizontal scrolls the selected ShellItem horizontally
// by delta columns. No-op if the selected item is not a ShellItem.
func (m *Chat) ScrollSelectedShellHorizontal(delta int) {
	if shell, ok := m.list.SelectedItem().(*chat.ShellItem); ok {
		shell.ScrollHorizontal(delta)
	}
}

// HandleKeyMsg handles key events for the chat component.
func (m *Chat) HandleKeyMsg(key tea.KeyMsg) (bool, tea.Cmd) {
	if m.list.Focused() {
		if handler, ok := m.list.SelectedItem().(chat.KeyEventHandler); ok {
			return handler.HandleKeyEvent(key)
		}
	}
	return false, nil
}

// HandleMouseDown handles mouse down events for the chat component.
// It detects single, double, and triple clicks for text selection.
// Returns whether the click was handled and an optional command for delayed
// single-click actions.
func (m *Chat) HandleMouseDown(x, y int) (bool, tea.Cmd) {
	if m.list.Len() == 0 {
		return false, nil
	}

	itemIdx, itemY := m.list.ItemIndexAtPosition(x, y)
	if itemIdx < 0 {
		return false, nil
	}
	if !m.isSelectable(itemIdx) {
		return false, nil
	}

	// Increment pending click ID to invalidate any previous pending clicks.
	m.pendingClickID++
	clickID := m.pendingClickID

	// Detect multi-click (double/triple)
	now := time.Now()
	if now.Sub(m.lastClickTime) <= doubleClickThreshold &&
		abs(x-m.lastClickX) <= clickTolerance &&
		abs(y-m.lastClickY) <= clickTolerance {
		m.clickCount++
	} else {
		m.clickCount = 1
	}
	m.lastClickTime = now
	m.lastClickX = x
	m.lastClickY = y

	// Select the item that was clicked
	m.list.SetSelected(itemIdx)

	// A click on a Copy label acts at once: no selection drag, no delayed click.
	if item, ok := m.list.SelectedItem().(codeBlockCopier); ok {
		if copyCmd := item.CopyCodeBlockAt(x, itemY); copyCmd != nil {
			m.clickCount = 0
			return true, copyCmd
		}
	}

	var cmd tea.Cmd

	switch m.clickCount {
	case 1:
		// Single click - start selection and schedule delayed click action.
		m.mouseDown = true
		m.mouseDownItem = itemIdx
		m.mouseDownX = x
		m.mouseDownY = itemY
		m.mouseDragItem = itemIdx
		m.mouseDragX = x
		m.mouseDragY = itemY

		// Schedule delayed click action (e.g., expansion) after a short delay.
		// If a double-click occurs, the clickID will be invalidated.
		cmd = tea.Tick(doubleClickThreshold, func(t time.Time) tea.Msg {
			return DelayedClickMsg{
				ClickID: clickID,
				ItemIdx: itemIdx,
				X:       x,
				Y:       itemY,
			}
		})
	case 2:
		// Double click - select word (no delayed action)
		m.selectWord(itemIdx, x, itemY)
	case 3:
		// Triple click - select line (no delayed action)
		m.selectLine(itemIdx, itemY)
		m.clickCount = 0 // Reset after triple click
	}

	return true, cmd
}

// HandleDelayedClick handles a delayed single-click action (like expansion).
// It only executes if the click ID matches (i.e., no double-click occurred)
// and no text selection was made (drag to select).
func (m *Chat) HandleDelayedClick(msg DelayedClickMsg) bool {
	// Ignore if this click was superseded by a newer click (double/triple).
	if msg.ClickID != m.pendingClickID {
		return false
	}

	// Don't expand if user dragged to select text.
	if m.HasHighlight() {
		return false
	}

	// Execute the click action (e.g., expansion).
	selectedItem := m.list.SelectedItem()
	if clickable, ok := selectedItem.(list.MouseClickable); ok {
		handled := clickable.HandleMouseClick(ansi.MouseButton1, msg.X, msg.Y)
		// Toggle expansion only when the item signalled it handled the
		// click. Items like AssistantMessageItem only report handled when
		// the click is on their expandable region, so this avoids
		// toggling expansion for clicks outside the clickable area.
		//
		// Agent tool items are the exception: RenderTool ignores
		// ExpandedContent, so a click on them drills into their
		// sub-session instead (handled by ui.go once this returns).
		_, isAgentTool := selectedItem.(*chat.AgentToolMessageItem)
		if handled && !isAgentTool {
			if expandable, ok := selectedItem.(chat.Expandable); ok {
				wasFollowing := m.follow
				if !expandable.ToggleExpanded() {
					m.ScrollToIndex(m.list.Selected())
				}
				if wasFollowing {
					m.ScrollToBottom()
				}
			}
		}
		return handled
	}

	return false
}

// HandleMouseUp handles mouse up events for the chat component.
func (m *Chat) HandleMouseUp(x, y int) bool {
	if !m.mouseDown {
		return false
	}

	m.mouseDown = false
	return true
}

// HandleMouseDrag handles mouse drag events for the chat component.
func (m *Chat) HandleMouseDrag(x, y int) bool {
	if !m.mouseDown {
		return false
	}

	if m.list.Len() == 0 {
		return false
	}

	itemIdx, itemY := m.list.ItemIndexAtPosition(x, y)
	if itemIdx < 0 {
		return false
	}

	m.mouseDragItem = itemIdx
	m.mouseDragX = x
	m.mouseDragY = itemY

	return true
}

// HasHighlight returns whether there is currently highlighted content.
func (m *Chat) HasHighlight() bool {
	startItemIdx, startLine, startCol, endItemIdx, endLine, endCol := m.getHighlightRange()
	return startItemIdx >= 0 && endItemIdx >= 0 && (startLine != endLine || startCol != endCol)
}

// HighlightContent returns the currently highlighted content based on the mouse
// selection. It returns an empty string if no content is highlighted.
func (m *Chat) HighlightContent() string {
	startItemIdx, startLine, startCol, endItemIdx, endLine, endCol := m.getHighlightRange()
	if startItemIdx < 0 || endItemIdx < 0 || startLine == endLine && startCol == endCol {
		return ""
	}

	var sb strings.Builder
	for i := startItemIdx; i <= endItemIdx; i++ {
		item := m.list.ItemAt(i)
		if hi, ok := item.(list.Highlightable); ok {
			startLine, startCol, endLine, endCol := hi.Highlight()
			listWidth := m.list.Width()
			var rendered string
			if rr, ok := item.(list.RawRenderable); ok {
				rendered = rr.RawRender(listWidth)
			} else {
				rendered = item.Render(listWidth)
			}
			sb.WriteString(list.HighlightContent(
				rendered,
				uv.Rect(0, 0, listWidth, lipgloss.Height(rendered)),
				startLine,
				startCol,
				endLine,
				endCol,
			))
			sb.WriteString(strings.Repeat("\n", m.list.Gap()))
		}
	}

	return strings.TrimSpace(sb.String())
}

// ClearMouse clears the current mouse interaction state.
func (m *Chat) ClearMouse() {
	m.mouseDown = false
	m.mouseDownItem = -1
	m.mouseDragItem = -1
	m.lastClickTime = time.Time{}
	m.lastClickX = 0
	m.lastClickY = 0
	m.clickCount = 0
	m.pendingClickID++ // Invalidate any pending delayed click
}

// applyHighlightRange applies the current highlight range to the chat items.
func (m *Chat) applyHighlightRange(idx, selectedIdx int, item list.Item) list.Item {
	if hi, ok := item.(list.Highlightable); ok {
		// Apply highlight
		startItemIdx, startLine, startCol, endItemIdx, endLine, endCol := m.getHighlightRange()
		sLine, sCol, eLine, eCol := -1, -1, -1, -1
		if idx >= startItemIdx && idx <= endItemIdx {
			if idx == startItemIdx && idx == endItemIdx {
				// Single item selection
				sLine = startLine
				sCol = startCol
				eLine = endLine
				eCol = endCol
			} else if idx == startItemIdx {
				// First item - from start position to end of item
				sLine = startLine
				sCol = startCol
				eLine = -1
				eCol = -1
			} else if idx == endItemIdx {
				// Last item - from start of item to end position
				sLine = 0
				sCol = 0
				eLine = endLine
				eCol = endCol
			} else {
				// Middle item - fully highlighted
				sLine = 0
				sCol = 0
				eLine = -1
				eCol = -1
			}
		}

		hi.SetHighlight(sLine, sCol, eLine, eCol)
		return hi.(list.Item)
	}

	return item
}

// getHighlightRange returns the current highlight range.
func (m *Chat) getHighlightRange() (startItemIdx, startLine, startCol, endItemIdx, endLine, endCol int) {
	if m.mouseDownItem < 0 {
		return -1, -1, -1, -1, -1, -1
	}

	downItemIdx := m.mouseDownItem
	dragItemIdx := m.mouseDragItem

	// Determine selection direction
	draggingDown := dragItemIdx > downItemIdx ||
		(dragItemIdx == downItemIdx && m.mouseDragY > m.mouseDownY) ||
		(dragItemIdx == downItemIdx && m.mouseDragY == m.mouseDownY && m.mouseDragX >= m.mouseDownX)

	if draggingDown {
		// Normal forward selection
		startItemIdx = downItemIdx
		startLine = m.mouseDownY
		startCol = m.mouseDownX
		endItemIdx = dragItemIdx
		endLine = m.mouseDragY
		endCol = m.mouseDragX
	} else {
		// Backward selection (dragging up)
		startItemIdx = dragItemIdx
		startLine = m.mouseDragY
		startCol = m.mouseDragX
		endItemIdx = downItemIdx
		endLine = m.mouseDownY
		endCol = m.mouseDownX
	}

	return startItemIdx, startLine, startCol, endItemIdx, endLine, endCol
}

// selectWord selects the word at the given position within an item.
func (m *Chat) selectWord(itemIdx, x, itemY int) {
	item := m.list.ItemAt(itemIdx)
	if item == nil {
		return
	}

	// Get the rendered content for this item
	var rendered string
	if rr, ok := item.(list.RawRenderable); ok {
		rendered = rr.RawRender(m.list.Width())
	} else {
		rendered = item.Render(m.list.Width())
	}

	lines := strings.Split(rendered, "\n")
	if itemY < 0 || itemY >= len(lines) {
		return
	}

	// Adjust x for the item's left padding (border + padding) to get content column.
	// The mouse x is in viewport space, but we need content space for boundary detection.
	offset := chat.MessageLeftPaddingTotal
	contentX := max(x-offset, 0)

	line := ansi.Strip(lines[itemY])
	startCol, endCol := findWordBoundaries(line, contentX)
	if startCol == endCol {
		// No word found at position, fallback to single click behavior
		m.mouseDown = true
		m.mouseDownItem = itemIdx
		m.mouseDownX = x
		m.mouseDownY = itemY
		m.mouseDragItem = itemIdx
		m.mouseDragX = x
		m.mouseDragY = itemY
		return
	}

	// Set selection to the word boundaries (convert back to viewport space).
	// Keep mouseDown true so HandleMouseUp triggers the copy.
	m.mouseDown = true
	m.mouseDownItem = itemIdx
	m.mouseDownX = startCol + offset
	m.mouseDownY = itemY
	m.mouseDragItem = itemIdx
	m.mouseDragX = endCol + offset
	m.mouseDragY = itemY
}

// selectLine selects the entire line at the given position within an item.
func (m *Chat) selectLine(itemIdx, itemY int) {
	item := m.list.ItemAt(itemIdx)
	if item == nil {
		return
	}

	// Get the rendered content for this item
	var rendered string
	if rr, ok := item.(list.RawRenderable); ok {
		rendered = rr.RawRender(m.list.Width())
	} else {
		rendered = item.Render(m.list.Width())
	}

	lines := strings.Split(rendered, "\n")
	if itemY < 0 || itemY >= len(lines) {
		return
	}

	// Get line length (stripped of ANSI codes) and account for padding.
	// SetHighlight will subtract the offset, so we need to add it here.
	offset := chat.MessageLeftPaddingTotal
	lineLen := ansi.StringWidth(lines[itemY])

	// Set selection to the entire line.
	// Keep mouseDown true so HandleMouseUp triggers the copy.
	m.mouseDown = true
	m.mouseDownItem = itemIdx
	m.mouseDownX = 0
	m.mouseDownY = itemY
	m.mouseDragItem = itemIdx
	m.mouseDragX = lineLen + offset
	m.mouseDragY = itemY
}

// findWordBoundaries finds the start and end column of the word at the given column.
// Returns (startCol, endCol) where endCol is exclusive.
func findWordBoundaries(line string, col int) (startCol, endCol int) {
	if line == "" || col < 0 {
		return 0, 0
	}

	i := displaywidth.StringGraphemes(line)
	for i.Next() {
	}

	// Segment the line into words using UAX#29.
	lineCol := 0 // tracks the visited column widths
	lastCol := 0 // tracks the start of the current token
	iter := words.FromString(line)
	for iter.Next() {
		token := iter.Value()
		tokenWidth := displaywidth.String(token)

		graphemeStart := lineCol
		graphemeEnd := lineCol + tokenWidth
		lineCol += tokenWidth

		// If clicked before this token, return the previous token boundaries.
		if col < graphemeStart {
			return lastCol, lastCol
		}

		// Update lastCol to the end of this token for next iteration.
		lastCol = graphemeEnd

		// If clicked within this token, return its boundaries.
		if col >= graphemeStart && col < graphemeEnd {
			// If clicked on whitespace, return empty selection.
			if strings.TrimSpace(token) == "" {
				return col, col
			}
			return graphemeStart, graphemeEnd
		}
	}

	return col, col
}

// abs returns the absolute value of an integer.
func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
