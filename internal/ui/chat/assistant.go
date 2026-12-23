package chat

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/anim"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
)

// assistantMessageTruncateFormat is the text shown when an assistant message is
// truncated in the collapsed state.
const assistantMessageTruncateFormat = "… (%d lines hidden) [click or space to expand]"

// assistantMessageThinkingTruncateFormat is shown above a collapsed
// thinking block. It mirrors assistantMessageTruncateFormat but leads
// with "+" instead of "…" so the fold state (collapsed) reads as a
// distinct marker from the generic tool-output truncation hint, which
// shares assistantMessageTruncateFormat across bash output, file
// content, diffs, and other tool renderers.
const assistantMessageThinkingTruncateFormat = "+ (%d lines hidden) [click or space to expand]"

// assistantMessageTailWindowFormat is shown above a tail-windowed thinking
// block to advertise that earlier lines exist and that the user can
// promote the view to a full expansion. The promotion is wired through
// the existing ToggleExpanded path (click / space) — F5 deliberately
// does not add a new keybinding. Leads with "-" to mark the thinking
// block as expanded (as opposed to "+" for the collapsed state).
const assistantMessageTailWindowFormat = "- %d earlier lines hidden [click or space for full view]"

const codeBlockCopiedMessage = "Code block copied to clipboard"

// codeBlockCopiedDuration is how long a code box button reads "Copied".
const codeBlockCopiedDuration = 1500 * time.Millisecond

// CodeBlockCopiedExpiredMsg tells the UI that a code box button has read
// "Copied" long enough. Seq names the copy that scheduled it, so a copy made
// since keeps its own full duration.
type CodeBlockCopiedExpiredMsg struct {
	ItemID string
	Seq    int
}

// maxCollapsedThinkingHeight defines the maximum height of the thinking
// box in the collapsed state, in lines. When the rendered thinking
// exceeds it, the collapsed box shows only the truncation hint (no
// content preview), keeping the collapsed state a single line.
const maxCollapsedThinkingHeight = 1

// Default copy for a provider-refusal banner. The agent persists only
// the FinishReasonContentFilter reason; the TUI owns this text and
// fills it in when the finish part carries no message/details (the
// normal live path, and restored sessions). Kept here as the single
// source of truth so the render path and tests cannot drift apart.
const (
	refusalTagLabel = "REFUSED"
	refusalTitle    = "Model refused to continue"
	refusalDetails  = "The provider's safety classifier stopped this response before any usable content was produced. Rephrase the request, start a fresh session, or try a different model."
)

// Default copy for the truncated banner. The agent persists only the
// FinishReasonMaxTokens reason; the TUI owns this text. The agent never
// resumes a truncated turn on its own, so the banner tells the user how
// to avoid the cutoff. A cutoff that landed before any reply text was
// produced (see message.IsThinkingTruncated) gets its own title.
const (
	truncatedTagLabel        = "TRUNCATED"
	truncatedTitle           = "Response was cut off by the output token limit"
	thinkingTruncatedTitle   = "Thinking was cut off before a response"
	truncatedDetails         = "The model hit its max output tokens before it finished. Raise max tokens for this model (max_tokens on the model, its variant, or the agent) and ask again."
	thinkingTruncatedDetails = "The model hit its max output tokens while still reasoning, so it never produced a reply. Raise max tokens for this model (max_tokens on the model, its variant, or the agent) and ask again."
)

// maxExpandedThinkingTailLines is the F5 tail-window cap. When the user
// expands a thinking block whose post-glamour line count exceeds this
// threshold, only the last N lines are shown with an affordance line
// indicating how many earlier lines are hidden. Clicking / pressing
// space again promotes the view to a full expansion. The slice is
// taken AFTER glamour render (not before) so fenced code blocks,
// lists, and tables are not torn at arbitrary boundaries.
const maxExpandedThinkingTailLines = 200

// thinkingViewMode is the F5 three-state view machine for the thinking
// block. ToggleExpanded cycles
// collapsed → tail-window → full-expanded → collapsed, skipping the
// tail-window step when the rendered thinking fits within the cap so
// short blocks still toggle in two clicks.
type thinkingViewMode uint8

const (
	thinkingCollapsed thinkingViewMode = iota
	thinkingTailWindow
	thinkingFullExpanded
)

// assistantSection is a per-section render cache for AssistantMessageItem.
// Each section (thinking, content, error) carries its own keys so that
// streaming a section does not invalidate a different — often more
// expensive — section's cached render. srcHash is an FNV-64 of the
// section's source text; extra captures any other state that changes
// the rendered output (e.g. thinkingExpanded, the thinking footer
// inputs). valid disambiguates a real cache hit from the zero value
// when both source text and extras hash to zero. aux carries any
// per-section side data that the caller needs to recover on a hit
// (e.g. the thinking box height for click detection).
type assistantSection struct {
	width   int
	srcHash uint64
	extra   uint64
	out     string
	h       int
	aux     int
	valid   bool
}

