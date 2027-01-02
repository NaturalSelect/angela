package model

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
)

// narrowWidthBreakpoint is the width below which one-line chrome starts
// dropping optional fields.
const narrowWidthBreakpoint = 80

// turnStatusSeparator joins the fields of the status line.
const turnStatusSeparator = " · "

// turnState holds what the turn status line reports. It is plain state
// embedded in [UI], not a model of its own.
type turnState struct {
	// isCanceling tracks whether the user has pressed escape once to cancel.
	isCanceling bool

	// retryStatus is the in-progress provider retry to show on the turn
	// status line, if any. Nil when no retry has been reported for the
	// turn currently running.
	retryStatus *retryStatus

	// activeTool is the running time of the tool call last observed by
	// observeToolCall, used to flag a slow tool or MCP call on the turn
	// status line. Nil until this turn's first tool call is seen.
	activeTool *toolTiming

	// Turn status spinner, animated for as long as the agent is busy.
	turnSpinner    spinner.Model
	turnIsSpinning bool
}

// maxActivityTargetWidth caps the tool target so a long shell command cannot
// crowd out every metric behind it.
const maxActivityTargetWidth = 32

// renderTurnStatus renders the single authoritative runtime line: what the
// agent is doing, how long it has taken, what it cost, and how to stop it.
//
// It reads memoized state only and must never probe the workspace: this runs
// on every frame, and the probes behind the workspace may block.
func (m *UI) renderTurnStatus(width int) string {
	if width <= 0 || !m.hasSession() {
		return ""
	}
	if !m.isSessionWorking() {
		return m.renderIdleStatus(width)
	}

	spinner := m.com.Styles.TurnStatus.Spinner.Render(m.turnSpinnerFrame())
	fields := m.busyStatusFields()
	hint := m.renderTurnHint()

	return joinStatusLine(m.com.Styles, spinner, fields, hint, width)
}

// NOTE: isSessionWorking is wider than isSessionBusy. A background agent
// outlives the turn that launched it, so the session keeps working after the
// turn ends. Only what acts on the turn itself, such as esc, stays on
// isSessionBusy.
func (m *UI) isSessionWorking() bool {
	return m.isSessionBusy() || m.backgroundAgentsCache.val > 0
}

// turnSpinnerFrame returns the current spinner glyph, falling back to a static
// icon when the animation tick isn't running.
func (m *UI) turnSpinnerFrame() string {
	if m.turnIsSpinning {
		return ansi.Strip(m.turnSpinner.View())
	}
	return styles.SpinnerIcon
}

// syncTurnSpinner starts the status spinner when a turn begins and stops it
// when the turn ends, returning the tick that drives the animation. It is a
// no-op while the spinner already matches the busy state, which is what keeps
// a second tick chain from starting.
func (m *UI) syncTurnSpinner() tea.Cmd {
	working := m.isSessionWorking()
	if working == m.turnIsSpinning {
		return nil
	}
	m.turnIsSpinning = working
	if !working {
		m.stopTurnSpinner()
		return nil
	}
	return m.turnSpinner.Tick
}

// stopTurnSpinner marks the turn as over.
func (m *UI) stopTurnSpinner() {
	m.turnIsSpinning = false
}

// busyStatusFields builds the busy-state fields in drop order: the last entry
// is sacrificed first when the line doesn't fit.
func (m *UI) busyStatusFields() []string {
	t := m.com.Styles

	fields := []string{t.TurnStatus.Activity.Render(m.currentActivity())}

	if elapsed := common.Elapsed(); elapsed != "" {
		fields = append(fields, t.TurnStatus.Field.Render(elapsed))
	}
	if done, total, ok := todoProgress(m.session.Todos); ok {
		fields = append(fields, t.TurnStatus.Field.Render(fmt.Sprintf("%s%d/%d", styles.TodoCompletedIcon, done, total)))
	}
	if usage := m.tokenUsageField(); usage != "" {
		fields = append(fields, t.TurnStatus.Field.Render(usage))
	}
	if cost := formatCost(m.session.Cost); cost != "" {
		fields = append(fields, t.TurnStatus.Field.Render(cost))
	}
	if m.promptQueue > 0 {
		fields = append(fields, t.TurnStatus.Field.Render(fmt.Sprintf("⋯%d queued", m.promptQueue)))
	}

	return fields
}

