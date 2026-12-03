package chat

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/agent"
	agenttools "github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/anim"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/charmbracelet/x/ansi"
)

// -----------------------------------------------------------------------------
// Agent Tool
// -----------------------------------------------------------------------------

// agentActionTargetWidth caps the tool target on the summary line so a long
// shell command cannot push the line past the prompt above it.
const agentActionTargetWidth = 40

// agentSummaryArrow marks the one-line summary beneath the task prompt.
const agentSummaryArrow = "↳ "

// agentTitleSeparator sits between the sub-agent's name and its task.
const agentTitleSeparator = " — "

// agentWritingLabel stands in for the current tool while the sub-agent is
// streaming text instead of calling one.
const agentWritingLabel = "Writing..."

// agentBackgroundTag marks a call that launched a background agent.
const agentBackgroundTag = " · background"

// agentToolTitle names the sub-agent a call dispatches to, so the header
// reads "Agent(explore)" rather than the bare tool name. Input that is
// still streaming in cannot be parsed yet; an omitted subagent_type
// dispatches to explore, mirroring the agent tool itself.
func agentToolTitle(toolCall message.ToolCall) string {
	name := agentToolSubagentName(toolCall)
	if name == "" {
		return toolnames.Agent
	}
	return toolnames.Agent + "(" + name + ")"
}

// agentToolSubagentName resolves the sub-agent a call dispatches to. It is
// empty while the input is still streaming in and cannot be trusted yet.
func agentToolSubagentName(toolCall message.ToolCall) string {
	var params agent.AgentParams
	if err := json.Unmarshal([]byte(toolCall.Input), &params); err != nil {
		return ""
	}
	if params.SubagentType != "" {
		return params.SubagentType
	}
	// The field may simply not have streamed in yet, so only assume
	// the tool's own default once the input is complete.
	if !toolCall.Finished {
		return ""
	}
	return config.AgentExplore
}

// NestedToolContainer is an interface for tool items that can contain nested tool calls.
type NestedToolContainer interface {
	NestedTools() []ToolMessageItem
	SetNestedTools(tools []ToolMessageItem)
	AddNestedTool(tool ToolMessageItem)
	SetTiming(startedAt, endedAt int64)
	MarkActivity(ts int64)
	SetWriting(writing bool)
}

// AgentToolMessageItem is a message item that represents an agent tool call.
type AgentToolMessageItem struct {
	*baseToolMessageItem

	nestedTools []ToolMessageItem

	// startedAt and endedAt bracket the sub-agent's run, in Unix seconds.
	// They come from the child session's message timestamps because
	// message.ToolCall and message.ToolResult carry none of their own.
	startedAt int64
	endedAt   int64

	// writing is true while the sub-agent's newest message is text with no
	// tool call behind it, so the last nested tool is no longer what it is
	// doing.
	writing bool

	// background, branch and agentID come from the launch receipt: the call's
	// own result only says the agent or branch started, so it is still active.
	background bool
	branch     bool
	agentID    string
	// outcome is how the notification said the agent ended. It stays empty
	// while the agent runs.
	outcome agenttools.BackgroundAgentStatus
}

var (
	_ ToolMessageItem     = (*AgentToolMessageItem)(nil)
	_ NestedToolContainer = (*AgentToolMessageItem)(nil)
)

// NewAgentToolMessageItem creates a new [AgentToolMessageItem].
func NewAgentToolMessageItem(
	sty *styles.Styles,
	toolCall message.ToolCall,
	result *message.ToolResult,
	canceled bool,
) *AgentToolMessageItem {
	t := &AgentToolMessageItem{}
	t.baseToolMessageItem = newBaseToolMessageItem(sty, toolCall, result, &AgentToolRenderContext{agent: t}, canceled)
	t.readLaunchReceipt(result)
	// For the agent tool we keep spinning until the tool call is finished.
	// A background launch has its result at once, but its run goes on until
	// the outcome arrives. Cancelling the parent's turn marks the call
	// canceled too, yet leaves the agent running, so that mark is ignored.
	t.spinningFunc = func(state SpinningState) bool {
		if t.background && state.HasResult() {
			return t.BackgroundRunning()
		}
		return !state.HasResult() && !state.IsCanceled()
	}
	t.statusFunc = t.backgroundStatus
	return t
}