// hit reports whether the cache entry matches the requested key.
func (s *assistantSection) hit(width int, srcHash, extra uint64) bool {
	return s.valid && s.width == width && s.srcHash == srcHash && s.extra == extra
}

// store records the rendered output under the given key.
func (s *assistantSection) store(width int, srcHash, extra uint64, out string, aux int) {
	s.width = width
	s.srcHash = srcHash
	s.extra = extra
	s.out = out
	s.h = lipgloss.Height(out)
	s.aux = aux
	s.valid = true
}

// reset drops the cached output.
func (s *assistantSection) reset() {
	*s = assistantSection{}
}

// fnv64 hashes a single string with FNV-64.
func fnv64(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// countLines returns the number of lines in s (i.e. the number of
// newline-separated segments). Equivalent to len(strings.Split(s,
// "\n")) but allocates nothing. See CHARM-1785.
func countLines(s string) int {
	return 1 + strings.Count(s, "\n")
}

// tailLines returns the last n lines of s and the count of hidden
// (earlier) lines. totalLines is the pre-computed line count of s
// (from countLines). It finds the cut point with a bounded backward
// scan so the cost is O(n) in the number of kept lines, not O(L)
// in the total document length. See CHARM-1785.
func tailLines(s string, n, totalLines int) (tail string, hidden int) {
	if n <= 0 {
		return "", totalLines
	}
	if totalLines <= n {
		return s, 0
	}
	// Find the nth newline from the end. The tail starts after it.
	count := 0
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '\n' {
			count++
			if count == n {
				return s[i+1:], totalLines - n
			}
		}
	}
	return s, 0
}

// fnvFields hashes a list of byte fields with length-prefix framing
// so that no concatenation collision can occur between distinct
// field tuples (a NUL inside one field cannot impersonate a
// boundary between two fields). Each field is preceded by its
// length encoded as 8 bytes little-endian.
func fnvFields(fields ...[]byte) uint64 {
	h := fnv.New64a()
	var lenBuf [8]byte
	for _, f := range fields {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(f)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(f)
	}
	return h.Sum64()
}

// AssistantMessageItem represents an assistant message in the chat UI.
//
// This item includes thinking, and the content but does not include the tool calls.
type AssistantMessageItem struct {
	*list.Versioned
	*highlightableMessageItem
	*cachedMessageItem
	*focusableMessageItem

	message           *message.Message
	sty               *styles.Styles
	anim              *anim.Anim
	thinkingViewMode  thinkingViewMode
	thinkingBoxHeight int // Tracks the rendered thinking box height for click detection.

	// NOTE: The zero value shows the body, which non-chat consumers want.
	summaryFolded   bool
	showTranslation bool

	// NOTE: Set for a summary whose run is gone before it finished; it will never stream again.
	summaryInterrupted bool

	// Incremental FNV-64a hash of the thinking text. Avoids
	// re-hashing the entire accumulated text on every streaming
	// tick. thinkingHashSample holds a short prefix of the hashed
	// text so we can detect divergence (e.g. a user retry that
	// rewrites the thinking from scratch) without re-hashing the
	// whole thing. See CHARM-1785.
	thinkingHash       uint64
	thinkingHashLen    int
	thinkingHashSample string

	// Per-section render caches. Splitting these out means content
	// streaming does not invalidate the (often expensive) thinking
	// render, and vice versa.
	thinkingSec assistantSection
	contentSec  assistantSection
	errorSec    assistantSection

	// reply renders the assistant content body, drawing fenced code
	// blocks as code boxes. Its prose goes through the "stable prefix"
	// glamour cache so each streaming flush only re-renders the
	// trailing partial. F8 of
	// docs/notes/2026-05-12-chat-rendering-perf.md. See
	// streaming_markdown.go for the full algorithm.
	reply replyMarkdown

	// contentTop is the row of the content body within RawRender's
	// output, which sits below the thinking section when there is one.
	contentTop int

	// copiedSeq counts the code block copies of this item.
	copiedSeq int

	// streamingThinking applies the same stable-prefix caching to
	// the thinking/reasoning section. Without this, every streaming
	// delta forces a full glamour re-render of the entire accumulated
	// thinking text, which burns CPU and starves the terminal emulator
	// during long reasoning traces.
	streamingThinking streamingMarkdown
	thinkingRows      map[string]string
}

var _ Expandable = (*AssistantMessageItem)(nil)

