package model

// Memoized workspace state.
//
// Every workspace probe (busy checks, permission mode, queued prompts, agent
// readiness/model, LSP state) may block, and the Update goroutine is the
// render loop — blocking it freezes typing. The UI therefore never probes
// the workspace synchronously from Update or View. (The constructor is the
// one carve-out: New seeds the permission-mode and ready/model caches
// synchronously so the first frame has values to render; Init then
// refreshes them off-thread.)
//
//   - Reads (isAgentBusy, permissionModeCached, promptQueue, activeAgent,
//     lspInfo) always return the memoized value, stale or not.
//   - State edges (message created, agent finished/errored, prompt
//     submitted, cancel, session switch, permission mode change, model
//     change, LSP events) invalidate or write through the caches and
//     dispatch an off-thread refresh cmd.
//   - A TTL backstop at the end of Update re-dispatches a refresh whenever
//     the memoized state has gone stale, so unrelated churn (typing,
//     resize storms, spinner ticks) only ever schedules async work.
//
// Fresh values arrive as busyStateMsg / promptQueueMsg / lspStatesMsg and
// are applied on the Update goroutine, per the UI guidelines (no IO in
// Update, no model mutation inside commands).

import (
	"context"
	"log/slog"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// busyCacheTTL bounds how long the memoized busy/permission state may go
// without a re-probe being scheduled. Package var so tests can pin it.
var busyCacheTTL = 500 * time.Millisecond

// promptQueueTTL is the backstop refresh interval for the queued-prompt
// state; the queue is otherwise refreshed on event edges.
var promptQueueTTL = 2 * time.Second

// workspaceProbes memoizes what the workspace reports: busy state, the
// permission mode, queued prompts, the sandbox flag and the agent the
// session runs on. It is plain state embedded in [UI], not a model of its
// own.
type workspaceProbes struct {
	// promptQueue / promptQueueItems mirror the session's queued prompts.
	// They are event-driven with a TTL backstop, fetched off-thread by
	// dispatchPromptQueueRefresh (see workspace_cache.go); promptQueue is
	// always len(promptQueueItems).
	promptQueue          int
	promptQueueItems     []message.QueuedPrompt
	promptQueueCheckedAt time.Time
	promptQueueInFlight  bool
	// promptQueueGen is bumped by every queue state transition; an
	// in-flight fetch captures it at dispatch and its result is discarded
	// if the generation has moved on (see workspace_cache.go).
	promptQueueGen uint64
	// agentBusyCache / permissionModeCache memoize the workspace busy and
	// permission probes (which may block). Reads never probe; refreshes
	// happen off-thread (see
	// workspace_cache.go). agentBusyCache covers every session in the
	// workspace; sessionBusyCache only the one on screen.
	agentBusyCache      ttlCache[bool]
	sessionBusyCache    ttlCache[bool]
	permissionModeCache ttlCache[permission.PermissionMode]
	// backgroundAgentsCache is how many background agents are running in
	// the session on screen or any session below it, as the workspace
	// counts them. It is probed with sessionBusyCache and scoped like it.
	backgroundAgentsCache ttlCache[int]
	busyFetchInFlight     bool
	// sandboxActive reports whether the workspace process is currently
	// confined by a sandbox. Landlock restriction is irreversible for the
	// life of the process and a Docker sandbox starts (and stays) active,
	// so this only ever flips false->true; it is seeded once at
	// construction and updated write-through by enterSandbox.
	sandboxActive bool
	// agentReady / agentActive memoize the coordinator readiness and the
	// agent the session runs on (AgentIsReady/AgentActive may block, and
	// modelInfo renders
	// them every frame). Seeded once at construction and refreshed by
	// the same off-thread probe as agentBusyCache.
	agentReady  bool
	agentActive workspace.ActiveAgent
	// agentActiveKnown reports that agentActive came from a probe that
	// resolved. A failed probe leaves it false so the agent reads as
	// unknown rather than as one running no model.
	agentActiveKnown bool
	// agentActiveSession is the session agentActive was probed for. The
	// agent belongs to a session, so the render path compares this
	// against the current session and shows nothing on a mismatch
	// instead of the previous session's agent.
	agentActiveSession string
	// pendingReAuth holds the provider from a re-authentication
	// notification that arrived while the session's agent was still
	// unknown. The notification is published once and never retried,
	// so without this the turn would sit blocked behind an auth
	// dialog that never opened.
	pendingReAuth string
	// busyFetchGen is bumped by every busy/permission state transition;
	// like promptQueueGen it lets a stale in-flight probe result be
	// discarded and re-fetched instead of clobbering newer state.
	busyFetchGen uint64
}

// ttlCache memoizes one workspace probe result.
type ttlCache[T any] struct {
	val T
	at  time.Time
}

// fresh reports whether the cached value is within its TTL.
func (c *ttlCache[T]) fresh(ttl time.Duration) bool {
	return !c.at.IsZero() && time.Since(c.at) < ttl
}

// set writes a known-good value through the cache.
func (c *ttlCache[T]) set(val T) {
	c.val = val
	c.at = time.Now()
}

// invalidate marks the value stale so the next Update-tail backstop
// re-probes; the last value keeps being served in the meantime.
func (c *ttlCache[T]) invalidate() {
	c.at = time.Time{}
}

// busyStateMsg delivers the result of an off-thread busy/permission probe.
type busyStateMsg struct {
	// gen is the busy generation captured when the probe was dispatched.
	// A result whose generation no longer matches m.busyFetchGen started
	// before a newer state transition (optimistic send, invalidation,
	// session switch, ...) and is discarded, then re-fetched, so the
	// authoritative refresh is never lost to an older in-flight request.
	gen   uint64
	ready bool
	// agentBusy reports that any session in the workspace has a turn
	// running. sessionBusy asks the same question of forSession alone.
	agentBusy   bool
	sessionBusy bool
	// backgroundAgents counts the background agents running in forSession
	// or any session below it.
	backgroundAgents int
	mode             permission.PermissionMode
	// forSession is the session the agent probe was scoped to. The agent
	// instance belongs to a session, so a result that raced a session
	// switch describes the wrong one; applyBusyState stamps it and the
	// render path refuses to display a stamp that is not the current
	// session. Empty means the landing screen's configured default.
	forSession string
	// active is the agent the probed session runs on, with its model
	// already resolved. Zero (and ignored) when ready is false.
	active workspace.ActiveAgent
	// activeKnown reports that the agent probe actually resolved. A
	// failed probe leaves active zero, which has to read as "not known
	// yet" rather than as an agent running no model at all — the model
	// picker decides between editing the session and editing the global
	// default on exactly that distinction.
	activeKnown bool
}

// branchStatusMsg delivers the result of an off-thread branch-liveness
// probe.
type branchStatusMsg struct {
	// forSession is the session the probe was scoped to. A result that
	// raced a session switch describes the wrong one and is discarded.
	forSession string
	isBranch   bool
}

// promptQueueMsg delivers the queued prompts fetched off-thread.
type promptQueueMsg struct {
	// forSession is the session the fetch was scoped to; a result that
	// raced a session switch is discarded and re-fetched.
	forSession string
	// gen is the queue generation captured at dispatch; like
	// busyStateMsg.gen it guards against a stale in-flight result
	// overwriting newer optimistic or invalidated queue state.
	gen     uint64
	prompts []message.QueuedPrompt
}

// agentRunSubmittedMsg reports that AgentRun accepted a prompt (it either
// started a run or was enqueued behind one), so busy and queue state should
// be re-fetched.
type agentRunSubmittedMsg struct{}

// agentRunFailedMsg reports that a prompt submitted through AgentRun's
// synchronous in-process path (AppWorkspace) ended in an error. It is
// kept distinct from util.InfoMsg — which also carries unrelated
// errors such as LSP or git failures — so only an agent turn's own
// failure can trigger a queue restore (see restoreQueueOnAgentError).
type agentRunFailedMsg struct {
	sessionID string
	err       error
}

// queuedPromptsTakenMsg carries the result of taking a session's queued
// prompts off the Update goroutine, either after its turn failed or when
// the user pressed esc.
type queuedPromptsTakenMsg struct {
	sessionID     string
	prompts       []message.QueuedPrompt
	err           error
	usedLocalCopy bool
	cancelled     bool
}

// agentModelChangedMsg reports that the agent a session runs on was
// changed (agent switch, model selection, preset, thinking toggle) or
// rebuilt, so the memoized ready/active state should be re-fetched
// without waiting for the TTL.
type agentModelChangedMsg struct{}

// agentModelChangedCmd is sequenced after cmds that edit or rebuild the
// agent so the refresh probes it only once the change has completed.
// Callers should reach for refreshActiveAgentCmd rather than sequencing
// this by hand.
func agentModelChangedCmd() tea.Msg { return agentModelChangedMsg{} }

// currentSessionID returns the active session's ID, or "" when none.
func (m *UI) currentSessionID() string {
	if m.session == nil {
		return ""
	}
	return m.session.ID
}

// invalidateBusyCaches marks all memoized workspace probe state stale and
// bumps the busy generation so any in-flight probe result is discarded when
// it lands. Called by handlers for events that change agent or permission
// state.
func (m *UI) invalidateBusyCaches() {
	m.agentBusyCache.invalidate()
	m.sessionBusyCache.invalidate()
	m.backgroundAgentsCache.invalidate()
	m.permissionModeCache.invalidate()
	m.busyFetchGen++
}

// invalidatePromptQueue bumps the prompt-queue generation so any in-flight
// queue fetch result is discarded when it lands (and re-fetched) instead of
// overwriting newer optimistic or cleared queue state.
func (m *UI) invalidatePromptQueue() {
	m.promptQueueGen++
}

// dispatchBusyRefresh returns a command that probes the workspace busy and
// permission state off the Update goroutine, delivering a busyStateMsg. It
// returns nil while a probe is already in flight. The closure captures only
// locals (never m) so it is safe off-thread; state is applied by
// applyBusyState on the Update goroutine.
func (m *UI) dispatchBusyRefresh() tea.Cmd {
	if m.busyFetchInFlight || m.com == nil || m.com.Workspace == nil {
		return nil
	}
	m.busyFetchInFlight = true
	ws := m.com.Workspace
	gen := m.busyFetchGen
	sessionID := m.currentSessionID()
	return func() tea.Msg {
		st := busyStateMsg{gen: gen, forSession: sessionID}
		if ws.AgentIsReady() {
			st.ready = true
			st.agentBusy = ws.AgentIsBusy()
			if sessionID != "" {
				st.sessionBusy, st.backgroundAgents = ws.AgentSessionStatus(sessionID)
			}
			active, err := ws.AgentActive(context.Background(), sessionID)
			if err != nil {
				// Leaving activeKnown false renders as blank and keeps
				// the model picker from mistaking an unprobed session
				// for one whose pick belongs in the global config.
				slog.Warn("Failed to probe the session's active agent",
					"session", sessionID, "error", err)
			} else {
				st.active, st.activeKnown = active, true
			}
		}
		st.mode = ws.PermissionMode()
		return st
	}
}

// refreshActiveAgentCmd sequences a change to the session's agent (an
// AgentEditActive, or a coordinator rebuild via UpdateAgentModel) with a
// re-probe of the memoized ready/active state. Callers wrap their work
// in pre; the memoized agent must only be re-probed after the change
// lands (the probe may block), so the
// message drives the refresh instead of each call site remembering to.
func (m *UI) refreshActiveAgentCmd(pre tea.Cmd) tea.Cmd {
	return tea.Sequence(pre, agentModelChangedCmd)
}

// applyBusyState stores an off-thread probe result and reacts to busy
// edges (todo spinner, pills). Runs on the Update goroutine.
func (m *UI) applyBusyState(msg busyStateMsg) []tea.Cmd {
	m.busyFetchInFlight = false
	if msg.gen != m.busyFetchGen {
		// This probe started before a newer state transition (optimistic
		// send, invalidation, session switch, ...). Discard its result and
		// re-dispatch so the required authoritative refresh is not lost
		// merely because this older request was in flight.
		if cmd := m.dispatchBusyRefresh(); cmd != nil {
			return []tea.Cmd{cmd}
		}
		return nil
	}
	prevMode := m.permissionModeCached()
	wasSessionBusy := m.sessionBusyCache.val
	m.agentBusyCache.set(msg.agentBusy)
	m.sessionBusyCache.set(msg.sessionBusy)
	m.backgroundAgentsCache.set(msg.backgroundAgents)
	m.permissionModeCache.set(msg.mode)
	m.agentReady = msg.ready
	m.agentActive = msg.active
	m.agentActiveKnown = msg.activeKnown
	m.agentActiveSession = msg.forSession
	if prevMode != msg.mode {
		// A remote/async toggle changed the permission mode: update the
		// editor prompt function so the prompt icon/style tracks the new
		// mode. The cache is written above and the placeholder is
		// refreshed by the Update tail.
		m.setEditorPrompt(msg.mode)
	}

	var cmds []tea.Cmd
	if cmd := m.syncTurnSpinner(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if !wasSessionBusy && msg.sessionBusy {
		// NOTE: A transcript that loaded before this answer landed was
		// built while the session read as idle, so its items never started.
		if cmd := m.chat.StartAnimations(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if cmd := m.drainPendingReAuth(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return cmds
}

// dispatchBranchStatusRefresh probes whether the current session is still a
// live branch, delivering a branchStatusMsg. Called only on notification
// edges that could resolve one — the session's own turn ending or
// TypeBranchEnded — so this never runs per frame or off an unrelated state
// edge.
func (m *UI) dispatchBranchStatusRefresh() tea.Cmd {
	if m.com == nil || m.com.Workspace == nil {
		return nil
	}
	ws := m.com.Workspace
	sessionID := m.currentSessionID()
	return func() tea.Msg {
		return branchStatusMsg{forSession: sessionID, isBranch: ws.AgentIsSessionBranch(sessionID)}
	}
}

// applyBranchStatus stores an off-thread branch-liveness probe result. A
// branch that stopped being one (merged, or abandoned) freezes exactly like
// an ordinary sub-agent transcript: focus leaves the editor so the
// read-only notice and the sendMessage/Tab gates take over immediately,
// without the user having to leave and reload the session to see it.
func (m *UI) applyBranchStatus(msg branchStatusMsg) {
	if msg.forSession != m.currentSessionID() || msg.isBranch == m.sessionIsBranch {
		return
	}
	m.sessionIsBranch = msg.isBranch
	if !msg.isBranch {
		m.textarea.Blur()
		m.chat.Focus()
		m.setState(m.state, uiFocusMain)
	}
}

// dispatchPromptQueueRefresh returns a command that fetches the queued
// prompts off the Update goroutine, delivering a promptQueueMsg. It returns
// nil while a fetch is already in flight. With no active session the queue
// is simply cleared.
func (m *UI) dispatchPromptQueueRefresh() tea.Cmd {
	if m.promptQueueInFlight || m.com == nil || m.com.Workspace == nil {
		return nil
	}
	if !m.hasSession() {
		m.promptQueueItems = nil
		m.promptQueueCheckedAt = time.Now()
		// Bump the generation so any in-flight fetch scoped to the
		// now-departed session is discarded rather than repopulating the
		// queue.
		m.invalidatePromptQueue()
		if m.promptQueue != 0 {
			m.promptQueue = 0
			m.updateLayoutAndSize()
		}
		return nil
	}
	m.promptQueueInFlight = true
	ws := m.com.Workspace
	sessionID := m.session.ID
	gen := m.promptQueueGen
	return func() tea.Msg {
		msg := promptQueueMsg{forSession: sessionID, gen: gen}
		if ws.AgentIsReady() {
			msg.prompts = ws.AgentQueuedPromptsList(sessionID)
		}
		return msg
	}
}

// applyPromptQueue stores an off-thread queue fetch and re-layouts when the
// count changed. Runs on the Update goroutine.
func (m *UI) applyPromptQueue(msg promptQueueMsg) []tea.Cmd {
	m.promptQueueInFlight = false
	if msg.forSession != m.currentSessionID() || msg.gen != m.promptQueueGen {
		// The fetch raced a session switch or a newer queue transition
		// (submit, clear, invalidation). Discard the stale result and
		// re-fetch so newer state is not clobbered and the authoritative
		// refresh is not lost to this older in-flight request.
		if cmd := m.dispatchPromptQueueRefresh(); cmd != nil {
			return []tea.Cmd{cmd}
		}
		return nil
	}
	m.promptQueueCheckedAt = time.Now()
	countChanged := len(msg.prompts) != m.promptQueue
	m.promptQueueItems = msg.prompts
	m.promptQueue = len(msg.prompts)
	m.syncQueuedChatItems()
	if countChanged {
		m.updateLayoutAndSize()
	}
	return nil
}

// syncQueuedChatItems mirrors the queued prompts into the transcript so
// the user can read what is still waiting, not just how many there are.
func (m *UI) syncQueuedChatItems() {
	if m.chat == nil {
		return
	}
	items := make([]chat.MessageItem, 0, len(m.promptQueueItems))
	for i, qp := range m.promptQueueItems {
		items = append(items, chat.NewQueuedMessageItem(m.com.Styles, qp.Prompt, qp.Attachments, i))
	}
	m.chat.SetQueued(items...)
}

// staleWorkspaceRefreshCmds is the TTL backstop, called at the tail of
// Update: when any memoized workspace state has outlived its TTL (and no
// event edge refreshed it), schedule an off-thread re-probe. It never does
// IO itself — a couple of time comparisons per message at most.
func (m *UI) staleWorkspaceRefreshCmds() []tea.Cmd {
	if m.com == nil || m.com.Workspace == nil {
		return nil
	}
	var cmds []tea.Cmd
	if !m.agentBusyCache.fresh(busyCacheTTL) || !m.sessionBusyCache.fresh(busyCacheTTL) || !m.permissionModeCache.fresh(busyCacheTTL) {
		if cmd := m.dispatchBusyRefresh(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if m.hasSession() && time.Since(m.promptQueueCheckedAt) >= promptQueueTTL {
		if cmd := m.dispatchPromptQueueRefresh(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if time.Since(m.lspCheckedAt) >= lspStatesTTL {
		if cmd := m.dispatchLSPRefresh(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return cmds
}

// cyclePermissionMode advances the permission mode to the next state in
// the Shift+Tab cycle (Manual -> AutoAcceptEdits -> Yolo -> Manual) and
// writes the new value through the permission-mode cache (no re-probe
// needed) and the editor prompt. Shared by the direct keybinding and the
// commands-dialog action so both stay write-through. Returns the new mode.
func (m *UI) cyclePermissionMode() permission.PermissionMode {
	next := m.com.Workspace.PermissionMode().Next()
	m.com.Workspace.PermissionSetMode(next)
	m.permissionModeCache.set(next)
	// Supersede any in-flight busy/permission-mode probe: its result
	// carries the old generation and would otherwise overwrite the value
	// we just wrote. Bump the generation (rather than
	// invalidateBusyCaches, which would clear the fresh value) so
	// applyBusyState's guard discards and re-dispatches the stale probe.
	m.busyFetchGen++
	m.setEditorPrompt(next)
	return next
}

// permissionModeCached reports the memoized permission mode. Toggles write
// through the cache; the Update-tail backstop keeps it bounded-stale
// otherwise.
func (m *UI) permissionModeCached() permission.PermissionMode {
	return m.permissionModeCache.val
}