// SetResult records the call's result. A background launch is recognized by
// the metadata its receipt carries.
func (a *AgentToolMessageItem) SetResult(res *message.ToolResult) {
	a.readLaunchReceipt(res)
	a.baseToolMessageItem.SetResult(res)
}

func (a *AgentToolMessageItem) readLaunchReceipt(res *message.ToolResult) {
	if res == nil {
		return
	}
	meta := agenttools.ParseAgentResponseMetadata(res.Metadata)
	a.background, a.branch, a.agentID = meta.Background, meta.Branch, meta.AgentID
}

// IsBackground reports whether the call launched a background agent.
func (a *AgentToolMessageItem) IsBackground() bool {
	return a.background
}

// AgentID is the handle of the background agent the call launched. It is
// empty for any other call.
func (a *AgentToolMessageItem) AgentID() string {
	return a.agentID
}

// BackgroundRunning reports whether the call launched a background agent
// that has not ended yet.
func (a *AgentToolMessageItem) BackgroundRunning() bool {
	return a.background && !a.outcome.Terminal()
}

// BackgroundOutcome is how the background agent ended, or empty while it
// runs or when the call did not launch one.
func (a *AgentToolMessageItem) BackgroundOutcome() agenttools.BackgroundAgentStatus {
	return a.outcome
}

// SetBackgroundOutcome records how the background agent ended. The latest
// word wins, because a guess made while loading a transcript must give way
// to the notification when it arrives.
func (a *AgentToolMessageItem) SetBackgroundOutcome(status agenttools.BackgroundAgentStatus) {
	if !a.background || a.outcome == status {
		return
	}
	a.outcome = status
	a.clearCache()
	a.Bump()
}

// backgroundTag labels the header of a background launch. An agent that
// ended badly says how, since its icon alone cannot tell stopped from failed.
// A background branch labels its waiting/merged/unmerged state explicitly so
// it does not look like a subagent busy working on its own.
func (a *AgentToolMessageItem) backgroundTag() string {
	if !a.background {
		return ""
	}
	if a.branch {
		switch a.outcome {
		case agenttools.BackgroundAgentCompleted:
			return " · branch merged"
		case agenttools.BackgroundAgentStopped:
			return " · branch not merged"
		case agenttools.BackgroundAgentFailed:
			return " · branch failed"
		default:
			return " · branch · waiting for you"
		}
	}
	switch a.outcome {
	case agenttools.BackgroundAgentFailed, agenttools.BackgroundAgentStopped:
		return agentBackgroundTag + " " + string(a.outcome)
	default:
		return agentBackgroundTag
	}
}

// backgroundStatus is the call's status once its outcome is known to differ
// from what the launch receipt alone would say.
func (a *AgentToolMessageItem) backgroundStatus() (ToolStatus, bool) {
	if !a.background || a.result == nil {
		return 0, false
	}
	switch a.outcome {
	case agenttools.BackgroundAgentCompleted:
		return ToolStatusSuccess, true
	case agenttools.BackgroundAgentFailed:
		return ToolStatusError, true
	case agenttools.BackgroundAgentStopped:
		return ToolStatusCanceled, true
	default:
		return ToolStatusRunning, true
	}
}

// SubagentName is the sub-agent this call dispatches to, or empty while the
// call's input is still streaming in.
func (a *AgentToolMessageItem) SubagentName() string {
	return agentToolSubagentName(a.ToolCall())
}

// Task is the short label of the work handed to the sub-agent.
func (a *AgentToolMessageItem) Task() string {
	return agentToolDescription(a.ToolCall())
}

// Animate progresses the message animation if it should be spinning.
//
// On a parent tick the parent's own frame advances and all spinning
// nested tools are driven via AdvanceFrame so they share a single
// tick chain rather than each running their own. The nested-tick
// routing branch has been removed: nested tools no longer start
// independent tick chains (see internal/ui/model/ui.go).
func (a *AgentToolMessageItem) Animate(msg anim.StepMsg) tea.Cmd {
	if !a.isSpinning() {
		return nil
	}
	if msg.ID != a.ID() {
		return nil
	}
	a.Bump()
	// Drive all spinning nested tool animations from this single tick so
	// they stay in sync without independent tick chains.
	for _, nestedTool := range a.nestedTools {
		if s, ok := nestedTool.(Animatable); ok {
			s.AdvanceFrame()
		}
	}
	return a.anim.Animate(msg)
}