// NewAssistantMessageItem creates a new AssistantMessageItem for a message
// whose run is still active.
func NewAssistantMessageItem(sty *styles.Styles, message *message.Message) MessageItem {
	return newAssistantMessageItem(sty, message, true)
}

// newAssistantMessageItem is NewAssistantMessageItem for a message whose run
// may be gone, as ExtractMessageItems reports it. A summary left unfinished by
// a run that is gone was interrupted, for example by a crash mid-compaction.
func newAssistantMessageItem(sty *styles.Styles, message *message.Message, runActive bool) *AssistantMessageItem {
	v := list.NewVersioned()
	a := &AssistantMessageItem{
		Versioned:                v,
		highlightableMessageItem: defaultHighlighter(sty, v),
		cachedMessageItem:        &cachedMessageItem{},
		focusableMessageItem:     newFocusableMessageItem(v),
		message:                  message,
		sty:                      sty,
		summaryInterrupted:       message.IsSummaryMessage && !message.IsFinished() && !runActive,
	}

	a.anim = anim.New(anim.Settings{
		ID:          a.ID(),
		Size:        15,
		GradColorA:  sty.WorkingGradFromColor,
		GradColorB:  sty.WorkingGradToColor,
		LabelColor:  sty.WorkingLabelColor,
		CycleColors: true,
		Suffix: func() string {
			return common.Elapsed()
		},
		SuffixColor: sty.WorkingTimerColor,
	})
	return a
}

// StartAnimation starts the assistant message animation if it should be spinning.
func (a *AssistantMessageItem) StartAnimation() tea.Cmd {
	if !a.isSpinning() {
		return nil
	}
	return a.anim.Start()
}

// Animate progresses the assistant message animation if it should be spinning.
func (a *AssistantMessageItem) Animate(msg anim.StepMsg) tea.Cmd {
	if !a.isSpinning() {
		return nil
	}
	// Bump the F6 list-cache version so the next draw re-renders
	// this item: a spinner tick mutates anim's internal frame
	// counter, which changes the rendered output but is invisible
	// to the per-section content hashes. Without the bump the
	// list cache would serve the previously rendered frame
	// indefinitely and the spinner would appear frozen.
	a.Bump()
	return a.anim.Animate(msg)
}

// Animating implements [Animatable].
func (a *AssistantMessageItem) Animating() bool {
	return a.isSpinning()
}

// AdvanceFrame advances the animation by one frame without scheduling a new
// tick. Called by a parent container that drives the tick centrally.
func (a *AssistantMessageItem) AdvanceFrame() {
	if !a.isSpinning() {
		return
	}
	a.anim.AdvanceFrame()
	a.Bump()
}

// ID implements MessageItem.
func (a *AssistantMessageItem) ID() string {
	return a.message.ID
}

// Message returns the underlying message this item renders, letting
// callers inspect step-level details (tool calls, finish state, token
// counts) the rendered view does not expose directly.
func (a *AssistantMessageItem) Message() *message.Message {
	return a.message
}

// SetShowTranslation implements [TranslationShowable]. The content and
// prefix caches both key on the displayed text, leaving thinking intact.
func (a *AssistantMessageItem) SetShowTranslation(show bool) {
	if a.showTranslation == show {
		return
	}
	a.showTranslation = show
	a.Bump()
}

func (a *AssistantMessageItem) SetTranslation(text string) {
	msg := *a.message
	msg.Translation = text
	a.message = &msg
	a.Bump()
}

func (a *AssistantMessageItem) displayText() string {
	return a.message.DisplayText(a.showTranslation)
}

// RawRender implements [MessageItem].
func (a *AssistantMessageItem) RawRender(width int) string {
	cappedWidth := cappedMessageWidth(width)
	if a.message.IsSummaryMessage {
		return a.renderSummary(cappedWidth)
	}

	var spinner string
	if a.isSpinning() {
		spinner = a.renderSpinning()
	}

	content, height := a.renderMessageContent(cappedWidth)
	highlightedContent := a.renderHighlighted(content, cappedWidth, height)
	if spinner != "" {
		if highlightedContent == "" {
			return spinner
		}
		return highlightedContent + "\n\n" + spinner
	}

	return highlightedContent
}

// Render implements MessageItem.
func (a *AssistantMessageItem) Render(width int) string {
	// NOTE: Spinner frames and live selections are not part of the cache key.
	useCache := !a.isSpinning() && !a.isHighlighted()
	var key uint64
	if useCache {
		key = a.prefixCacheKey(cappedMessageWidth(width))
		if cached, ok := a.getCachedPrefixedRender(width, key); ok {
			return cached
		}
	}
	style := a.sty.Messages.AssistantBlurred
	if a.focused {
		style = a.sty.Messages.AssistantFocused
	}
	prefix := style.Render()
	rendered := a.RawRender(width)
	var buf strings.Builder
	buf.Grow(len(rendered) + len(prefix)*countLines(rendered))
	for line := range strings.SplitAfterSeq(rendered, "\n") {
		buf.WriteString(prefix)
		buf.WriteString(line)
	}
	out := buf.String()
	if useCache {
		a.setCachedPrefixedRender(out, width, key)
	}
	return out
}

