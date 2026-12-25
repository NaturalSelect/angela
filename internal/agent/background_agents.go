package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/session"
)

// maxBackgroundAgentsPerSession bounds how many background agents one
// session may have running at once.
const maxBackgroundAgentsPerSession = 8

var (
	errBackgroundAgentLimit = fmt.Errorf(
		"too many background agents are running in this session (limit %d); wait for one to finish or stop one with AgentStop",
		maxBackgroundAgentsPerSession,
	)
	errBackgroundAgentsClosed = errors.New("background agents are unavailable: the application is shutting down")
)

// backgroundAgentsAvailable is the one gate for the whole feature. The
// Agent schema and description, the AgentStatus and AgentStop tools, and
// the dispatch branch all read it, so they cannot disagree.
//
// It shares branchForkRefusal's predicate because both need a caller that
// faces the user in an interactive session and whose session is run again
// after its turn ends: the top-level conversation, or a branch. A subagent
// has no user to wait on, and `angela run` exits when its turn does, which
// would strand the agent and its notice. A coordinator built without the
// registry and the inbox has nowhere to track or report an agent, so it
// does not offer the feature either.
func (c *coordinator) backgroundAgentsAvailable(caller config.Agent, depth int) bool {
	return c.branchForkRefusal(caller, depth) == "" && c.background != nil && c.notices != nil
}

// backgroundAgentInfo is a point-in-time view of one background agent.
type backgroundAgentInfo struct {
	ID              string
	ParentSessionID string
	ChildSessionID  string
	AgentType       string
	Task            string
	Branch          bool
	Status          tools.BackgroundAgentStatus
	StartedAt       time.Time
	FinishedAt      time.Time
}

type backgroundAgentEntry struct {
	info   backgroundAgentInfo
	cancel context.CancelFunc
}

// backgroundAgents is the coordinator's registry of agents launched with
// run_in_background. Entries outlive their run so a status query can still
// answer afterwards, and are dropped with the parent session.
//
// Once shut down it launches nothing and reports nothing, so agents that
// unwind during shutdown do not wake a session that is going away.
//
// How many agents run under a session is not kept here: the coordinator's
// sub-session tree answers that.
//
// The registry is nil-safe for the calls the coordinator makes without
// knowing whether anything was ever launched.
type backgroundAgents struct {
	mu     sync.Mutex
	byID   map[string]*backgroundAgentEntry
	closed bool
}

func newBackgroundAgents() *backgroundAgents {
	return &backgroundAgents{byID: make(map[string]*backgroundAgentEntry)}
}

// start registers a running agent. cancel stops the agent's run.
func (r *backgroundAgents) start(info backgroundAgentInfo, cancel context.CancelFunc) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return errBackgroundAgentsClosed
	}
	if _, exists := r.byID[info.ID]; exists {
		return fmt.Errorf("background agent %s was already launched", info.ID)
	}
	if r.runningLocked(info.ParentSessionID) >= maxBackgroundAgentsPerSession {
		return errBackgroundAgentLimit
	}
	info.Status = tools.BackgroundAgentRunning
	r.byID[info.ID] = &backgroundAgentEntry{info: info, cancel: cancel}
	return nil
}

func (r *backgroundAgents) runningLocked(parentSessionID string) int {
	var n int
	for _, e := range r.byID {
		if e.info.ParentSessionID == parentSessionID && e.info.Status == tools.BackgroundAgentRunning {
			n++
		}
	}
	return n
}

// abandon drops an agent whose launch failed before it ever ran.
func (r *backgroundAgents) abandon(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.byID, id)
}

// finish records the terminal status of a running agent. It reports false
// when nobody is left to be told: the agent is no longer registered
// because its parent session was deleted, or the registry was shut down.
func (r *backgroundAgents) finish(id string, status tools.BackgroundAgentStatus) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byID[id]
	if !ok {
		return false
	}
	e.info.Status = status
	e.info.FinishedAt = time.Now()
	return !r.closed
}

// get returns the agent id launched from parentSessionID. Another
// session's agent is reported as absent.
func (r *backgroundAgents) get(parentSessionID, id string) (backgroundAgentInfo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byID[id]
	if !ok || e.info.ParentSessionID != parentSessionID {
		return backgroundAgentInfo{}, false
	}
	return e.info, true
}