// NestedTools returns the nested tools.
func (a *AgentToolMessageItem) NestedTools() []ToolMessageItem {
	return a.nestedTools
}

// SetNestedTools sets the nested tools.
//
// SetNestedTools always bumps the version. The previous design
// deduped when the slice's length and element pointers were
// unchanged, but the live update path in internal/ui/model/ui.go
// mutates existing children in place (SetToolCall / SetResult on the
// same pointers) and then calls SetNestedTools with the same slice.
// Pointer-equality dedupe in that case skips the parent Bump even
// though the parent's rendered output (which embeds the children
// inline) has changed, leaving a stale parent entry in the list
// cache. Always bumping is cheap (one uint64 increment) and called
// at most once per agent event; in the rare case the slice is
// truly unchanged the worst case is one extra parent re-render
// while every child cache hit stays warm.
func (a *AgentToolMessageItem) SetNestedTools(tools []ToolMessageItem) {
	a.nestedTools = tools
	a.clearCache()
	a.Bump()
}

// AddNestedTool adds a nested tool.
func (a *AgentToolMessageItem) AddNestedTool(tool ToolMessageItem) {
	// Mark nested tools as simple (compact) rendering.
	if s, ok := tool.(Compactable); ok {
		s.SetCompact(true)
	}
	a.nestedTools = append(a.nestedTools, tool)
	a.clearCache()
	a.Bump()
}

// SetTiming records when the sub-agent's run started and ended, in Unix
// seconds. A zero endedAt means it is still going.
//
// Unlike SetNestedTools this dedupes, because the whole state is the two
// values compared — there are no children mutated in place behind them.
func (a *AgentToolMessageItem) SetTiming(startedAt, endedAt int64) {
	if a.startedAt == startedAt && a.endedAt == endedAt {
		return
	}
	a.startedAt = startedAt
	a.endedAt = endedAt
	a.clearCache()
	a.Bump()
}

// MarkActivity widens the run's window to cover a child message seen at ts.
// The first sighting opens the window; each one after it moves the end.
//
// The live event path learns the timing one message at a time, so keeping
// "the start never moves forward" here spares every caller from tracking it.
func (a *AgentToolMessageItem) MarkActivity(ts int64) {
	if ts == 0 {
		return
	}
	start := a.startedAt
	if start == 0 || ts < start {
		start = ts
	}
	a.SetTiming(start, ts)
}

// SetWriting records whether the sub-agent is streaming text rather than
// working on a tool. Child text arrives token by token, so this dedupes to
// keep every delta after the first from re-rendering the block.
func (a *AgentToolMessageItem) SetWriting(writing bool) {
	if a.writing == writing {
		return
	}
	a.writing = writing
	a.clearCache()
	a.Bump()
}

// currentAction names what the sub-agent is doing right now: writing, or
// else the newest nested tool, which it is working on or just finished.
func (a *AgentToolMessageItem) currentAction() string {
	if a.writing {
		return agentWritingLabel
	}
	if len(a.nestedTools) == 0 {
		return ""
	}
	tc := a.nestedTools[len(a.nestedTools)-1].ToolCall()
	if target := ToolCallTarget(tc, agentActionTargetWidth); target != "" {
		return tc.Name + " " + target
	}
	return tc.Name
}

// elapsed formats how long the sub-agent ran. It reports nothing while the
// run is still open or when the timestamps never arrived.
func (a *AgentToolMessageItem) elapsed() string {
	if a.startedAt == 0 || a.endedAt < a.startedAt {
		return ""
	}
	return common.FormatDuration(time.Duration(a.endedAt-a.startedAt) * time.Second)
}