// prefixCacheKey builds the F3 prefixed-render cache key. We pack the
// focus bit into bit 0 and a fingerprint of the section caches into
// the upper bits, so any change to a sub-section's source text or
// extras forces the prefix cache to miss without needing an explicit
// drop. cappedWidth is included so a cached prefix never survives a
// section-cache miss caused by a width change. The finish reason is
// folded in too because it controls the composition of
// renderMessageContent (e.g. appending the constant "Canceled"
// string) — that decision lives outside any section's own hash.
func (a *AssistantMessageItem) prefixCacheKey(cappedWidth int) uint64 {
	thinkSrc, thinkExtra := a.thinkingKey()
	contentSrc, contentExtra := a.contentKey()
	errSrc, errExtra := a.errorKey()
	h := fnv.New64a()
	var buf [8]byte
	writeU64 := func(v uint64) {
		for i := range 8 {
			buf[i] = byte(v >> (8 * i))
		}
		_, _ = h.Write(buf[:])
	}
	writeU64(uint64(cappedWidth))
	writeU64(thinkSrc)
	writeU64(thinkExtra)
	writeU64(contentSrc)
	writeU64(contentExtra)
	writeU64(errSrc)
	writeU64(errExtra)
	writeU64(a.compositionKey())
	fingerprint := h.Sum64()
	var focusBit uint64
	if a.focused {
		focusBit = 1
	}
	return (fingerprint &^ 1) | focusBit
}

// compositionKey hashes the inputs to renderMessageContent's structural
// decisions (which sections to include, whether to append the
// constant "Canceled" footer) so that flipping IsFinished or the
// finish reason invalidates the prefix cache even when no section's
// own source text changed.
func (a *AssistantMessageItem) compositionKey() uint64 {
	var finishedFlag, foldedFlag byte
	var reason string
	if a.message.IsFinished() {
		finishedFlag = 1
		reason = string(a.message.FinishReason())
	}
	if a.summaryFolded {
		foldedFlag = 1
	}
	// Length-prefixed framing keeps the flags and the reason string from
	// blending into one another.
	return fnvFields([]byte{finishedFlag, foldedFlag}, []byte(reason))
}

// renderMessageContent renders the message content including thinking, main
// content, and finish reason. Each section is served from its own cache;
// only the section whose source text or extras changed since the last
// render is recomputed.
func (a *AssistantMessageItem) renderMessageContent(width int) (string, int) {
	var messageParts []string
	thinking := strings.TrimSpace(a.message.ReasoningContent().Thinking)
	content := strings.TrimSpace(a.displayText())

	a.contentTop = 0
	if thinking != "" {
		messageParts = append(messageParts, a.cachedThinking(width))
		// NOTE: The blank separator row below the thinking section is part of the offset.
		a.contentTop = a.thinkingSec.h + 1
	}

	if content != "" {
		if thinking != "" {
			messageParts = append(messageParts, "")
		}
		messageParts = append(messageParts, a.cachedContent(width))
	}

	if a.message.IsFinished() {
		switch {
		case a.message.FinishReason() == message.FinishReasonCanceled:
			messageParts = append(messageParts, a.sty.Messages.AssistantCanceled.Render("Canceled"))
		case a.message.IsErrorLike(), a.message.IsTruncated():
			messageParts = append(messageParts, a.cachedError(width))
		}
	}

	out := strings.Join(messageParts, "\n")
	return out, lipgloss.Height(out)
}

// thinkingKey returns the (srcHash, extra) cache key components for the
// thinking section. extra folds in everything other than the raw
// thinking text that affects the rendered output: the view mode
// (collapsed / tail-window / full) and the footer state (which
// depends on IsThinking, ToolCalls, and ThinkingDuration).
//
// The source hash is computed incrementally: during streaming the
// thinking text only grows by appending, so we continue the FNV-64a
// hash from the saved state rather than re-hashing the entire
// accumulated text. See CHARM-1785.
func (a *AssistantMessageItem) thinkingKey() (uint64, uint64) {
	thinking := a.message.ReasoningContent().Thinking
	srcHash := a.thinkingHashIncremental(thinking)

	showFooter := !a.message.IsThinking() || len(a.message.ToolCalls()) > 0
	var durationStr string
	if showFooter {
		duration := a.message.ThinkingDuration()
		if duration.String() != "0s" {
			durationStr = duration.String()
		}
	}
	var footer byte
	if showFooter {
		footer = 1
	}
	// Length-prefixed framing avoids any delimiter collision between
	// the flag bytes and the duration string. The view mode is folded
	// in so that toggling collapsed ↔ tail-window ↔ full invalidates
	// only the thinking section, not content/error.
	extra := fnvFields([]byte{byte(a.thinkingViewMode), footer}, []byte(durationStr))
	return srcHash, extra
}