func (m *UI) remoteTurnMetrics() remote.TurnStatus {
	if m.state != uiChat || !m.hasSession() {
		return remote.TurnStatus{}
	}
	done, total, _ := todoProgress(m.session.Todos)
	return remote.TurnStatus{
		Usage:      chat.RemoteActivityText(m.tokenUsageField()),
		Cost:       formatCost(m.session.Cost),
		Queued:     m.promptQueue,
		Escape:     string(m.cancelAction()),
		TodosDone:  done,
		TodosTotal: total,
	}
}

// NOTE: Ticks reuse cached counters to avoid walking todos on every frame.
func (m *UI) remoteTurnTick() *remote.TurnStatus {
	turn := m.control.turn
	if turn.Escape == string(cancelConfirm) {
		turn.Escape = string(m.cancelAction())
	}
	return m.remoteTurn(turn, false)
}

func (m *UI) remoteTurn(turn remote.TurnStatus, force bool) *remote.TurnStatus {
	if m.state == uiChat && m.hasSession() && m.isSessionBusy() {
		turn.Elapsed = common.Elapsed()
	}
	if !force && turn == m.control.turn {
		return nil
	}
	m.control.turn = turn
	return &turn
}

// currentActivity names what the agent is doing right now.
func (m *UI) currentActivity() string {
	return m.activityLabel(true)
}

func (m *UI) activityLabel(showRetryReason bool) string {
	if !m.isSessionBusy() {
		if n := m.backgroundAgentsCache.val; n > 0 {
			return backgroundActivity(n)
		}
	}
	if label := m.retryActivity(showRetryReason); label != "" {
		return label
	}
	tc, ok := m.chat.LastPendingTool()
	if !ok {
		if running := runningTime(thinkingStart(m.session)); running != "" {
			return "Thinking (" + running + ")"
		}
		return "Thinking"
	}
	label := tc.Name
	if target := chat.ToolCallTarget(tc, maxActivityTargetWidth); target != "" {
		label += " " + target
	}
	if slow := m.toolSlowness(tc); slow != "" {
		label += " (" + slow + ")"
	}
	return label
}

func backgroundActivity(running int) string {
	if running == 1 {
		return "1 background agent running"
	}
	return fmt.Sprintf("%d background agents running", running)
}

// retryStatus tracks an in-progress provider retry so the turn-status
// line can show it instead of a silent pause. It has no explicit
// "resolved" counterpart: retryActivity stops reporting it once the
// announced delay elapses, since by then the retried request is
// indistinguishable from ordinary thinking time.
type retryStatus struct {
	sessionID  string
	attempt    int
	maxAttempt int
	reason     string
	until      time.Time
}

// retryActivity reports the in-progress provider retry for the session
// in view, if any, so a slow-but-recovering connection doesn't read as
// a hang.
func (m *UI) retryActivity(showReason bool) string {
	rs := m.retryStatus
	if rs == nil || rs.sessionID != m.currentSessionID() {
		return ""
	}
	remaining := time.Until(rs.until)
	if remaining <= 0 {
		return ""
	}
	label := fmt.Sprintf("Retrying %d/%d", rs.attempt, rs.maxAttempt)
	if showReason && rs.reason != "" {
		label += ": " + ansi.Truncate(rs.reason, maxActivityTargetWidth, "…")
	} else if chat.RemoteActivityText(rs.reason) == "Rate limited" {
		// NOTE: Only a fixed category is safe to share, never provider text.
		label += ": Rate limited"
	}
	return label + " (" + common.FormatDuration(remaining) + ")"
}