// summaryLine condenses the run into one line: what the sub-agent is doing
// while it works, what it added up to once it is done. The tree below
// already lists every step, so the finished form reports totals rather
// than repeating the last one.
func (a *AgentToolMessageItem) summaryLine(sty *styles.Styles, done bool) string {
	if done && len(a.nestedTools) == 0 {
		return ""
	}

	text := a.currentAction()
	if done {
		label := "tools"
		if len(a.nestedTools) == 1 {
			label = "tool"
		}
		text = fmt.Sprintf("%d %s", len(a.nestedTools), label)
		if elapsed := a.elapsed(); elapsed != "" {
			text += " · " + elapsed
		}
	}
	if text == "" {
		return ""
	}
	// MarginLeft(2) lines the arrow up with the task tag above it.
	return sty.Tool.AgentPrompt.MarginLeft(2).Render(agentSummaryArrow + text)
}

// agentToolDescription is the short task label the dispatch carries. It
// falls back to the prompt's first line, since a caller may omit the
// description but never the prompt.
func agentToolDescription(toolCall message.ToolCall) string {
	var params agent.AgentParams
	if err := json.Unmarshal([]byte(toolCall.Input), &params); err != nil {
		return ""
	}
	if params.Description != "" {
		return params.Description
	}
	first, _, _ := strings.Cut(params.Prompt, "\n")
	return first
}

// AgentToolRenderContext renders agent tool messages.
type AgentToolRenderContext struct {
	agent *AgentToolMessageItem
}

// agentHeader draws the title line: status icon, the sub-agent's name, and
// the task it was given. It mirrors toolHeader but keys the icon on the
// tool's own name, because the title carries the sub-agent's name and would
// not match the icon table.
func (r *AgentToolRenderContext) agentHeader(sty *styles.Styles, width int, opts *ToolRenderOpts) string {
	icon := toolStatusStyle(sty, opts.Status).Render(toolKindIcon(toolnames.Agent))
	nameStyle := sty.Tool.NameNormal
	if opts.Compact {
		nameStyle = sty.Tool.NameNested
	}
	prefix := icon + " " + nameStyle.Render(agentToolTitle(opts.ToolCall))
	if tag := r.agent.backgroundTag(); tag != "" {
		prefix += sty.Tool.AgentPrompt.Render(tag)
	}

	desc := agentToolDescription(opts.ToolCall)
	if desc == "" {
		return prefix
	}
	remaining := width - lipgloss.Width(prefix) - lipgloss.Width(agentTitleSeparator)
	if remaining <= 0 {
		return prefix
	}
	desc = ansi.Truncate(strings.ReplaceAll(desc, "\n", " "), remaining, "…")
	return prefix + sty.Tool.AgentPrompt.Render(agentTitleSeparator+desc)
}

// RenderTool implements the [ToolRenderer] interface.
//
// The block stays two lines: a title naming the sub-agent and its task, and
// a single summary line tracking progress. The sub-agent's own tool calls
// and its report live in its session, which enter opens — inlining them
// here buried the parent transcript under work the user did not ask to see.
func (r *AgentToolRenderContext) RenderTool(sty *styles.Styles, width int, opts *ToolRenderOpts) string {
	if !opts.ToolCall.Finished && !opts.IsCanceled() && len(r.agent.nestedTools) == 0 {
		return pendingTool(sty, agentToolTitle(opts.ToolCall), opts.Anim, opts.Compact)
	}

	header := r.agentHeader(sty, cappedMessageWidth(width), opts)
	if opts.Compact {
		return header
	}

	// A background launch has its result at once, so a result alone no
	// longer means the agent is done: that waits for the outcome.
	done := opts.IsCanceled() || (opts.HasResult() && !r.agent.BackgroundRunning())
	summary := r.agent.summaryLine(sty, done)
	if summary == "" {
		if !done && r.agent.background {
			return header + " " + opts.Anim.Render()
		}
		return header
	}
	if !done {
		// The shimmer rides on the same line as the current step, mirroring
		// pendingTool's icon+name+anim layout instead of a detached third
		// row — the block stays exactly two lines while the sub-agent runs.
		summary += " " + opts.Anim.Render()
	}
	return lipgloss.JoinVertical(lipgloss.Left, header, summary)
}