// thinkingHashIncremental returns the FNV-64a hash of thinking,
// continuing from the saved state when thinking is a prefix-extension
// of the previously hashed text. Falls back to a full re-hash when
// the text shrinks or diverges (e.g. user retried the turn).
func (a *AssistantMessageItem) thinkingHashIncremental(thinking string) uint64 {
	// Detect divergence: if the saved sample no longer matches the
	// start of the current text, the content was rewritten (retry)
	// and we must re-hash from scratch.
	sampleLen := min(len(thinking), 64)
	if a.thinkingHashLen > 0 && len(thinking) >= a.thinkingHashLen &&
		thinking[:sampleLen] == a.thinkingHashSample {
		// Fast path: continue hashing from saved state.
		h := a.thinkingHash
		for i := a.thinkingHashLen; i < len(thinking); i++ {
			h ^= uint64(thinking[i])
			h *= 1099511628211
		}
		a.thinkingHash = h
		a.thinkingHashLen = len(thinking)
		return h
	}
	// Full re-hash (first call, or text diverged/shrank).
	h := fnv64(thinking)
	a.thinkingHash = h
	a.thinkingHashLen = len(thinking)
	a.thinkingHashSample = thinking[:sampleLen]
	return h
}

// contentKey returns the (srcHash, extra) cache key components for the
// main content section.
func (a *AssistantMessageItem) contentKey() (uint64, uint64) {
	return fnv64(a.displayText()), uint64(a.reply.copied)
}

// errorKey returns the (srcHash, extra) cache key components for the
// error / refusal section. Returns (0, 0) when no error-like finish
// is present so the cache stays a no-op for normal messages.
func (a *AssistantMessageItem) errorKey() (uint64, uint64) {
	if !a.message.IsFinished() || (!a.message.IsErrorLike() && !a.message.IsTruncated()) {
		return 0, 0
	}
	finishPart := a.message.FinishPart()
	if finishPart == nil {
		return 0, 0
	}
	// Length-prefixed framing prevents Message+Details collisions
	// between distinct (Message, Details) tuples that would
	// otherwise concatenate to the same byte sequence. Fold the
	// reason in so ERROR vs REFUSED banners never share a cache slot.
	return fnvFields([]byte(finishPart.Reason), []byte(finishPart.Message), []byte(finishPart.Details)), 0
}

// cachedThinking returns the rendered thinking section, computing and
// caching it on miss. The thinking-box height (used for click target
// detection) is preserved across hits via assistantSection.aux so the
// cached path never desyncs click detection.
func (a *AssistantMessageItem) cachedThinking(width int) string {
	srcHash, extra := a.thinkingKey()
	if a.thinkingSec.hit(width, srcHash, extra) {
		a.thinkingBoxHeight = a.thinkingSec.aux
		return a.thinkingSec.out
	}
	out := a.renderThinking(a.message.ReasoningContent().Thinking, width)
	a.thinkingSec.store(width, srcHash, extra, out, a.thinkingBoxHeight)
	return out
}

// cachedContent returns the rendered content section.
func (a *AssistantMessageItem) cachedContent(width int) string {
	srcHash, extra := a.contentKey()
	if a.contentSec.hit(width, srcHash, extra) {
		return a.contentSec.out
	}
	out := a.renderMarkdown(a.displayText(), width)
	a.contentSec.store(width, srcHash, extra, out, 0)
	return out
}

// cachedError returns the rendered error section.
func (a *AssistantMessageItem) cachedError(width int) string {
	srcHash, extra := a.errorKey()
	if a.errorSec.hit(width, srcHash, extra) {
		return a.errorSec.out
	}
	out := a.renderError(width)
	a.errorSec.store(width, srcHash, extra, out, 0)
	return out
}