// list returns every agent launched from parentSessionID, oldest first.
func (r *backgroundAgents) list(parentSessionID string) []backgroundAgentInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	var infos []backgroundAgentInfo
	for _, e := range r.byID {
		if e.info.ParentSessionID == parentSessionID {
			infos = append(infos, e.info)
		}
	}
	slices.SortFunc(infos, func(a, b backgroundAgentInfo) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return infos
}

// running returns the agents of parentSessionID that have not finished.
func (r *backgroundAgents) running(parentSessionID string) []backgroundAgentInfo {
	if r == nil {
		return nil
	}
	all := r.list(parentSessionID)
	return slices.DeleteFunc(all, func(i backgroundAgentInfo) bool {
		return i.Status != tools.BackgroundAgentRunning
	})
}

type stopOutcome int

const (
	stopUnknown stopOutcome = iota
	stopNotRunning
	stopRequested
)

// stop asks a running agent of parentSessionID to end. The agent reports
// its own terminal status once its run unwinds.
func (r *backgroundAgents) stop(parentSessionID, id string) stopOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byID[id]
	if !ok || e.info.ParentSessionID != parentSessionID {
		return stopUnknown
	}
	if e.info.Status != tools.BackgroundAgentRunning {
		return stopNotRunning
	}
	e.cancel()
	return stopRequested
}

// stopAll asks every running agent of parentSessionID to end. Entries stay
// registered: each agent records its own terminal status as it unwinds.
func (r *backgroundAgents) stopAll(parentSessionID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.byID {
		if e.info.ParentSessionID == parentSessionID && e.info.Status == tools.BackgroundAgentRunning {
			e.cancel()
		}
	}
}

// shutdown ends every running agent and refuses new ones.
func (r *backgroundAgents) shutdown() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, e := range r.byID {
		if e.info.Status == tools.BackgroundAgentRunning {
			e.cancel()
		}
	}
}

// sessionDeleted ends what a deleted session leaves behind. Deleting a
// parent drops its agents outright. Deleting only a child stops that one
// agent and keeps its entry, because the parent is still there to be told.
func (r *backgroundAgents) sessionDeleted(sessionID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, e := range r.byID {
		switch sessionID {
		case e.info.ParentSessionID:
			if e.info.Status == tools.BackgroundAgentRunning {
				e.cancel()
			}
			delete(r.byID, id)
		case e.info.ChildSessionID:
			if e.info.Status == tools.BackgroundAgentRunning {
				e.cancel()
			}
		}
	}
}

// launchBackgroundAgent starts params as a background agent and returns a
// receipt at once. The agent runs on a context detached from the launching
// tool call, so its parent's turn ending or being cancelled does not take
// it down. Only a stop, the deletion of one of its sessions, or shutdown
// does.
func (c *coordinator) launchBackgroundAgent(ctx context.Context, params subAgentParams, agentType, description string) tools.Result {
	if err := ctx.Err(); err != nil {
		return tools.Fail(err.Error())
	}

	if err := c.adoptAncestors(ctx, params.SessionID); err != nil {
		return tools.FailErr("resolve session ancestors", err)
	}

	agentID := tools.AgentID(c.sessions, params.AgentMessageID, params.ToolCallID)
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	info := backgroundAgentInfo{
		ID:              agentID,
		ParentSessionID: params.SessionID,
		ChildSessionID:  c.sessions.CreateAgentToolSessionID(params.AgentMessageID, params.ToolCallID),
		AgentType:       agentType,
		Task:            description,
		StartedAt:       time.Now(),
	}

	// NOTE: The slot is claimed before the sub-session exists, so a launch
	// refused for the limit leaves nothing behind to clean up.
	if err := c.background.start(info, cancel); err != nil {
		cancel()
		return tools.Fail(err.Error())
	}
	sess, err := c.prepareSubAgentSession(ctx, params)
	if err != nil {
		cancel()
		c.background.abandon(agentID)
		return tools.FailErr("create session", err)
	}
	c.subSessions.add(subSessionInfo(sess.ID, params, tools.SubSessionKindBackground), cancel)

	go c.runBackgroundAgent(runCtx, cancel, sess, params, info)

	// NOTE: The agent is already running, so a cancel arriving now must not
	// replace the receipt: the model would never learn the agent's ID.
	return tools.Ok(tools.BackgroundAgentLaunchReceipt(agentID)).
		WithMetadata(tools.AgentResponseMetadata{Background: true, AgentID: agentID}).
		MarkCommitted()
}