// activitySlowThreshold is how long a tool call or a thinking phase must
// last before its own running time is appended to the activity label. Most
// finish well under this, so the label only grows for the ones actually
// worth flagging.
const activitySlowThreshold = 5 * time.Second

// thinkingStart is when the model began the step now running in s, or the
// zero time when none is or s is not known. The server owns this clock, so
// it is right for a session entered mid-turn.
func thinkingStart(s *session.Session) time.Time {
	if s == nil || s.ThinkingStartedAt == 0 {
		return time.Time{}
	}
	return time.UnixMilli(s.ThinkingStartedAt)
}

// runningTime formats how long an activity that began at since has been
// going, once that exceeds activitySlowThreshold. A zero since means the
// start was never observed, so nothing is reported.
func runningTime(since time.Time) string {
	if since.IsZero() {
		return ""
	}
	elapsed := time.Since(since)
	if elapsed < activitySlowThreshold {
		return ""
	}
	return common.FormatDuration(elapsed)
}

// toolTiming remembers when the tool call currently named in the status
// line was first observed by observeToolCall, so toolSlowness can report
// how long it has actually been running.
type toolTiming struct {
	id    string
	since time.Time
}

// toolSlowness reports how long tc has been running once that exceeds
// activitySlowThreshold, so a slow tool or MCP call reads as still working
// instead of hung — there is deliberately no timeout on tool calls, so this
// running clock is the only signal the user gets. The Agent tool is
// excluded: it runs a whole nested turn, so a long duration there is
// expected rather than a sign of stalling.
func (m *UI) toolSlowness(tc message.ToolCall) string {
	if tc.Name == toolnames.Agent {
		return ""
	}
	if m.activeTool == nil || m.activeTool.id != tc.ID {
		return ""
	}
	return runningTime(m.activeTool.since)
}

// renderTurnHint renders the right-hand escape hint. The three states mirror
// the cancel binding shown in the help line.
func (m *UI) renderTurnHint() string {
	var desc string
	switch m.cancelAction() {
	case cancelStop:
		desc = "stop"
	case cancelConfirm:
		desc = "again to cancel"
	case cancelRestore:
		desc = "pop queue"
	default:
		return ""
	}
	t := m.com.Styles
	return t.TurnStatus.HintKey.Render("esc") + t.TurnStatus.HintDesc.Render(" "+desc)
}

// renderIdleStatus renders the between-turns line: model, token/context use,
// cost.
func (m *UI) renderIdleStatus(width int) string {
	t := m.com.Styles

	var fields []string
	// A branch is the one place where leaving the session is a decision
	// rather than navigation, so the way out leads the line.
	if m.viewingBranch() {
		fields = append(fields, t.TurnStatus.Idle.Render("branch · merge to return · /abort to abandon"))
	}
	// The model name already sits on the prompt box's bottom border;
	// repeating it here only doubles the noise.
	if usage := m.tokenUsageField(); usage != "" {
		fields = append(fields, t.TurnStatus.Idle.Render(usage))
	}
	if cost := formatCost(m.session.Cost); cost != "" {
		fields = append(fields, t.TurnStatus.Idle.Render(cost))
	}
	if len(fields) == 0 {
		return ""
	}

	icon := t.TurnStatus.Idle.Render("◇")
	return joinStatusLine(t, icon, fields, "", width)
}