// NOTE: Window after Markdown layout so a cut never changes block parsing.
func (a *AssistantMessageItem) renderThinking(thinking string, width int) string {
	contentWidth := max(1, width-a.sty.Messages.ThinkingBox.GetPaddingLeft())
	renderer := common.QuietMarkdownRenderer(a.sty, contentWidth)
	var rendered string
	if a.message.IsFinished() {
		rendered = a.streamingThinking.RenderFinished(thinking, contentWidth, renderer)
	} else {
		rendered = a.streamingThinking.Render(thinking, contentWidth, renderer)
	}
	rendered = strings.TrimSpace(rendered)

	// Count lines and, for the windowed view modes, slice the tail
	// WITHOUT splitting the entire rendered document. Splitting a
	// 1200-line render just to keep the last 10 lines is O(n) per
	// tick; tailLines finds the cut point with a bounded backward
	// scan. See CHARM-1785.
	var lines []string
	var totalLines int
	switch a.thinkingViewMode {
	case thinkingCollapsed:
		totalLines = countLines(rendered)
		if totalLines > maxCollapsedThinkingHeight {
			hint := a.sty.Messages.ThinkingTruncationHint.Render(
				fmt.Sprintf(assistantMessageThinkingTruncateFormat, totalLines),
			)
			lines = []string{hint}
		} else {
			lines = strings.Split(rendered, "\n")
		}
	case thinkingTailWindow:
		totalLines = countLines(rendered)
		if totalLines > maxExpandedThinkingTailLines {
			tail, hidden := tailLines(rendered, maxExpandedThinkingTailLines, totalLines)
			hint := a.sty.Messages.ThinkingTruncationHint.Render(
				fmt.Sprintf(assistantMessageTailWindowFormat, hidden),
			)
			lines = append([]string{hint, ""}, strings.Split(tail, "\n")...)
		} else {
			lines = strings.Split(rendered, "\n")
		}
	default:
		lines = strings.Split(rendered, "\n")
	}

	result := a.renderThinkingRows(lines, width, contentWidth)
	a.thinkingBoxHeight = lipgloss.Height(result)

	var footer string
	if !a.message.IsThinking() || len(a.message.ToolCalls()) > 0 {
		a.thinkingRows = nil
		duration := a.message.ThinkingDuration()
		if duration.String() != "0s" {
			footer = a.sty.Messages.ThinkingFooterTitle.Render("Thought · ") +
				a.sty.Messages.ThinkingFooterDuration.Render(duration.String())
		}
	}

	if footer != "" {
		result += "\n\n" + footer
	}

	return result
}

// NOTE: Key by styled text, not position, so a sliding tail reuses its rows.
func (a *AssistantMessageItem) renderThinkingRows(lines []string, width, contentWidth int) string {
	if a.thinkingSec.width != width {
		a.thinkingRows = nil
	}
	base := list.ToStyle(a.sty.Messages.ThinkingBox)
	indent := strings.Repeat(" ", max(0, width-contentWidth))
	rows := make(map[string]string, len(lines))
	for i, line := range lines {
		row, ok := a.thinkingRows[line]
		if !ok {
			row, ok = rows[line]
		}
		if !ok {
			// NOTE: Glamour already wraps prose, but hints and code can overflow.
			text := line
			if ansi.StringWidth(text) > contentWidth {
				text = ansi.Wrap(text, contentWidth, "")
				text = strings.ReplaceAll(text, "\n", "\n"+indent)
			}
			row = common.RenderSurface(width, countLines(text), base, indent+text)
		}
		rows[line] = row
		lines[i] = row
	}
	a.thinkingRows = rows
	return strings.Join(lines, "\n")
}

// renderMarkdown renders content as markdown. F8 routes the prose
// through reply, which caches the glamour render of a "stable
// prefix" so each streaming flush only re-renders the trailing
// partial. The streaming cache invalidates itself on width change
// and on any content that is not a prefix-extension of the
// previously rendered content (e.g. user retried the turn), and
// falls back to a full render whenever boundary detection has the
// slightest doubt — see findSafeMarkdownBoundary.
func (a *AssistantMessageItem) renderMarkdown(content string, width int) string {
	renderer := common.MarkdownRenderer(a.sty, width)
	return a.reply.Render(a.sty, content, width, renderer, a.message.IsFinished())
}

func (a *AssistantMessageItem) renderSpinning() string {
	if a.message.IsThinking() {
		a.anim.SetLabel("Thinking")
	}
	return a.anim.Render()
}