// launchBackgroundBranch forks params as a background branch and returns a
// receipt at once. The fork itself runs synchronously so it captures the
// parent's step as it exists now; the opening turn and the wait for merge or
// abandon run on a detached context so cancelling the parent's turn leaves
// the branch alone.
func (c *coordinator) launchBackgroundBranch(ctx context.Context, params subAgentParams, agentType, description string) tools.Result {
	if err := ctx.Err(); err != nil {
		return tools.Fail(err.Error())
	}

	agentID := tools.AgentID(c.sessions, params.AgentMessageID, params.ToolCallID)
	branchSessionID := c.sessions.CreateAgentToolSessionID(params.AgentMessageID, params.ToolCallID)
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// NOTE: stop runs under backgroundAgents.mu; AbandonBranch must not call
	// back into c.background synchronously.
	stop := func() {
		c.AbandonBranch(branchSessionID)
		cancel()
	}
	info := backgroundAgentInfo{
		ID:              agentID,
		ParentSessionID: params.SessionID,
		ChildSessionID:  branchSessionID,
		AgentType:       agentType,
		Task:            description,
		Branch:          true,
		StartedAt:       time.Now(),
	}

	// NOTE: The slot is claimed before the branch session exists, so a launch
	// refused for the limit leaves nothing behind to clean up.
	if err := c.background.start(info, stop); err != nil {
		cancel()
		return tools.Fail(err.Error())
	}
	branch, err := c.forkBranch(ctx, params, true)
	if err != nil {
		cancel()
		c.background.abandon(agentID)
		return tools.Fail(err.Error())
	}

	go c.runBackgroundBranch(runCtx, cancel, branch, params, info)

	// NOTE: The branch is already open, so a cancel arriving now must not
	// replace the receipt: its merge notice would name an agent the model
	// never saw.
	return tools.Ok(tools.BackgroundBranchLaunchReceipt(agentID)).
		WithMetadata(tools.AgentResponseMetadata{Background: true, Branch: true, AgentID: agentID}).
		MarkCommitted()
}

func (c *coordinator) runBackgroundBranch(ctx context.Context, cancel context.CancelFunc, branch forkedBranch, params subAgentParams, info backgroundAgentInfo) {
	defer cancel()

	out, ok := c.awaitBranch(ctx, branch, params)
	status := tools.BackgroundAgentStopped
	var outcome subAgentOutcome
	if ok && out.Merged {
		status = tools.BackgroundAgentCompleted
		outcome.Text = out.Payload
	}
	c.announceBackgroundAgentEnd(params, info, status, outcome)
}

// runBackgroundAgent runs a launched agent to the end, records how it
// ended, and tells the session that launched it.
func (c *coordinator) runBackgroundAgent(ctx context.Context, cancel context.CancelFunc, sess session.Session, params subAgentParams, info backgroundAgentInfo) {
	defer cancel()

	outcome := c.executeSubAgent(ctx, sess, params)
	c.rollUpIdleParentCost(ctx, sess.ID, params.SessionID)
	status := classifyBackgroundOutcome(ctx, outcome)
	c.subSessions.end(sess.ID, tools.SubSessionStatusOf(status))
	c.announceBackgroundAgentEnd(params, info, status, outcome)
}

// announceBackgroundAgentEnd records how a background agent ended and tells
// the session that launched it.
func (c *coordinator) announceBackgroundAgentEnd(params subAgentParams, info backgroundAgentInfo, status tools.BackgroundAgentStatus, outcome subAgentOutcome) {
	if !c.background.finish(info.ID, status) {
		return
	}

	banner := tools.ReportBanner(tools.ReportID(c.sessions, params.AgentMessageID, params.ToolCallID), info.AgentType, info.Task)
	notice := backgroundAgentNotice(info, status, outcome, banner)
	// NOTE: Post comes before the wake. A parent that is still finishing a
	// turn picks the notice up at its own end-of-turn check, and one that is
	// already idle is woken here, so no ordering strands the notice. A
	// closed session, such as a branch that has ended, takes neither.
	if c.notices.Post(params.SessionID, tools.RenderBackgroundAgentNotice(notice)) {
		c.wakeForNotices(params.SessionID)
	}
}