// tokenUsageField formats the running token count together with the
// context window it fills, so the reader always sees both the current
// figure and the ceiling it is measured against instead of a lone
// percentage that hides the window size. The window size and percentage
// are omitted until the context window size is known. The cumulative
// input and output token counts, the tok/s rate, and the cache hit rate
// are all session-wide figures appended when their underlying counters
// have data.
func (m *UI) tokenUsageField() string {
	tokens := m.session.PromptTokens + m.session.CompletionTokens
	if tokens <= 0 {
		return ""
	}
	usage := common.FormatTokensCompact(tokens)
	if active := m.activeAgent(); active != nil {
		contextWindow := active.CatwalkCfg.ContextWindow
		if pct := m.contextPercent(contextWindow); pct != "" {
			usage = pct + turnStatusSeparator + usage + "/" + common.FormatTokensCompact(contextWindow)
		}
	}
	// Cumulative session input tokens (cache read + cache creation +
	// uncached), the same total the cache hit rate below is a
	// fraction of. Unlike the figure above, which is the last
	// step's prompt+completion, this is a running total across every
	// step, so it only grows.
	if inputTokens := m.session.TokenUsage().InputTokens(); inputTokens > 0 {
		usage += turnStatusSeparator + "in " + common.FormatTokensCompact(inputTokens)
	}
	// Cumulative session output tokens: the same running total that
	// tok/s below derives a rate from, shown here as a raw count
	// alongside "in" for the same reason that count is shown above.
	if m.session.GenOutputTokens > 0 {
		usage += turnStatusSeparator + "out " + common.FormatTokensCompact(m.session.GenOutputTokens)
	}
	// The rate is a session-wide average (total output tokens over
	// total generation time), not a live per-frame figure: it moves
	// only when a step finishes, since that is when OnStepFinish
	// pushes the updated running totals through sessions.Save, same
	// as the token counts above only move at step boundaries.
	if tps, ok := common.AverageTPS(m.session.GenOutputTokens, m.session.GenDurationMs); ok {
		usage += turnStatusSeparator + fmt.Sprintf("%d tok/s", tps)
	}
	// Same session-wide-average reasoning as tok/s above, but derived
	// from cumulative cache read/creation tokens instead of output
	// tokens and generation time.
	if hitRate, ok := common.CacheHitRate(m.session.CacheReadTokens, m.session.CacheCreationTokens, m.session.UncachedInputTokens); ok {
		usage += turnStatusSeparator + fmt.Sprintf("%.2f%% cache hit", hitRate)
	}
	return usage
}

// contextPercent formats how much of the context window the session fills,
// capped at 100% since an estimated usage figure (or a context window that
// shrank after a model switch) can otherwise push the ratio past it.
func (m *UI) contextPercent(contextWindow int64) string {
	if contextWindow <= 0 {
		return ""
	}
	used := float64(m.session.CompletionTokens+m.session.PromptTokens) / float64(contextWindow) * 100
	if used > 100 {
		used = 100
	}
	pct := fmt.Sprintf("%d%%", int(used))
	if m.session.EstimatedUsage {
		pct = "~" + pct
	}
	return pct
}

// joinStatusLine lays out "<icon> <fields…>" flush left and the hint flush
// right, dropping fields from the tail until the line fits. When even the
// bare icon and first field overflow, the left segment is truncated.
func joinStatusLine(t *styles.Styles, icon string, fields []string, hint string, width int) string {
	sep := t.TurnStatus.Separator.Render(turnStatusSeparator)

	for {
		left := icon
		if len(fields) > 0 {
			left += " " + strings.Join(fields, sep)
		}

		if hint == "" {
			if ansi.StringWidth(left) <= width {
				return left
			}
		} else if gap := width - ansi.StringWidth(left) - ansi.StringWidth(hint); gap >= 1 {
			return left + strings.Repeat(" ", gap) + hint
		}

		if len(fields) > 1 {
			fields = fields[:len(fields)-1]
			continue
		}
		if hint != "" {
			hint = "" // the metrics matter more than the hint
			continue
		}
		return ansi.Truncate(left, width, "…")
	}
}

// todoProgress reports completed/total todos, and whether any exist.
func todoProgress(todos []session.Todo) (done, total int, ok bool) {
	if len(todos) == 0 {
		return 0, 0, false
	}
	for _, todo := range todos {
		if todo.Status == session.TodoStatusCompleted {
			done++
		}
	}
	return done, len(todos), true
}

// formatCost renders a turn cost, collapsing sub-cent amounts rather than
// showing a misleading "$0.00".
func formatCost(cost float64) string {
	switch {
	case cost <= 0:
		return ""
	case cost < 0.01:
		return "$<0.01"
	default:
		return fmt.Sprintf("$%.2f", cost)
	}
}