// renderError renders an error, provider-refusal or truncation banner.
func (a *AssistantMessageItem) renderError(width int) string {
	finishPart := a.message.FinishPart()
	tagLabel := "ERROR"
	titleText := finishPart.Message
	detailsText := finishPart.Details
	switch {
	case finishPart.Reason == message.FinishReasonContentFilter:
		tagLabel = refusalTagLabel
		titleText = cmp.Or(titleText, refusalTitle)
		detailsText = cmp.Or(detailsText, refusalDetails)
	case a.message.IsThinkingTruncated():
		tagLabel = truncatedTagLabel
		titleText = cmp.Or(titleText, thinkingTruncatedTitle)
		detailsText = cmp.Or(detailsText, thinkingTruncatedDetails)
	case a.message.IsTruncated():
		tagLabel = truncatedTagLabel
		titleText = cmp.Or(titleText, truncatedTitle)
		detailsText = cmp.Or(detailsText, truncatedDetails)
	}
	errTag := a.sty.Messages.ErrorTag.Render(tagLabel)
	truncated := ansi.Truncate(titleText, width-2-lipgloss.Width(errTag), "...")
	title := fmt.Sprintf("%s %s", errTag, a.sty.Messages.ErrorTitle.Render(truncated))
	if detailsText == "" {
		return title
	}
	details := a.sty.Messages.ErrorDetails.Width(width - 2).Render(detailsText)
	return fmt.Sprintf("%s\n\n%s", title, details)
}

// isSpinning returns true if the assistant message is still generating.
func (a *AssistantMessageItem) isSpinning() bool {
	if a.message.IsSummaryMessage {
		return !a.message.IsFinished() && !a.summaryInterrupted
	}
	isThinking := a.message.IsThinking()
	isFinished := a.message.IsFinished()
	hasContent := strings.TrimSpace(a.displayText()) != ""
	hasToolCalls := len(a.message.ToolCalls()) > 0
	return (isThinking || !isFinished) && !hasContent && !hasToolCalls
}

// SetMessage is used to update the underlying message. Only the
// sub-section caches whose source text or extras changed are
// invalidated; the others survive and serve cache hits on the next
// RawRender.
func (a *AssistantMessageItem) SetMessage(msg *message.Message) tea.Cmd {
	wasSpinning := a.isSpinning()
	a.message = msg
	// Bump the F6 version even if the underlying *message.Message
	// pointer is identical: callers may have mutated the message in
	// place (delta append) and we cannot tell from here. The
	// per-section caches dedupe identical content via FNV-64 hashes,
	// so a redundant bump only costs one list-cache repopulation.
	a.Bump()
	// The prefix cache is keyed by a fingerprint that includes every
	// section's source hash, so an unchanged section keeps its prefix
	// cache valid while a changed section forces a miss naturally.
	// Section caches themselves are content-keyed, so they do not
	// need an explicit drop here either.
	if !wasSpinning && a.isSpinning() {
		return a.StartAnimation()
	}
	return nil
}

// Finished implements list.Item. The assistant message is freezable
// once the message reports IsFinished() and is no longer spinning
// (no animation tick remains pending). Streaming tail animation is
// caught by isSpinning, so freezing only kicks in once the turn is
// fully terminal. The list cache invalidates the entry on the next
// version bump if anything (focus, highlight, expansion) changes.
func (a *AssistantMessageItem) Finished() bool {
	return (a.message.IsFinished() || a.summaryInterrupted) && !a.isSpinning()
}

// clearCache drops every cached render for this item, including the
// per-section caches. Shadows the embedded cachedMessageItem.clearCache
// so ClearItemCaches (style change) wipes the section caches too.
// F8: also drop the streaming-markdown stable-prefix cache because
// the cached glamour render embeds the OLD style's ANSI sequences
// and is no longer visually consistent with the new style.
func (a *AssistantMessageItem) clearCache() {
	a.cachedMessageItem.clearCache()
	a.thinkingSec.reset()
	a.thinkingRows = nil
	a.contentSec.reset()
	a.errorSec.reset()
	a.reply.Reset()
	a.streamingThinking.Reset()
	a.thinkingHash = 0
	a.thinkingHashLen = 0
	a.thinkingHashSample = ""
}

// ToggleExpanded advances the F5 thinking view-mode cycle and returns
// whether the item is now in any expanded state (tail-window or full).
// The cycle is collapsed → tail-window → full → collapsed, with the
// tail-window step skipped when the rendered thinking fits within
// maxExpandedThinkingTailLines so short blocks remain a two-click
// toggle. Both the thinking section cache and the F3 prefix cache
// fold thinkingViewMode into their keys, so no explicit invalidation
// is required here.
//
// When the message carries no thinking text the toggle is a no-op:
// there is nothing to expand, and mutating the view mode would
// thrash the thinking-section cache key for no visible benefit.
func (a *AssistantMessageItem) ToggleExpanded() bool {
	if a.message.IsSummaryMessage {
		return a.toggleSummaryFolded()
	}
	if strings.TrimSpace(a.message.ReasoningContent().Thinking) == "" {
		return a.thinkingViewMode != thinkingCollapsed
	}
	switch a.thinkingViewMode {
	case thinkingCollapsed:
		if a.tailWindowWouldTruncate() {
			a.thinkingViewMode = thinkingTailWindow
		} else {
			a.thinkingViewMode = thinkingFullExpanded
		}
	case thinkingTailWindow:
		a.thinkingViewMode = thinkingFullExpanded
	case thinkingFullExpanded:
		a.thinkingViewMode = thinkingCollapsed
	}
	// View-mode changes alter the windowing slice applied after
	// glamour render. The streaming prefix cache may have been
	// seeded under a different slice regime, and glued renders are
	// not byte-identical to monolithic ones. Drop the prefix cache
	// so the next render is clean.
	a.streamingThinking.Reset()
	a.Bump()
	return a.thinkingViewMode != thinkingCollapsed
}