// rollUpIdleParentCost carries a finished background agent's cost above its
// parent. executeSubAgent has already added it to the parent, and a parent
// that is itself a sub-session, such as a branch, rolls its own turn's cost
// up to the top-level session when that turn ends. An agent that finishes
// while the parent is idle falls outside any such turn, so without this the
// top-level totals would miss it. A top-level parent has no ancestors and is
// left alone.
//
// NOTE: The busy check and the parent's cost window are not atomic, so a
// turn that starts or ends right here can bill the cost twice or not at all.
// The window is narrow and the figure small, so no lock is taken for it.
func (c *coordinator) rollUpIdleParentCost(ctx context.Context, childSessionID, parentSessionID string) {
	if c.IsSessionBusy(parentSessionID) {
		return
	}
	// The agent may have been stopped, which cancels ctx, but the cost it
	// ran up is still owed.
	ctx = context.WithoutCancel(ctx)
	child, err := c.sessions.Get(ctx, childSessionID)
	if err != nil {
		slog.Warn("Failed to read a background agent's cost", "session", childSessionID, "error", err)
		return
	}
	if err := c.addCostToAncestors(ctx, parentSessionID, child.TurnCost()); err != nil {
		slog.Warn("Failed to roll a background agent's cost up", "session", childSessionID, "error", err)
	}
}

// endBranchBackgroundAgents takes a finished branch's background agents
// with it. The inbox closes first, so an agent that unwinds under the stop
// finds nobody to tell and wakes nothing.
func (c *coordinator) endBranchBackgroundAgents(branchSessionID string) {
	c.notices.Close(branchSessionID)
	c.background.stopAll(branchSessionID)
}

func backgroundAgentNotice(info backgroundAgentInfo, status tools.BackgroundAgentStatus, outcome subAgentOutcome, banner string) tools.BackgroundAgentNotice {
	label := info.Task
	if label == "" {
		label = info.AgentType
	}
	notice := tools.BackgroundAgentNotice{AgentID: info.ID, Status: status}
	if info.Branch {
		if status == tools.BackgroundAgentCompleted {
			notice.Summary = fmt.Sprintf("Branch %q was merged; the user approved the proposal below", label)
			notice.Result = banner + outcome.Text
		} else {
			notice.Summary = fmt.Sprintf("Branch %q ended without being merged", label)
		}
		return notice
	}
	switch status {
	case tools.BackgroundAgentCompleted:
		notice.Summary = fmt.Sprintf("Agent %q completed", label)
		notice.Result = banner + outcome.Text
	case tools.BackgroundAgentFailed:
		notice.Summary = fmt.Sprintf("Agent %q failed", label)
		notice.Result = outcome.Failure
	default:
		notice.Summary = fmt.Sprintf("Agent %q was stopped", label)
	}
	return notice
}

// wakeForNotices runs a notice-only turn on sessionID. It is called from
// inside a finishing turn, so the turn runs on its own goroutine and on the
// coordinator's lifetime rather than on the context of whichever turn
// happened to notice.
func (c *coordinator) wakeForNotices(sessionID string) {
	if c.lifetime == nil {
		return
	}
	go func() {
		_, err := c.run(c.lifetime, SessionAgentCall{SessionID: sessionID, noticeWake: true})
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("Failed to deliver background agent notices", "session", sessionID, "error", err)
		}
	}()
}

// classifyBackgroundOutcome maps how a sub-agent run ended onto the status
// its notice carries. Foreground runs use it too, so one rule decides
// whether a run completed, failed or was stopped. A run that produced an
// answer is completed even if a stop landed at the same moment, because the
// answer is what the parent wants. Cancellation is read from the run's own
// error as well as from ctx, since the sub-session can be cancelled from the
// UI without the agent's context ever being touched.
func classifyBackgroundOutcome(ctx context.Context, outcome subAgentOutcome) tools.BackgroundAgentStatus {
	switch {
	case outcome.Failure == "":
		return tools.BackgroundAgentCompleted
	case ctx.Err() != nil || errors.Is(outcome.Err, context.Canceled):
		return tools.BackgroundAgentStopped
	default:
		return tools.BackgroundAgentFailed
	}
}