// tailWindowWouldTruncate reports whether the current thinking text
// is long enough that the tail-window step is worth inserting into
// the toggle cycle. We use a cheap source-text logical-line count
// as the heuristic rather than peeking into the cache: the cache
// may be populated in collapsed state (where its height is bounded
// by maxCollapsedThinkingHeight and tells us nothing about the
// underlying length), and re-running glamour just to count lines
// would defeat the cache. The heuristic can over-trigger (a source
// with many short lines may wrap to fewer than N lines), in which
// case the tail-window render is visually identical to full and
// the cycle costs the user one extra toggle — preferred over the
// alternative of failing to show the affordance on a genuinely
// long block.
//
// Logical line count is `1 + newlineCount` (a string with no
// newlines is one line). Comparing newline count alone introduced
// an off-by-one that let a source whose post-newline-split length
// equalled the cap skip the tail-window step.
func (a *AssistantMessageItem) tailWindowWouldTruncate() bool {
	lineCount := 1 + strings.Count(a.message.ReasoningContent().Thinking, "\n")
	return lineCount > maxExpandedThinkingTailLines
}

// HandleMouseClick implements MouseClickable. It signals (via a true return)
// that the click lies on the thinking box so the caller can invoke
// [AssistantMessageItem.ToggleExpanded] through the generic [Expandable]
// path. Toggling here directly would double-toggle because the caller always
// runs the generic path after a handled click.
func (a *AssistantMessageItem) HandleMouseClick(btn ansi.MouseButton, x, y int) bool {
	if btn != ansi.MouseLeft {
		return false
	}
	if a.message.IsSummaryMessage {
		return y == 0
	}
	// Only the thinking box is clickable; other regions of the assistant
	// message should not trigger expansion.
	return a.thinkingBoxHeight > 0 && y < a.thinkingBoxHeight
}

// CopyCodeBlockAt returns the command that copies the code block whose Copy
// label sits at (x, y) in item coordinates, or nil when the point misses.
func (a *AssistantMessageItem) CopyCodeBlockAt(x, y int) tea.Cmd {
	number, ok := a.reply.CopyTargetAt(y-a.contentTop, x-MessageLeftPaddingTotal)
	if !ok {
		return nil
	}
	return a.copyCodeBlock(number)
}

// copyCodeBlock copies the numbered code block and flips its button to
// "Copied" until the returned command's message turns it back. It returns nil
// when the item has no such block.
func (a *AssistantMessageItem) copyCodeBlock(number int) tea.Cmd {
	// NOTE: A folded summary still holds its last expanded layout.
	if a.summaryFolded {
		return nil
	}
	code, ok := a.reply.codeBlock(number)
	if !ok {
		return nil
	}
	a.copiedSeq++
	a.reply.copied = number
	a.Bump()
	return tea.Batch(
		common.CopyToClipboard(code, codeBlockCopiedMessage),
		expireCodeBlockCopied(a.ID(), a.copiedSeq),
	)
}

func expireCodeBlockCopied(itemID string, seq int) tea.Cmd {
	return tea.Tick(codeBlockCopiedDuration, func(time.Time) tea.Msg {
		return CodeBlockCopiedExpiredMsg{ItemID: itemID, Seq: seq}
	})
}

// ExpireCodeBlockCopied turns the "Copied" button back into "Copy N", unless a
// later copy has replaced the one that scheduled this.
func (a *AssistantMessageItem) ExpireCodeBlockCopied(seq int) {
	if seq != a.copiedSeq || a.reply.copied == 0 {
		return
	}
	a.reply.copied = 0
	a.Bump()
}

// HandleKeyEvent implements KeyEventHandler.
func (a *AssistantMessageItem) HandleKeyEvent(key tea.KeyMsg) (bool, tea.Cmd) {
	k := key.String()
	if k == "c" || k == "y" {
		text := a.displayText()
		return true, common.CopyToClipboard(text, "Message copied to clipboard")
	}
	if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
		if cmd := a.copyCodeBlock(int(k[0] - '0')); cmd != nil {
			return true, cmd
		}
	}
	return false, nil
}
