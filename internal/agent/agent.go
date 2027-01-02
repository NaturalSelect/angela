// Package agent is the core orchestration layer for Angela AI agents.
//
// It provides session-based AI agent functionality for managing
// conversations, tool execution, and message handling. It coordinates
// interactions between language models, messages, sessions, and tools while
// handling features like automatic summarization, queuing, and token
// management.
package agent

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/exp/charmtone"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/stringext"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/version"
)

const (
	DefaultSessionName = "Untitled Session"

	// Constants for auto-summarization thresholds

	// streamMaxRetries bounds retries for a single streaming step,
	// covering rate limits, 5xx responses, and mid-stream transport
	// drops (e.g. "unexpected EOF"). With the provider's default 5s
	// initial delay and 2x backoff, this caps the worst-case wait at
	// 5+10+20+40+80 = 155s before the error reaches the user.
	streamMaxRetries = 5

	// NOTE: Matches Cloudflare's idle-connection timeout, after which a silent stream is dead.
	streamIdleTimeout = 2 * time.Minute

	// summaryMaxAttempts bounds how many times Summarize asks the compact
	// agent for a summary when its answer comes back without the
	// <summary> wrapper. The provider-level retries above never see
	// that failure, since the request itself succeeded.
	summaryMaxAttempts = 3

	// attachmentOnlyPrompt substitutes for the current turn's prompt text
	// when the user sends attachments with no typed message: fantasy's
	// Agent.Stream rejects an empty prompt whenever files are attached.
	attachmentOnlyPrompt = "Review the attached file(s)."

	// summaryTagOpen and summaryTagClose delimit the compact agent's
	// actual answer. Summarize rejects any response that doesn't
	// contain them (see extractSummaryTag) instead of trusting that
	// end_turn means the model did what it was asked — a model that
	// ignores the compact prompt and just continues the task in
	// plain prose still finishes cleanly, and accepting that as the
	// summary would silently discard everything before it.
	summaryTagOpen  = "<summary>"
	summaryTagClose = "</summary>"

	// compactSummaryFormatInstruction is appended to every compact
	// agent's system prompt by Summarize itself, rather than relying
	// on summary.md alone: a host agent can point CompactAgent at any
	// agent ID (built-in or custom), whose own prompt knows nothing
	// about summaryTagOpen/summaryTagClose. Appending it here keeps
	// the sentinel enforced no matter which agent ends up resolved
	// for the compact role. A compact agent that shares its host's
	// system prompt carries it at the end of the last user message
	// instead, so the system prompt stays identical to the host's.
	compactSummaryFormatInstruction = "\n\nStrict output format requirement, independent of anything else above: wrap your entire response in " +
		summaryTagOpen + " and " + summaryTagClose + " tags, with nothing before the opening tag or after the closing tag."
)

var userAgent = fmt.Sprintf("Angela/%s", version.Version)

// clientStates snapshots the MCP servers, or nothing when no client set
// is wired.
func clientStates(clients *mcp.ClientSet) map[string]mcp.ClientInfo {
	if clients == nil {
		return nil
	}
	return clients.GetStates()
}

func (a *sessionAgent) mcpStates() map[string]mcp.ClientInfo {
	return clientStates(a.mcpClients)
}

// withMCPInstructions appends the instructions every connected MCP
// server advertises to a system prompt.
func withMCPInstructions(systemPrompt string, states map[string]mcp.ClientInfo) string {
	var instructions strings.Builder
	for _, name := range slices.Sorted(maps.Keys(states)) {
		server := states[name]
		if server.State != mcp.StateConnected {
			continue
		}
		if s := server.Client.InitializeResult().Instructions; s != "" {
			instructions.WriteString(s)
			instructions.WriteString("\n\n")
		}
	}
	if s := instructions.String(); s != "" {
		systemPrompt += "\n\n<mcp-instructions>\n" + s + "\n</mcp-instructions>"
	}
	return systemPrompt
}

// finalizeStepMessages turns the messages of one step into what goes
// on the wire: image tool previews, media workarounds, cache breakpoints
// and the provider's system prompt prefix. Summarization goes through it
// too, so a summary request lays its cache breakpoints out exactly like
// the turn it summarizes.
func (a *sessionAgent) finalizeStepMessages(msgs []fantasy.Message, model Model, promptPrefix string) []fantasy.Message {
	if a.imageToolContext != nil && !a.imageToolContext() {
		msgs = dropImageToolMedia(msgs)
	}
	msgs = model.AttachmentFormats.projectUserFiles(msgs)
	msgs = a.workaroundProviderMediaLimitations(msgs, model)

	applyCacheBreakpoints(msgs, model)

	return prependSystemPromptPrefix(msgs, promptPrefix)
}

// prependSystemPromptPrefix puts the provider's system prompt prefix in
// front of msgs as a system message of its own.
func prependSystemPromptPrefix(msgs []fantasy.Message, prefix string) []fantasy.Message {
	if prefix == "" {
		return msgs
	}
	return append([]fantasy.Message{fantasy.NewSystemMessage(prefix)}, msgs...)
}

// bindRequestTools binds r's tools and puts the cache breakpoint on the
// last one.
func (a *sessionAgent) bindRequestTools(r resolvedAgent) []fantasy.AgentTool {
	bound := r.bindTools()
	if len(bound) > 0 {
		bound[len(bound)-1].SetProviderOptions(getCacheControlOptions(r.Model.PromptCacheTTL))
	}
	return bound
}

// newRequestAgent builds the fantasy agent for one request on r with the
// tools bindRequestTools returned for it.
func newRequestAgent(r resolvedAgent, bound []fantasy.AgentTool, opts ...fantasy.AgentOption) fantasy.Agent {
	return fantasy.NewAgent(r.Model.Model, append([]fantasy.AgentOption{
		fantasy.WithSystemPrompt(r.SystemPrompt),
		fantasy.WithTools(bound...),
		fantasy.WithMaxParallelToolCalls(r.MaxParallelToolCalls),
		fantasy.WithUserAgent(userAgent),
		fantasy.WithStreamIdleTimeout(streamIdleTimeout),
	}, opts...)...)
}

// prepareStepFor returns the PrepareStep of a one-shot request on r: it
// drops the cache breakpoints a previous step left and finalizes the
// step's messages.
func (a *sessionAgent) prepareStepFor(r resolvedAgent) fantasy.PrepareStepFunction {
	return func(ctx context.Context, options fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
		prepared.Messages = options.Messages
		for i := range prepared.Messages {
			prepared.Messages[i].ProviderOptions = nil
		}
		prepared.Messages = a.finalizeStepMessages(prepared.Messages, r.Model, r.SystemPromptPrefix)
		return ctx, prepared, nil
	}
}

// Used to remove <think> tags from generated titles.
var (
	thinkTagRegex       = regexp.MustCompile(`(?s)<think>.*?</think>`)
	orphanThinkTagRegex = regexp.MustCompile(`</?think>`)
)

// NOTE: An empty SessionID marks a submission rejected before it owned a turn.
type RunResult struct {
	notify.RunComplete
	FinishReason message.FinishReason
	Result       *fantasy.AgentResult
	Err          error
}

type SessionAgentCall struct {
	SessionID string
	// Agent is the immutable agent this turn runs on, resolved by the
	// coordinator when the turn was dispatched. Nothing may mutate it
	// mid-turn; a config change lands on the next turn's resolution.
	Agent resolvedAgent
	// NOTE: Identified calls run as separate turns instead of folding into an active turn.
	RunID                    string
	Prompt                   string
	ProviderOptions          fantasy.ProviderOptions
	SummarizeProviderOptions fantasy.ProviderOptions
	// Compact carries the model and system prompt used when this turn
	// overflows the context window and auto-summarization kicks in.
	Compact resolvedAgent
	// SummarizeOnAuthRefresh refreshes credentials for the compact
	// model's provider. It is separate from OnAuthRefresh because
	// compaction can run on a different provider than the turn that
	// triggered it: one shared callback would answer the compact
	// model's 401 by refreshing the running model's credentials,
	// leaving the actual failure in place.
	SummarizeOnAuthRefresh func(context.Context, *fantasy.ProviderError) error
	Attachments            []message.Attachment
	PromptContext          message.PromptContext
	MaxOutputTokens        int64
	Temperature            *float64
	TopP                   *float64
	TopK                   *int64
	FrequencyPenalty       *float64
	PresencePenalty        *float64
	NonInteractive         bool
	onComplete             func(RunResult)
	queuedCtx              context.Context
	pending                *queuedWrite
	// Accepted, when non-nil, is the accept reservation taken by
	// BeginAccepted before the call was dispatched onto a goroutine.
	// Run consumes it under dispatchMu[SessionID] once the accepted ->
	// (cancel-on-entry | queued | active) transition has been chosen.
	// When nil (callers like AppWorkspace.AgentRun), behavior is
	// unchanged and no accept tracking applies.
	Accepted *AcceptedRun

	branchEnded <-chan struct{}

	// Resolve, when non-nil, re-resolves the agent for a call that
	// starts a new turn after sitting in the queue, so a model or
	// agent the user changed while the prompt waited takes effect on
	// it. Prompts folded into the turn already running never come
	// through here: they belong to that turn and keep its agent.
	Resolve func(context.Context, SessionAgentCall) (SessionAgentCall, error)
	// acceptSeq carries the accept sequence of the handle that produced
	// this call after it has been enqueued and its Accepted handle
	// stripped. The queue-drain paths compare it against a session's
	// cancel mark so a follow-up queued before a cancel is dropped while
	// one queued after the cancel survives. 0 means untracked (an
	// in-process enqueue with no accept reservation), which the drain
	// paths treat as covered by any present mark, preserving the
	// pre-sequence behavior.
	acceptSeq uint64
	// OnAuthRefresh, when non-nil, is called by fantasy when a stream
	// fails with an authentication error (HTTP 401). The callback should
	// refresh credentials and return nil on success, in which case
	// fantasy retries the stream transparently. Returning an error
	// surfaces the original auth error without retry.
	OnAuthRefresh func(ctx context.Context, err *fantasy.ProviderError) error
	// NOTE: Only typed text is translated, not attachments or tool prompts.
	typed bool
	// internal marks a queue entry synthesized by the harness itself
	// (currently only the resume-after-summarize continuation enqueued
	// by enqueueResumeBeforeSummarize) rather than submitted by a user
	// or an external caller. User-facing queue accessors (QueuedPrompts,
	// QueuedPromptsList, TakeQueuedPrompts) skip these entries so the
	// UI never shows or lets the user pop an implementation detail of
	// auto-compaction. Cancel/ClearQueue still remove internal entries
	// from the queue like any other; only their visibility to the user
	// differs. It is cleared once a call becomes the active turn in
	// Run's Idle branch.
	internal bool
	// noticeWake marks a call that carries no prompt of its own and
	// exists only to deliver pending background-agent notices. Run drops
	// it unless the session is idle, since a busy or about-to-run session
	// delivers the notices itself, and fills in the prompt from the inbox
	// when it does run.
	noticeWake bool
}

type SessionAgent interface {
	Run(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)
	BeginAccepted(sessionID string) *AcceptedRun
	// LockSession blocks until it can guarantee sessionID is not about
	// to transition to a new active turn, then returns a release func
	// the caller must call exactly once. It shares the same
	// per-session dispatch mutex Run takes for its own
	// busy-check-and-register step, so holding it across a multi-step
	// operation (e.g. undo) makes that operation atomic against a
	// concurrent Run on the same session.
	LockSession(sessionID string) func()
	Cancel(sessionID string)
	CancelAll()
	IsSessionBusy(sessionID string) bool
	IsBusy() bool
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []message.QueuedPrompt
	// TakeQueuedPrompts atomically removes and returns every
	// user-queued prompt for sessionID, complete with attachment bytes
	// (unlike QueuedPromptsList, which strips them for cheap polling).
	// Internal entries (the resume-after-summarize continuation) are
	// left in the queue untouched. Used to restore queued prompts to
	// the editor (Esc, cancel, or a failed auto-summarize) without
	// losing attachment content.
	TakeQueuedPrompts(sessionID string) []message.QueuedPrompt
	ClearQueue(sessionID string)
	Summarize(context.Context, string, resolvedAgent, fantasy.ProviderOptions, func(context.Context, *fantasy.ProviderError) error) error
	// SideQuestion answers a one-off question from a session's existing
	// context without joining the turn queue, taking the per-session
	// lock, or writing anything to the session's message history.
	SideQuestion(ctx context.Context, sessionID, question string, promptContext message.PromptContext, resolved resolvedAgent, opts fantasy.ProviderOptions) (string, error)
	AgentID() string
}

type Model struct {
	dataMasking       bool
	Model             fantasy.LanguageModel
	CatwalkCfg        config.ProviderModel
	AttachmentFormats AttachmentFormats
	ModelCfg          config.SelectedModel
	FlatRate          bool

	// Think is the resolved thinking state for this run: the catalog/
	// variant default, overridden by any explicit session pick.
	Think bool

	// PromptCacheTTL is how long the cache breakpoints this model's requests
	// carry live. Empty means the API default.
	PromptCacheTTL anthropic.CacheTTL

	// Variants names the parameter presets already folded into
	// CatwalkCfg, in the order they were applied, kept so the session
	// record can name what ran. It is empty when the model ran on its
	// baseline parameters.
	Variants config.VariantStack
}

// activeCancel wraps a context.CancelFunc with a unique pointer identity.
// The pointer is used for compare-and-delete in the dispatch completion path:
// when a finishing run's deferred cleanup fires, it must only remove its own
// entry — not a newer run's entry that was installed in the window between
// the explicit Del and the function return.
type activeCancel struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// NOTE: Hold the dispatch lock until the new owner is visible.
func (s *runState) registerTurn(ctx context.Context, sessionID string) *activeCancel {
	genCtx, cancel := context.WithCancel(withModelSession(ctx, sessionID))
	ac := &activeCancel{ctx: genCtx, cancel: cancel}
	s.activeRequests.Set(sessionID, ac)
	return ac
}

// setThinkingStart records when the model began the step now running in the
// session; the zero time clears it.
//
// NOTE: A failed write only costs the status line its clock, so it is
// logged and never interrupts the run. It detaches from ctx's cancellation
// so a canceled run still clears its clock.
func (a *sessionAgent) setThinkingStart(ctx context.Context, sessionID string, at time.Time) {
	err := a.sessions.SetThinkingStartedAt(context.WithoutCancel(ctx), sessionID, at)
	if err != nil && !errors.Is(err, session.ErrSessionNotFound) {
		slog.Warn("Failed to record thinking start", "session_id", sessionID, "error", err)
	}
}

// endThinking clears the session's thinking clock while ac still owns it.
//
// NOTE: A run that handed the session over must not wipe the clock of the
// run that took it.
func (a *sessionAgent) endThinking(ctx context.Context, sessionID string, ac *activeCancel) {
	if cur, ok := a.activeRequests.Get(sessionID); !ok || cur != ac {
		return
	}
	a.setThinkingStart(ctx, sessionID, time.Time{})
}

type sessionAgent struct {
	mcpClients  *mcp.ClientSet
	isSubAgent  bool
	agentID     string
	sessions    session.Service
	messages    message.Service
	compaction  *config.CompactionOptions
	isYolo      bool
	notify      pubsub.Publisher[notify.Notification]
	runComplete pubsub.Publisher[notify.RunComplete]

	// generateTitle, when non-nil, is fired once per session on the
	// first user prompt. The agent decides when a title is needed; the
	// caller owns which model and prompt produce it.
	generateTitle func(ctx context.Context, sessionID string, input titleInput)

	translateInput      func(ctx context.Context, user *message.Message) (string, translationEstimate, error)
	translateReply      func(reply message.Message)
	compactTranslations func(sessionID string)

	skillTracker *skills.Tracker

	// reminders holds the user's standing notices from config, snapshotted
	// when the agent is built, the same way compaction is.
	reminders []string

	// NOTE: Read per request so a config change lands on the next one; nil allows the image.
	imageToolContext func() bool

	// NOTE: Read per turn, since the user can enter the sandbox mid-session.
	inSandbox func() bool

	// notices holds background-agent notices not yet shown to a model.
	// May be nil.
	notices *noticeInbox
	// wakeForNotices starts a notice-only turn for a session. May be nil.
	wakeForNotices func(sessionID string)
	// runningBackgroundAgents lists the background agents a session still
	// has running, so a summary can carry their ids across compaction.
	// May be nil.
	runningBackgroundAgents func(sessionID string) []backgroundAgentInfo

	// runState carries everything keyed by session ID that decides
	// whether a prompt runs now, queues, or is dropped by a cancel.
	*runState
}

type SessionAgentOptions struct {
	MCPClients  *mcp.ClientSet
	IsSubAgent  bool
	AgentID     string
	Compaction  *config.CompactionOptions
	IsYolo      bool
	Sessions    session.Service
	Messages    message.Service
	Notify      pubsub.Publisher[notify.Notification]
	RunComplete pubsub.Publisher[notify.RunComplete]

	// GenerateTitle, when non-nil, is called once per session on the
	// first user prompt.
	GenerateTitle func(ctx context.Context, sessionID string, input titleInput)

	TranslateInput      func(ctx context.Context, user *message.Message) (string, translationEstimate, error)
	TranslateReply      func(reply message.Message)
	CompactTranslations func(sessionID string)

	SkillTracker *skills.Tracker

	// Reminders holds the user's standing notices from config.
	Reminders []string

	// NOTE: Nil means the preview image of an image tool result may go to the model.
	ImageToolContext func() bool

	InSandbox func() bool

	// Notices holds the background-agent notices awaiting delivery. It is
	// shared by every executor of a coordinator. Nil means the feature is
	// off and no notice is ever delivered.
	Notices *noticeInbox
	// WakeForNotices, when non-nil, starts a turn for an idle session
	// that still has notices waiting once a turn ends normally.
	WakeForNotices func(sessionID string)
	// RunningBackgroundAgents reports the agents a session launched that
	// have not finished. Nil means none are ever reported.
	RunningBackgroundAgents func(sessionID string) []backgroundAgentInfo
}

func NewSessionAgent(
	opts SessionAgentOptions,
) SessionAgent {
	return &sessionAgent{
		isSubAgent:          opts.IsSubAgent,
		mcpClients:          opts.MCPClients,
		agentID:             opts.AgentID,
		sessions:            opts.Sessions,
		messages:            opts.Messages,
		compaction:          opts.Compaction,
		isYolo:              opts.IsYolo,
		notify:              opts.Notify,
		runComplete:         opts.RunComplete,
		generateTitle:       opts.GenerateTitle,
		translateInput:      opts.TranslateInput,
		translateReply:      opts.TranslateReply,
		compactTranslations: opts.CompactTranslations,
		skillTracker:        opts.SkillTracker,
		reminders:           opts.Reminders,
		imageToolContext:    opts.ImageToolContext,
		inSandbox:           opts.InSandbox,
		notices:             opts.Notices,
		wakeForNotices:      opts.WakeForNotices,

		runningBackgroundAgents: opts.RunningBackgroundAgents,

		runState: newRunState(),
	}
}

// AcceptedRun owns exactly one accept reservation taken by
// BeginAccepted. It is the only carrier of accept-state across the
// Coordinator.Submit / sessionAgent.Run layers: a
// counter > 0 means a dispatched prompt is in flight and has not yet
// completed the dispatch handoff in Run. Close is the only way to
// release the reservation and is idempotent.
type AcceptedRun struct {
	release   func()
	refused   error
	state     *runState
	sessionID string
	// seq is the monotonic accept sequence stamped by BeginAccepted. A
	// cancel covers this handle iff seq is at or below the session's
	// cancel mark, so a handle accepted after a cancel (higher seq) is
	// never poisoned by it.
	seq  uint64
	done atomic.Bool
	// NOTE: Branch follow-ups must wait for the opening dispatch decision.
	registered chan struct{}
}

// Close decrements the accept counter for this reservation. It is safe
// to call multiple times; only the first call has effect.
func (r *AcceptedRun) Close() {
	if r == nil {
		return
	}
	if !r.done.CompareAndSwap(false, true) {
		return
	}
	if r.refused != nil {
		return
	}
	r.state.endAccepted(r.sessionID)
	if r.release != nil {
		r.release()
	}
	if r.registered != nil {
		close(r.registered)
	}
}

// SessionID exposes the session this reservation is for so the run path
// can use it without an extra parameter.
func (r *AcceptedRun) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

// NOTE: Internal continuations share the active turn's completion and must not finish it twice.
func (a *sessionAgent) publishCanceledQueueDrops(drops []SessionAgentCall) {
	var hasRunID bool
	for _, d := range drops {
		if d.RunID != "" && !d.internal {
			hasRunID = true
			break
		}
	}
	if !hasRunID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, d := range drops {
		if d.RunID == "" || d.internal {
			continue
		}
		a.publishRunComplete(ctx, d, RunResult{RunComplete: notify.RunComplete{
			SessionID: d.SessionID,
			RunID:     d.RunID,
			Cancelled: true,
		}, Err: context.Canceled})
	}
}

// NOTE: A model built before refresh still holds the rejected credentials.
func authRefreshRebuilding(
	sessionID string,
	agent resolvedAgent,
	onAuthRefresh func(context.Context, *fantasy.ProviderError) error,
	retryModel *atomic.Pointer[fantasy.LanguageModel],
) func(context.Context, *fantasy.ProviderError) error {
	if onAuthRefresh == nil {
		return nil
	}
	return func(ctx context.Context, providerErr *fantasy.ProviderError) error {
		// NOTE: Only this retry receives the literal key.
		var retry apiKeyRetry
		ctx = context.WithValue(ctx, apiKeyRetryContext{}, &retry)
		if err := onAuthRefresh(ctx, providerErr); err != nil {
			return err
		}
		if agent.RebuildModel == nil {
			return nil
		}
		rebuilt, err := agent.RebuildModel(ctx)
		if err != nil {
			slog.Error("Failed to rebuild the model after refreshing credentials",
				"session_id", sessionID, "error", err)
			return err
		}
		retryModel.Store(&rebuilt)
		return nil
	}
}

func (a *sessionAgent) releaseWithoutHandoff(sessionID string, owner *activeCancel) {
	unlock := a.LockSession(sessionID)
	var dropped []SessionAgentCall
	if a.activeRequests.CompareAndDelete(sessionID, owner) {
		dropped = a.takeQueuedCalls(sessionID, func(call SessionAgentCall) bool { return !call.internal && call.onComplete != nil })
		// NOTE: A later UI error handler cannot tell whose queue it sees.
		if slot, ok := owner.ctx.Value(dispatchKey(sessionID)).(DispatchSlot); ok {
			unsaved := a.takeQueuedCalls(sessionID, func(call SessionAgentCall) bool { return !call.internal && call.RunID == "" })
			for _, call := range unsaved {
				slot.result.unsaved = append(slot.result.unsaved, message.QueuedPrompt{Prompt: call.Prompt, Attachments: call.Attachments})
			}
		}
	}
	unlock()
	a.publishCanceledQueueDrops(dropped)
}

// NOTE: A pending write can still commit after cancellation.
func (a *sessionAgent) takeQueue(sessionID string) []SessionAgentCall {
	dropped := a.takeQueuedCalls(sessionID, func(call SessionAgentCall) bool {
		if call.pending == nil {
			return true
		}
		call.pending.withdraw()
		return false
	})
	if len(dropped) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID, "count", len(dropped))
	}
	return dropped
}

// persistCanceledTurn writes the user/assistant records for a turn that
// was canceled before (or just as) streaming would have produced them.
// It creates the user message only when it was not already created by an
// earlier createUserMessage call (userMsgCreated), then writes an
// assistant message with FinishReasonCanceled. Both writes use
// context.WithoutCancel(ctx) so workspace shutdown (which cancels the run
// context) can't drop them.
func (a *sessionAgent) persistCanceledTurn(ctx context.Context, call SessionAgentCall, userMsgCreated bool) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if !userMsgCreated {
		if _, err := a.createUserMessage(writeCtx, call); err != nil {
			return err
		}
	}
	model := call.Agent.Model
	assistant, err := a.messages.Create(writeCtx, call.SessionID, message.CreateMessageParams{
		Role:     message.Assistant,
		Parts:    []message.ContentPart{},
		Model:    model.ModelCfg.Model,
		Provider: model.ModelCfg.Provider,
		Agent:    call.Agent.ID,
	})
	if err != nil {
		return err
	}
	assistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
	return a.messages.Update(writeCtx, assistant)
}

func (a *sessionAgent) completeTurn(ctx context.Context, call SessionAgentCall, assistant *message.Message, result *fantasy.AgentResult, err error) {
	end := RunResult{
		RunComplete: notify.RunComplete{SessionID: call.SessionID, RunID: call.RunID},
		Result:      result,
		Err:         err,
	}
	if assistant != nil {
		end.MessageID = assistant.ID
		end.Text = assistant.Content().String()
		end.FinishReason = assistant.FinishReason()
	}
	switch {
	case err != nil:
		end.Error = err.Error()
		end.Cancelled = errors.Is(err, context.Canceled)
	case ctx.Err() != nil:
		end.Cancelled = true
	default:
		end.Truncated = OutputTruncated(result)
	}
	a.publishRunComplete(ctx, call, end)
}

func (a *sessionAgent) publishRunComplete(ctx context.Context, call SessionAgentCall, complete RunResult) {
	if call.onComplete != nil {
		call.onComplete(complete)
	}
	if a.runComplete == nil {
		return
	}
	a.runComplete.PublishMustDeliver(ctx, pubsub.UpdatedEvent, complete.RunComplete)
}

// ValidateCall performs the cheap structural validation that
// sessionAgent.Run requires before a call can be dispatched: a call must
// carry either a non-empty prompt or at least one attachment, and it must
// name a session. It is exported so callers that accept a run before
// dispatching it can apply the same checks and keep the error contract
// consistent.
func ValidateCall(call SessionAgentCall) error {
	if call.Prompt == "" && len(call.Attachments) == 0 && !call.noticeWake {
		return ErrEmptyPrompt
	}
	if call.SessionID == "" {
		return ErrSessionMissing
	}
	return nil
}

func (a *sessionAgent) Run(ctx context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
	if err := ValidateCall(call); err != nil {
		return nil, err
	}
	if err := call.Agent.validateAttachments(call.Attachments); err != nil {
		return nil, err
	}

	// Serialize the dispatch decision (cancel-on-entry | queued | active)
	// against a concurrent Cancel. Cancel takes the same per-session lock, so
	// every cancel observes at least one of: a cancel mark, an activeRequests
	// entry, or a messageQueue entry it then clears. Holding the lock across
	// the busy check and the active registration also makes them atomic, so
	// two concurrent in-process callers — a burst of channel events, or a
	// channel event racing a typed prompt — cannot both pass the busy check
	// and start two runs on the same session.
	sessMu := a.sessionMu(call.SessionID)
	sessMu.Lock()

	// NOTE: Merge and abandonment close admission before taking this lock.
	// Reject unsent prompts before cancellation can persist them.
	if call.branchClosed() {
		call.Accepted.Close()
		sessMu.Unlock()
		return nil, ErrBranchNotReady
	}

	if call.Accepted != nil && a.canceledBySeq(call.SessionID, call.Accepted.seq) {
		// Cancel-on-entry: a cancel arrived while this accepted run was
		// dispatched but not yet active, and this handle's accept sequence
		// is at or below the session's cancel mark. The mark is left in
		// place so sibling handles it also covers observe the same cancel;
		// release the accept reservation, drop the lock, and persist a
		// canceled turn without entering Stream.
		call.Accepted.Close()
		sessMu.Unlock()
		complete := notify.RunComplete{
			SessionID: call.SessionID,
			RunID:     call.RunID,
			Cancelled: true,
		}
		if err := a.persistCanceledTurn(ctx, call, false); err != nil {
			complete.Error = err.Error()
			a.publishRunComplete(ctx, call, RunResult{RunComplete: complete, Err: err})
			return nil, err
		}
		a.publishRunComplete(ctx, call, RunResult{RunComplete: complete, Err: context.Canceled})
		return nil, nil
	}

	if call.noticeWake && (a.IsSessionBusy(call.SessionID) || a.hasAccepted(call.SessionID)) {
		// NOTE: A busy session delivers pending notices at its next step,
		// and an accepted prompt delivers them when its turn starts, so a
		// wake that finds either has nothing left to do.
		sessMu.Unlock()
		return nil, nil
	}

	if a.IsSessionBusy(call.SessionID) {
		// Busy: an earlier prompt is active. Queue this call so it is
		// folded into (or sequenced after) the active turn, and release any
		// accept reservation. A Cancel arriving after this point sees the
		// active entry and clears the queue.
		if call.onComplete != nil {
			call.queuedCtx = ctx
		}
		a.enqueueCall(call)
		if call.Accepted != nil {
			call.Accepted.Close()
		}
		sessMu.Unlock()
		signalDispatched(ctx, call.SessionID)
		return nil, nil
	}

	// A wake turn's prompt is the notices themselves. They are taken
	// under the lock so the decision to run and the claim on them are one
	// step.
	var wakeNotices []string
	if call.noticeWake {
		wakeNotices = a.notices.Take(call.SessionID)
		if len(wakeNotices) == 0 {
			sessMu.Unlock()
			return nil, nil
		}
		call.Prompt = wrapNotices(wakeNotices)
		// NOTE: The notices are consumed, so a resume copy of this call
		// must run as an ordinary prompt instead of taking again.
		call.noticeWake = false
	}

	// Idle: become the active run. Register the cancel func before dropping
	// the lock so a Cancel that arrives between here and assistant creation
	// is not lost.
	ac := a.registerTurn(ctx, call.SessionID)
	if call.Accepted != nil {
		call.Accepted.Close()
	}
	sessMu.Unlock()
	signalDispatched(ctx, call.SessionID)
	return a.runActive(ctx, call, ac, wakeNotices)
}

func (a *sessionAgent) runActive(ctx context.Context, call SessionAgentCall, ac *activeCancel, wakeNotices []string) (result *fantasy.AgentResult, retErr error) {
	genCtx, cancel := ac.ctx, ac.cancel
	startsFromUser := len(wakeNotices) == 0 && !call.internal
	call.internal = false
	var userMsgCreated bool
	defer cancel()
	// Conditional cleanup: only remove our entry if it hasn't been replaced
	// by a newer run. Without this guard, the deferred Del fires after a
	// concurrent run registers in the completion window, silently wiping
	// the new run's cancel and breaking cancellation.
	defer a.releaseWithoutHandoff(call.SessionID, ac)
	defer a.endThinking(ctx, call.SessionID, ac)
	// A wake that fails before its prompt is stored must not swallow the
	// results it was sent to deliver.
	defer func() {
		if !userMsgCreated {
			a.notices.Requeue(call.SessionID, wakeNotices)
			// NOTE: The initial prompt has no queue entry until its write fails.
			if retErr != nil && startsFromUser && call.pending == nil && call.RunID == "" && ctx.Value(dispatchKey(call.SessionID)) != nil {
				a.prependCall(call)
			}
		}
	}()

	mcpIdentities := make(map[string]tools.MCPIdentity)
	for _, tool := range call.Agent.FormalTools {
		if id, ok := tool.(tools.MCPIdentity); ok {
			mcpIdentities[tool.Info().Name] = id
		}
	}
	newToolCall := func(id, name string) message.ToolCall {
		tc := message.ToolCall{ID: id, Name: name}
		if source := mcpIdentities[name]; source != nil {
			tc.MCPServer, tc.MCPTool = source.MCP(), source.MCPToolName()
		}
		return tc
	}
	runModel := call.Agent.Model
	promptPrefix := call.Agent.SystemPromptPrefix

	boundTools := a.bindRequestTools(call.Agent)
	agent := newRequestAgent(call.Agent, boundTools)

	// Add the session to the context. The run context (genCtx) and its
	// cancel func were already created and registered under the dispatch
	// mutex above for both the accepted and in-process paths.
	ctx = withModelSession(ctx, call.SessionID)
	// skipRunComplete is set just before the queued-recursion path so
	// the outer Run doesn't publish a RunComplete that would race
	// with — and be superseded by — the recursive call's own
	// RunComplete (each queued user prompt is its own turn and
	// publishes exactly one terminal event).
	var skipRunComplete bool
	// currentAssistant is declared here so the deferred RunComplete
	// publish below can capture the pointer that PrepareStep will
	// later (re)assign for each streaming step. The final assistant
	// message of the turn is the value reachable through this
	// pointer when the defer runs.
	var currentAssistant *message.Message
	// Drain any debounced message updates before returning. message.Service
	// already flushes synchronously on terminal updates, but a defer here
	// guarantees the contract at every Run exit (success, error, panic
	// recovery upstream) without callers needing to know.
	//
	// After the flush completes — meaning all per-message
	// Publish(UpdatedEvent) calls have fired and been buffered into
	// every subscriber's channel — publish the authoritative
	// RunComplete event for this turn. The flush-then-publish order
	// gives well-behaved clients the best chance of seeing the final
	// message event before RunComplete; the embedded Text field
	// reconciles for clients that observe the events out of order
	// (the pubsub broker fan-in does not serialize publishes from
	// different upstream brokers).
	defer func() {
		// Use a context detached from the run context: workspace
		// shutdown cancels ctx before this goroutine returns, but the
		// buffered streaming deltas must still land before the DB is
		// closed. A short timeout bounds the flush.
		flushCtx, flushCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer flushCancel()
		if flushErr := a.messages.FlushAll(flushCtx); flushErr != nil {
			slog.Error("Failed to flush pending message updates after run", "error", flushErr)
		}
		if skipRunComplete {
			return
		}
		a.completeTurn(ctx, call, currentAssistant, result, retErr)
	}()

	// NOTE: A queued prompt can start on a different model after re-resolution.
	if startsFromUser {
		if err := call.Agent.validateAttachments(call.Attachments); err != nil {
			return nil, err
		}
	}

	sessionLock := sync.Mutex{}
	currentSession, err := a.sessions.Get(ctx, call.SessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}
	msgs, err := getSessionMessages(ctx, a.messages, currentSession)
	if err != nil {
		return nil, fmt.Errorf("failed to get session messages: %w", err)
	}
	history, files := a.preparePrompt(msgs, runModel.CatwalkCfg.SupportsImages, call.Attachments...)
	failedMCP, pendingMCP := a.unavailableMCPServers()
	var runningBackground []string
	if a.runningBackgroundAgents != nil {
		runningBackground = describeRunningBackgroundAgents(a.runningBackgroundAgents(call.SessionID))
	}
	// Reminders are persisted as ordinary User-role messages ahead of
	// this turn's prompt instead of only appended to history in
	// memory. Once written they never move, so replaying the session
	// next turn reads them back at this same position rather than
	// recomputing a fresh set somewhere else in the transcript. That
	// keeps the prefix this turn sends byte-identical to what next
	// turn will send for it — required both for providers with
	// explicit cache breakpoints and ones (e.g. the OpenAI SDK) that
	// cache purely on prefix identity with no breakpoints to anchor.
	var promptNotices []string
	for _, notice := range reminder.Collect(reminder.DefaultSources(), reminder.State{
		IsSubAgent:           a.isSubAgent,
		TurnsSinceTodos:      turnsSinceTodosCall(msgs),
		Compacted:            currentSession.SummaryMessageID != "",
		TurnsSinceCompaction: assistantTurns(msgs),
		LoadedSkills:         a.skillTracker.LoadedNames(call.SessionID),
		FailedMCPServers:     failedMCP,
		PendingMCPServers:    pendingMCP,
		UserReminders:        a.reminders,
		CanDispatch:          hasAgentTool(call.Agent.ActualTools),
		CanUseTodos:          hasTodosTool(call.Agent.ActualTools),
		InSandbox:            a.inSandbox != nil && a.inSandbox(),
		CanInspect:           hasTool(call.Agent.ActualTools, toolnames.AngelaInfo),

		RunningBackgroundAgents: runningBackground,
	}) {
		slog.Debug("Injecting system reminder", "source", notice.Source, "session_id", call.SessionID)
		promptNotices = append(promptNotices, reminder.Wrap(notice.Text))
	}

	var lastEnvironment reminder.TurnEnvironment
	if call.Agent.readEnvironment != nil {
		lastEnvironment = message.LastTurnEnvironment(msgs)
		if len(wakeNotices) == 0 {
			promptNotices, lastEnvironment = call.Agent.readEnvironment(genCtx).AppendTo(promptNotices, lastEnvironment)
		}
	}
	lastContext := message.LastPromptContext(msgs)
	if startsFromUser {
		promptNotices, lastContext = call.PromptContext.AppendTo(promptNotices, lastContext)
	}

	// Background-agent notices that arrived while the session was idle or
	// between turns go in one reminder ahead of the prompt, for the same
	// replay-stability reason as the reminders above. A wake turn already
	// carries its notices as the prompt, so this finds nothing for it.
	pending := a.notices.Take(call.SessionID)
	if len(pending) > 0 {
		promptNotices = append(promptNotices, wrapNotices(pending))
	}

	// Add the user message to the session, after any reminders above
	// so replay next turn sees them in the same order they were
	// actually sent this turn.
	stored, err := a.storePrompt(ctx, call, promptNotices)
	if stored == nil {
		a.notices.Requeue(call.SessionID, pending)
		if err != nil {
			return nil, err
		}
		// NOTE: Esc reclaimed this prompt before its turn could start.
		skipRunComplete = true
		if next := a.dequeueNext(ctx, call, ac, false); next != nil {
			return a.runDequeued(ctx, next)
		}
		return nil, nil
	}
	userMsgCreated = true
	history = append(history, stored.intro...)
	call.pending = nil
	if startsFromUser {
		a.translateStoredInput(genCtx, &call, &stored.user)
	}
	if a.shouldGenerateTitle(currentSession, msgs) {
		titleCtx := WithInitialTitle(context.WithoutCancel(ctx), currentSession.Title)
		a.generateTitle(titleCtx, call.SessionID, titleInput{
			text:            callTitlePrompt(call),
			editor:          lastContext,
			media:           stored.user.BinaryContent(),
			priorMediaTypes: priorTitleMediaTypes(msgs),
		})
	}

	startTime := time.Now()
	a.eventPromptSent(call.SessionID, runModel)

	var stepMessages []fantasy.Message
	// NOTE: fantasy rebuilds each step from the original prompt and the
	// replies so far, so a message stored mid-turn would reach the model for
	// one step only. carried is the previous step's prompt before provider
	// adjustments, and carriedBase is how many of fantasy's own messages it
	// was built from.
	var carried []fantasy.Message
	var carriedBase int
	residency := a.skillIndex(call.Agent, call.ProviderOptions)
	var shouldSummarize bool
	// latestFolded is the most recent queued call folded into this turn
	// (see the fold loop in PrepareStep below), if any. A turn
	// interrupted by auto-summarization while mid-tool-use resumes by
	// restating "the initial user request" (message.WrapInterruptedPrompt);
	// without this, that restatement would always quote call.Prompt —
	// this turn's very first message — even when a later message was
	// queued and folded into the same turn, leaving the resumed request
	// stale. Its attachments travel with its prompt so the two never
	// come from different messages.
	var latestFolded *SessionAgentCall
	var sessionEnded bool
	pendingUsage := streamUsage{model: &runModel}
	var stepTTFT time.Duration
	sanitizedToolCalls := make(map[string]bool)
	var toolResultWriteErr, stepWriteErr error
	// NOTE: JobOutput is serial. Its result callback runs before the next
	// job can start, even when the model reuses a tool call ID.
	var job tools.JobReceipt
	maxRetries := streamMaxRetries
	retryAttempt := 0
	retryModel := &atomic.Pointer[fantasy.LanguageModel]{}
	retryModel.Store(&runModel.Model)
	prompt := message.PromptWithTextAttachments(call.Prompt, call.Attachments)
	if prompt == "" && len(files) > 0 {
		prompt = attachmentOnlyPrompt
	}
	result, err = agent.Stream(genCtx, fantasy.AgentStreamCall{
		Prompt:           prompt,
		Files:            files,
		Messages:         history,
		Headers:          sessionHeaders(call.SessionID),
		ProviderOptions:  call.ProviderOptions,
		MaxOutputTokens:  outputTokenLimit(call.MaxOutputTokens),
		TopP:             call.TopP,
		Temperature:      call.Temperature,
		PresencePenalty:  call.PresencePenalty,
		TopK:             call.TopK,
		FrequencyPenalty: call.FrequencyPenalty,
		PrepareStep: func(callContext context.Context, options fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = slices.Concat(carried, options.Messages[carriedBase:])
			residency.prepare(prepared.Messages[len(carried):])
			for i := range prepared.Messages {
				prepared.Messages[i].ProviderOptions = nil
			}

			// NOTE: Keep this turn's bound tools fixed across steps.
			prepared.Tools = boundTools

			// Drain queued follow-up prompts for this step. Calls covered
			// by a cancel recorded while they sat in the queue are dropped:
			// a cancel that arrived after a prompt was queued must not let
			// it run as part of this step. Coverage is per-call by accept
			// sequence so a follow-up queued after the cancel (higher seq)
			// is not dropped. A dropped prompt carrying a RunID still gets
			// its terminal cancelled RunComplete so a caller waiting on it
			// does not hang. Uncanceled prompts without a RunID are folded
			// into this turn; uncanceled prompts with a RunID are left
			// queued so each runs as its own turn (with its own
			// RunComplete) via the recursive run path below.
			fold, canceledRunIDs := a.drainQueueForStep(call.SessionID, &call.Agent)
			a.publishCanceledQueueDrops(canceledRunIDs)
			var intro []string
			nextEnvironment := lastEnvironment
			if len(fold) > 0 {
				intro = []string{reminder.Wrap(foldedPromptStatement)}
				if call.Agent.readEnvironment != nil {
					intro, nextEnvironment = call.Agent.readEnvironment(callContext).AppendTo(intro, lastEnvironment)
				}
			}
			for _, queued := range fold {
				notices, nextContext := queued.PromptContext.AppendTo(intro, lastContext)
				stored, createErr := a.storePrompt(callContext, queued, notices)
				if createErr != nil {
					return callContext, prepared, createErr
				}
				if stored == nil {
					continue
				}
				a.translateStoredInput(callContext, &queued, &stored.user)
				intro = nil
				lastEnvironment = nextEnvironment
				lastContext = nextContext
				prepared.Messages = append(prepared.Messages, stored.intro...)
				prepared.Messages = append(prepared.Messages, stored.user.ToAIMessage()...)
				latestFolded = &queued
			}

			// Notices that arrived since the last step reach the model now
			// rather than after the turn: a finished agent is exactly what
			// the model may be waiting on.
			if pending := a.notices.Take(call.SessionID); len(pending) > 0 {
				noticeMsg, createErr := a.messages.Create(callContext, call.SessionID, message.CreateMessageParams{
					Role:  message.User,
					Parts: []message.ContentPart{message.TextContent{Text: wrapNotices(pending)}},
				})
				if createErr != nil {
					a.notices.Requeue(call.SessionID, pending)
					return callContext, prepared, createErr
				}
				prepared.Messages = append(prepared.Messages, noticeMsg.ToAIMessage()...)
			}

			carried, carriedBase = slices.Clone(prepared.Messages), len(options.Messages)

			prepared.Messages = a.finalizeStepMessages(prepared.Messages, runModel, promptPrefix)
			sessionLock.Lock()
			stepMessages = cloneFantasyMessages(prepared.Messages)
			sessionLock.Unlock()

			var assistantMsg message.Message
			assistantMsg, err = a.messages.Create(callContext, call.SessionID, message.CreateMessageParams{
				Role:     message.Assistant,
				Parts:    []message.ContentPart{},
				Model:    runModel.ModelCfg.Model,
				Provider: runModel.ModelCfg.Provider,
				Agent:    call.Agent.ID,
			})
			if err != nil {
				return callContext, prepared, err
			}
			callContext = tools.WithJobReceipt(callContext, &job)
			callContext = context.WithValue(callContext, tools.MessageIDContextKey, assistantMsg.ID)
			callContext = context.WithValue(callContext, tools.SupportsImagesContextKey, runModel.CatwalkCfg.SupportsImages)
			callContext = context.WithValue(callContext, tools.ModelNameContextKey, runModel.CatwalkCfg.Name)
			clear(sanitizedToolCalls)
			currentAssistant = &assistantMsg
			slog.Info(
				"Model request starting",
				"session_id", call.SessionID,
				"agent", call.Agent.ID,
				"provider", runModel.ModelCfg.Provider,
				"model", runModel.ModelCfg.Model,
				"messages", len(prepared.Messages),
			)
			return callContext, prepared, err
		},
		OnReasoningStart: func(id string, reasoning fantasy.ReasoningContent) error {
			currentAssistant.AppendReasoningContent(reasoning.Text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnReasoningDelta: func(id string, text string) error {
			currentAssistant.AppendReasoningContent(text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnReasoningEnd: func(id string, reasoning fantasy.ReasoningContent) error {
			// handle anthropic signature
			if anthropicData, ok := reasoning.ProviderMetadata[anthropic.Name]; ok {
				if reasoning, ok := anthropicData.(*anthropic.ReasoningOptionMetadata); ok {
					currentAssistant.AppendReasoningSignature(reasoning.Signature)
				}
			}
			if googleData, ok := reasoning.ProviderMetadata[google.Name]; ok {
				if reasoning, ok := googleData.(*google.ReasoningMetadata); ok {
					currentAssistant.AppendThoughtSignature(reasoning.Signature, reasoning.ToolID)
				}
			}
			if openaiData, ok := reasoning.ProviderMetadata[openai.Name]; ok {
				if reasoning, ok := openaiData.(*openai.ResponsesReasoningMetadata); ok {
					currentAssistant.SetReasoningResponsesData(reasoning)
				}
			}
			currentAssistant.FinishThinking()
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnTextDelta: func(id string, text string) error {
			// Strip leading newline from initial text content. This is is
			// particularly important in non-interactive mode where leading
			// newlines are very visible.
			if len(currentAssistant.Parts) == 0 {
				text = strings.TrimPrefix(text, "\n")
			}

			currentAssistant.AppendContent(text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnToolInputStart: func(id string, toolName string) error {
			currentAssistant.AddToolCall(newToolCall(id, toolName))
			// Use parent ctx instead of genCtx to ensure the update succeeds
			// even if the request is canceled mid-stream
			return a.messages.Update(ctx, *currentAssistant)
		},
		MaxRetries: &maxRetries,
		OnChunk: func(part fantasy.StreamPart) error {
			if stepTTFT == 0 && !pendingUsage.started.IsZero() && isModelOutputPart(part.Type) {
				stepTTFT = time.Since(pendingUsage.started)
			}
			return nil
		},
		OnStepStart: func(int) error {
			pendingUsage.started = time.Now()
			stepTTFT = 0
			retryAttempt = 0
			a.setThinkingStart(ctx, call.SessionID, pendingUsage.started)
			return nil
		},
		OnRetry: func(err *fantasy.ProviderError, delay time.Duration) {
			retryAttempt++
			slog.Warn("Provider request failed, retrying", providerRetryLogFields(err, delay)...)
			// Reset streamed content so the retried response doesn't
			// concatenate with partial content from the failed attempt.
			// On the final attempt (no more retries), any partial content
			// stays in the message as useful context beneath the error.
			currentAssistant.ResetStreamedContent()
			if updateErr := a.messages.Update(genCtx, *currentAssistant); updateErr != nil {
				slog.Error("Failed to reset message on retry", "error", updateErr)
			}
			// Surface the retry so a slow-but-recovering connection
			// doesn't read as a hang: without this, the whole
			// retry-plus-backoff window passes with no visible sign
			// of what is happening.
			if a.notify != nil {
				reason := ""
				if err != nil {
					reason = stringext.Capitalize(err.Title)
				}
				a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
					SessionID:        call.SessionID,
					SessionTitle:     currentSession.Title,
					Type:             notify.TypeAgentRetrying,
					RetryAttempt:     retryAttempt,
					RetryMaxAttempts: maxRetries,
					RetryDelay:       delay,
					Message:          reason,
				})
			}
			pendingUsage.retry(err, delay)
			stepTTFT = 0
		},
		OnAuthRefresh: authRefreshRebuilding(call.SessionID, call.Agent, call.OnAuthRefresh, retryModel),
		ModelProvider: func() fantasy.LanguageModel {
			return *retryModel.Load()
		},
		OnToolCall: func(tc fantasy.ToolCallContent) error {
			input, wasSanitized := sanitizeToolInput(tc.ToolName, tc.ToolCallID, tc.Input)
			if wasSanitized {
				sanitizedToolCalls[tc.ToolCallID] = true
			}
			toolCall := newToolCall(tc.ToolCallID, tc.ToolName)
			toolCall.Input = input
			toolCall.Finished = true
			currentAssistant.AddToolCall(toolCall)
			slog.Info(
				"Tool call",
				"session_id", call.SessionID,
				"tool", tc.ToolName,
				"tool_call_id", tc.ToolCallID,
			)
			// Use parent ctx instead of genCtx to ensure the update succeeds
			// even if the request is canceled mid-stream
			return a.messages.Update(ctx, *currentAssistant)
		},
		OnToolResult: func(result fantasy.ToolResultContent) error {
			if toolResultWriteErr != nil {
				return toolResultWriteErr
			}
			toolResult := a.convertToToolResult(result)
			if sanitizedToolCalls[result.ToolCallID] {
				toolResult.Content = "Tool call failed: arguments were not valid JSON. Please check your tool call format and try again."
				toolResult.IsError = true
			}
			// NOTE: Cancellation can precede delivery of a completed batch member.
			writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancelWrite()
			_, createMsgErr := a.messages.Create(writeCtx, currentAssistant.SessionID, message.CreateMessageParams{
				Role: message.Tool,
				Parts: []message.ContentPart{
					toolResult,
				},
			})
			if createMsgErr != nil {
				// NOTE: Fantasy ignores local result callback errors; stop before the next step.
				toolResultWriteErr = fmt.Errorf("persisting tool result %q: %w", result.ToolCallID, createMsgErr)
				cancel()
				return toolResultWriteErr
			}
			if result.ToolName == toolnames.JobOutput && job.Release != nil {
				if !toolResult.IsError {
					job.Release()
				}
				job = tools.JobReceipt{}
			}
			return nil
		},
		OnStreamFinish: func(usage fantasy.Usage, reason fantasy.FinishReason, metadata fantasy.ProviderMetadata) error {
			pendingUsage.record(usage, metadata)
			// NOTE: OnStepFinish would wait for tools before translating.
			if a.translateReply != nil && !call.NonInteractive && genCtx.Err() == nil && reason != fantasy.FinishReasonError {
				a.translateReply(*currentAssistant)
			}
			return nil
		},
		OnStepFinish: func(stepResult fantasy.StepResult) (err error) {
			// NOTE: Fantasy ignores errors returned by this callback.
			defer func() {
				if err != nil {
					stepWriteErr = fmt.Errorf("persisting session step: %w", err)
					cancel()
				}
			}()
			for _, w := range stepResult.Warnings {
				slog.Warn("Provider warning", "type", w.Type, "message", w.Message)
			}
			finishReason := message.FinishReasonUnknown
			switch stepResult.FinishReason {
			case fantasy.FinishReasonLength:
				finishReason = message.FinishReasonMaxTokens
			case fantasy.FinishReasonStop:
				finishReason = message.FinishReasonEndTurn
			case fantasy.FinishReasonToolCalls:
				finishReason = message.FinishReasonToolUse
			case fantasy.FinishReasonContentFilter:
				// Provider safety classifier stopped the model
				// (Anthropic stop_reason=refusal, OpenAI content_filter).
				// The TUI owns the display copy; we only persist the
				// reason so the UI can show a REFUSED banner.
				finishReason = message.FinishReasonContentFilter
				slog.Warn(
					"Provider content filter stopped the model",
					"session_id", call.SessionID,
					"finish_reason", string(stepResult.FinishReason),
				)
			}
			// If a tool result halted the turn (e.g. a hook halt or a
			// permission denial), the step ends on FinishReasonToolCalls but
			// the model will not be called again. Treat it as the end of the
			// turn so the UI can render the assistant footer.
			if finishReason == message.FinishReasonToolUse {
				for _, tr := range stepResult.Content.ToolResults() {
					if !tr.StopTurn {
						continue
					}
					finishReason = message.FinishReasonEndTurn
					if tr.ToolName == toolnames.Merge {
						if _, failed := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](tr.Result); !failed {
							sessionEnded = true
						}
					}
				}
			}
			if finishReason == message.FinishReasonMaxTokens {
				if err := a.finalizeTruncatedToolCalls(ctx, currentAssistant); err != nil {
					return err
				}
			}
			currentAssistant.AddFinish(finishReason, "", "")
			sessionLock.Lock()
			defer sessionLock.Unlock()

			step := session.Session{
				ID:               call.SessionID,
				PromptTokens:     currentSession.PromptTokens,
				CompletionTokens: currentSession.CompletionTokens,
				EstimatedUsage:   currentSession.EstimatedUsage,
			}
			usage, estimated := fallbackStepUsage(stepMessages, stepResult)
			// NOTE: set after the fact rather than passed to AddFinish
			// above, since usage is only known once fallbackStepUsage
			// runs; see SetFinishUsage.
			currentAssistant.SetFinishUsage(usage.OutputTokens, pendingUsage.duration, stepTTFT)
			if !estimated {
				// Estimated usage (fallbackStepUsage) never carries real
				// cache data, so recording it would falsely read as a 0%
				// cache-hit step instead of "unknown".
				currentAssistant.SetFinishCacheUsage(usage.InputTokens, usage.CacheReadTokens, usage.CacheCreationTokens)
			}
			a.updateSessionUsage(runModel, &step, usage, &pendingUsage.cost, estimated)
			addLifetimeUsage(&step, usage, pendingUsage.duration)
			if ttftMs := stepTTFT.Milliseconds(); ttftMs > 0 {
				step.TTFTTotalMs += ttftMs
				step.TTFTStepCount++
			}
			slog.Info(
				"Model response received",
				"session_id", call.SessionID,
				"finish_reason", string(finishReason),
				"input_tokens", usage.InputTokens,
				"output_tokens", usage.OutputTokens,
				"cache_read_tokens", usage.CacheReadTokens,
				"cache_creation_tokens", usage.CacheCreationTokens,
				"estimated_usage", estimated,
			)
			updatedSession, sessionErr := a.sessions.SaveStep(ctx, step)
			if sessionErr == nil {
				pendingUsage = streamUsage{model: &runModel}
				currentSession = updatedSession
			}
			return errors.Join(sessionErr, a.messages.Update(ctx, *currentAssistant))
		},
		StopWhen: []fantasy.StopCondition{
			func(_ []fantasy.StepResult) bool {
				if stepWriteErr != nil || toolResultWriteErr != nil {
					return true
				}
				cw := int64(runModel.CatwalkCfg.ContextWindow)
				// If context window is unknown (0), skip auto-summarize
				// to avoid immediately truncating custom/local models.
				if cw == 0 {
					return false
				}
				tokens := currentSession.CompletionTokens + currentSession.PromptTokens
				remaining := cw - tokens
				if remaining <= a.compaction.ReserveFor(cw) && a.compaction.AutoCompact() {
					if !call.Compact.Available() {
						slog.Error("Skipping auto-compaction, compact agent unavailable",
							"session_id", call.SessionID, "error", call.Compact.Err)
						return false
					}
					shouldSummarize = true
					return true
				}
				return false
			},
			func(steps []fantasy.StepResult) bool {
				return hasRepeatedToolCalls(steps, loopDetectionWindowSize, loopDetectionMaxRepeats)
			},
		},
	})

	// NOTE: Cancellation during tools can skip OnStepFinish entirely.
	pendingUsage.chargeOutOfContext(ctx, a.sessions, call.SessionID)
	a.eventPromptResponded(call.SessionID, runModel, time.Since(startTime).Truncate(time.Second))
	if toolResultWriteErr != nil {
		err = toolResultWriteErr
	} else if stepWriteErr != nil {
		// NOTE: Do not overwrite the provider's finish reason and usage.
		if currentAssistant.IsFinished() {
			return nil, stepWriteErr
		}
		err = stepWriteErr
	}

	if err != nil {
		isCancelErr := errors.Is(err, context.Canceled)
		slog.Info("Agent stream returned error",
			"error", err.Error(),
			"error_type", fmt.Sprintf("%T", err),
			"is_cancel", isCancelErr)
		// NOTE: A user cancel clears the queue under the dispatch lock, so
		// whatever is queued now arrived while this turn was still
		// cleaning up. No later code path would run it, so hand off like a
		// normal finish. A cancelled ctx is workspace shutdown, not a user
		// cancel: nothing may start then.
		handOffAfterCancel := func(res *fantasy.AgentResult) (*fantasy.AgentResult, error) {
			if !isCancelErr || ctx.Err() != nil || genCtx.Err() == nil {
				return res, err
			}
			a.endThinking(ctx, call.SessionID, ac)
			handoff := a.dequeueNext(ctx, call, ac, false)
			cancel()
			if handoff == nil {
				return res, err
			}
			skipRunComplete = true
			if _, runErr := a.runQueued(ctx, call, currentAssistant, res, err, handoff); runErr != nil && handoff.next.onComplete == nil {
				return nil, runErr
			}
			return res, err
		}
		if currentAssistant == nil {
			// Cancel-before-assistant-creation window: the run was
			// canceled after activeRequests.Set but before PrepareStep
			// created the assistant message. Without this, the turn
			// would return with no FinishReasonCanceled marker and no
			// user-visible record. The user message was already created
			// above, so persistCanceledTurn only writes the assistant
			// record.
			if isCancelErr {
				if persistErr := a.persistCanceledTurn(ctx, call, userMsgCreated); persistErr != nil {
					return nil, persistErr
				}
			}
			return handOffAfterCancel(result)
		}
		// Persist final state with a context detached from the run
		// context. The run context (ctx) is derived from the
		// workspace context, which workspace shutdown cancels before
		// agent goroutines finish; using ctx here would drop the
		// final assistant state. WithoutCancel keeps the values
		// (e.g. session ID) while ignoring cancellation, and a short
		// timeout bounds the cleanup writes.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cleanupCancel()
		// Ensure we finish thinking on error to close the reasoning state.
		currentAssistant.FinishThinking()
		toolCalls := currentAssistant.ToolCalls()
		// NOTE: Earlier steps can reuse the same provider call IDs.
		msgs, createErr := a.messages.ListSince(cleanupCtx, currentAssistant.SessionID, currentAssistant.ID)
		if createErr != nil {
			return nil, createErr
		}
		persisted := make(map[string]bool)
		for _, msg := range msgs {
			for _, tr := range msg.ToolResults() {
				persisted[tr.ToolCallID] = true
			}
		}
		for _, tc := range toolCalls {
			if !tc.Finished {
				tc.Finished = true
				tc.Input = "{}"
				currentAssistant.AddToolCall(tc)
				updateErr := a.messages.Update(cleanupCtx, *currentAssistant)
				if updateErr != nil {
					return nil, updateErr
				}
			}

			if persisted[tc.ID] {
				continue
			}
			content := "There was an error while executing the tool"
			if isCancelErr {
				content = "Error: user cancelled assistant tool calling"
			}
			toolResult := message.ToolResult{
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    content,
				IsError:    true,
			}
			_, createErr = a.messages.Create(cleanupCtx, currentAssistant.SessionID, message.CreateMessageParams{
				Role: message.Tool,
				Parts: []message.ContentPart{
					toolResult,
				},
			})
			if createErr != nil {
				return nil, createErr
			}
		}
		var fantasyErr *fantasy.Error
		var providerErr *fantasy.ProviderError
		const defaultTitle = "Provider Error"
		linkStyle := lipgloss.NewStyle().Foreground(charmtone.Guac).Underline(true)
		if isCancelErr {
			currentAssistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
		} else if errors.As(err, &providerErr) {
			if providerErr.Message == "The requested model is not supported." {
				url := "https://github.com/settings/copilot/features"
				link := linkStyle.Hyperlink(url, "id=copilot").Render(url)
				currentAssistant.AddFinish(
					message.FinishReasonError,
					"Copilot model not enabled",
					fmt.Sprintf("%q is not enabled in Copilot. Go to the following page to enable it. Then, wait 5 minutes before trying again. %s", runModel.CatwalkCfg.Name, link),
				)
			} else {
				currentAssistant.AddFinish(message.FinishReasonError, cmp.Or(stringext.Capitalize(providerErr.Title), defaultTitle), providerErr.Message)
			}
		} else if errors.As(err, &fantasyErr) {
			currentAssistant.AddFinish(message.FinishReasonError, cmp.Or(stringext.Capitalize(fantasyErr.Title), defaultTitle), fantasyErr.Message)
		} else if fantasy.IsTransportError(err) {
			wrapped := fantasy.NewTransportError(err)
			currentAssistant.AddFinish(message.FinishReasonError, stringext.Capitalize(wrapped.Title), wrapped.Message)
		} else {
			// Not a classified provider/fantasy/transport error, so
			// defaultTitle ("Provider Error") would mislabel it: with
			// the tools.Result union and safeTool in place, this branch
			// should only ever see a genuine infrastructure failure
			// (e.g. a DB write error), never a tool's business failure.
			currentAssistant.AddFinish(message.FinishReasonError, "Error", err.Error())
		}
		// Note: we use the cleanup context here because the genCtx has been
		// cancelled.
		updateErr := a.messages.Update(cleanupCtx, *currentAssistant)
		if updateErr != nil {
			return nil, updateErr
		}
		return handOffAfterCancel(nil)
	}

	// NOTE: Truncated and halted calls remain on the message too.
	pendingToolUse := currentAssistant.FinishReason() == message.FinishReasonToolUse && len(currentAssistant.ToolCalls()) > 0
	// Nothing left to compact for either of two reasons: a
	// non-interactive (sub-agent) session is created fresh for every
	// Task/Agent tool call and is never resumed later (see
	// CreateAgentToolSessionID), so when it already ended with no
	// pending tool calls it is genuinely done; or the turn ended because
	// a branch just merged, which resolves the branch's own rendezvous and
	// leaves no later turn a compacted history could ever help. Either
	// way, summarizing now would only add a wasted round trip in front
	// of a result that is about to be returned anyway.
	nothingLeftToCompact := sessionEnded || (call.NonInteractive && !pendingToolUse)
	if shouldSummarize && !nothingLeftToCompact {
		a.endThinking(ctx, call.SessionID, ac)
		// If the agent wasn't done, queue its resume ahead of Summarize
		// so Summarize's own post-summary queue drain (which recurses
		// into Run for the queue's head) resumes this turn before any
		// user follow-up that queued while summarizing was in flight.
		// Queuing this after Summarize returns is too late: by then
		// Summarize has already drained and run whatever was queued
		// first.
		queuedResume := pendingToolUse
		if queuedResume {
			// A message queued mid-turn and folded into this same turn
			// (see latestFolded) is the user's actual latest request;
			// call is still this turn's original message from before
			// the fold, so its prompt and attachments are both replaced.
			resumePrompt, resumeAttachments := call.Prompt, call.Attachments
			if latestFolded != nil {
				resumePrompt, resumeAttachments = latestFolded.Prompt, latestFolded.Attachments
			}
			if resumePrompt == "" {
				resumePrompt = attachmentOnlyPrompt
			}
			call.Prompt = message.WrapInterruptedPrompt(resumePrompt)
			call.Attachments = resumeAttachments
			a.enqueueResumeBeforeSummarize(call)
		}
		resumed, summarizeErr := a.summarizeAndResume(genCtx, call.SessionID, call.Compact, call.SummarizeProviderOptions, call.SummarizeOnAuthRefresh, ac)
		if summarizeErr != nil {
			// Summarize failed before reaching its own queue drain, so
			// the resume call just prepended above would otherwise be
			// left behind to fire as a stray turn later.
			if queuedResume {
				a.popResumeOnSummarizeFailure(call.SessionID)
			}
			return nil, summarizeErr
		}
		// NOTE: The queue drain inside summarize already ran the resumed
		// turn, so this run's own result is the stale pre-compaction segment.
		// The resume shares this run's RunID and completion hook, so it
		// published the terminal event and the finished notification; a
		// second of either would carry the stale message and title.
		if queuedResume && resumed != nil {
			result = resumed
			skipRunComplete = true
		}
	}

	// Release active request before publishing the notification.
	// TUI handlers poll IsSessionBusy() and only re-evaluate when a
	// tea.Msg arrives, so the cleanup must precede the notify or
	// subscribers see stale busy state at the moment of receipt.
	// Conditional for the same reason as the deferred cleanup: after an
	// auto-summarize this turn no longer owns the entry, and a plain Del
	// would cancel whichever run took it over.
	turnCanceled := genCtx.Err() != nil
	a.endThinking(ctx, call.SessionID, ac)
	handoff := a.dequeueNext(ctx, call, ac, false)
	cancel()

	// Send notification that agent has finished its turn (skip for
	// nested/non-interactive sessions, and when a resumed turn already
	// sent it).
	if !skipRunComplete && !call.NonInteractive && a.notify != nil {
		// NOTE: A rename can land after the final step was saved.
		if latest, err := a.sessions.Get(ctx, call.SessionID); err == nil {
			currentSession = latest
		}
		a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
			SessionID:               call.SessionID,
			SessionTitle:            currentSession.Title,
			SessionTitleTranslation: currentSession.TitleTranslation,
			Type:                    notify.TypeAgentFinished,
		})
	}

	if handoff == nil {
		// NOTE: Only a turn that ended normally gets here. A cancelled or
		// failed turn leaves its notices for the next turn, so Esc is never
		// answered by a new run the user did not ask for. turnCanceled is
		// read before cancel() above, because a Cancel stops genCtx only
		// and ctx alone would not show it.
		if !turnCanceled {
			a.wakePendingNotices(ctx, call.SessionID)
		}
		return result, err
	}
	// There are queued messages, restart the loop. Suppress the outer
	// defer's emit: it would otherwise observe the recursive Run's retErr
	// (named-return clobbering through the return below) against this
	// turn's MessageID/Text and publish a mixed, racing event.
	skipRunComplete = true
	// NOTE: Only fire-and-forget prompts need their errors relayed to the dispatcher.
	if _, runErr := a.runQueued(ctx, call, currentAssistant, result, nil, handoff); runErr != nil && handoff.next.onComplete == nil {
		return nil, runErr
	}
	return result, nil
}

func (a *sessionAgent) wakePendingNotices(ctx context.Context, sessionID string) {
	if a.wakeForNotices != nil && ctx.Err() == nil && a.notices.Has(sessionID) {
		a.wakeForNotices(sessionID)
	}
}

// queuedHandoff is the next prompt a finished turn passes the session to.
type queuedHandoff struct {
	next  SessionAgentCall
	owner *activeCancel
	// ownerOwesRunComplete reports that the finished turn has not published
	// its own terminal RunComplete and must do so before next runs.
	ownerOwesRunComplete bool
}

// NOTE: Claim the next turn before unlocking so Resolve cannot be overtaken.
func (a *sessionAgent) dequeueNext(ctx context.Context, call SessionAgentCall, owner *activeCancel, resumeOnly bool) *queuedHandoff {
	unlock := a.LockSession(call.SessionID)
	var canceledRunIDDrops []SessionAgentCall
	defer func() {
		unlock()
		a.publishCanceledQueueDrops(canceledRunIDDrops)
	}()
	if current, ok := a.activeRequests.Get(call.SessionID); !ok || current != owner {
		return nil
	}
	queuedMessages, _ := a.messageQueue.Get(call.SessionID)
	if resumeOnly && (len(queuedMessages) == 0 || !queuedMessages[0].internal) {
		return nil
	}
	if mark, ok := a.cancelMark.Get(call.SessionID); ok && mark > 0 && len(queuedMessages) > 0 {
		// A cancel was recorded for this session (e.g. it arrived while
		// this run was active and follow-ups had been queued). Drop the
		// queued prompts it covers (accept sequence at or below the
		// mark, or untracked); keep any queued after the cancel (higher
		// sequence) so they still run.
		var kept []SessionAgentCall
		for _, q := range queuedMessages {
			if !q.internal && !q.withdrawn() && (q.acceptSeq == 0 || q.acceptSeq <= mark) {
				if q.RunID != "" {
					canceledRunIDDrops = append(canceledRunIDDrops, q)
				}
				continue
			}
			kept = append(kept, q)
		}
		queuedMessages = kept
		a.messageQueue.Set(call.SessionID, kept)
	}
	index := slices.IndexFunc(queuedMessages, func(q SessionAgentCall) bool { return !q.withdrawn() })
	if index == -1 {
		a.activeRequests.CompareAndDelete(call.SessionID, owner)
		// No queued work. Clear the cancel mark only when no accepted
		// run remains in flight that it might still cover; otherwise a
		// sibling prompt (sequence at or below the mark) waiting to
		// enter Run would lose its cancellation. When accepted runs are
		// gone, this also clears a stale mark so it can't catch a
		// future run.
		if len(queuedMessages) == 0 {
			a.messageQueue.Del(call.SessionID)
		}
		a.acceptedMu.Lock()
		inFlight, _ := a.acceptedRuns.Get(call.SessionID)
		a.acceptedMu.Unlock()
		if inFlight == 0 {
			a.cancelMark.Del(call.SessionID)
		}
		return nil
	}
	// Decide whether this turn still owes its own terminal RunComplete.
	// Each submitted prompt with a RunID has its own lifecycle, so a turn
	// that is finished and handing off to a *different* queued prompt must
	// publish its own RunComplete here — leaving it to the recursive turn
	// (which carries a different RunID) would hang a caller waiting on
	// this turn's RunID. The exception is the summarize-continuation path,
	// which re-queues this same call (same RunID) to resume after a
	// summary; in that case the eventual terminal turn for this RunID
	// publishes, so publishing now would double-emit.
	ownerOwesRunComplete := call.RunID != ""
	if ownerOwesRunComplete {
		for _, q := range queuedMessages {
			if q.internal && q.RunID == call.RunID {
				ownerOwesRunComplete = false
				break
			}
		}
	}
	next := queuedMessages[index]
	// NOTE: Only editor prompts need recovery if the first write fails.
	if next.RunID == "" && !next.internal {
		next.pending = &queuedWrite{}
		queuedMessages = slices.Clone(queuedMessages)
		queuedMessages[index] = next
	} else {
		queuedMessages = append(queuedMessages[:index:index], queuedMessages[index+1:]...)
	}
	a.messageQueue.Set(call.SessionID, queuedMessages)
	if next.queuedCtx != nil {
		ctx = next.queuedCtx
	}
	return &queuedHandoff{
		next:                 next,
		owner:                a.registerTurn(ctx, call.SessionID),
		ownerOwesRunComplete: ownerOwesRunComplete,
	}
}

// runQueued publishes the terminal RunComplete call's own turn still owes,
// then runs the handed-off prompt as its own turn. turnErr is how call's
// turn ended, nil for a normal finish, and turnResult is what it produced.
func (a *sessionAgent) runQueued(ctx context.Context, call SessionAgentCall, currentAssistant *message.Message, turnResult *fantasy.AgentResult, turnErr error, handoff *queuedHandoff) (*fantasy.AgentResult, error) {
	if handoff.ownerOwesRunComplete {
		a.completeTurn(ctx, call, currentAssistant, turnResult, turnErr)
	}
	return a.runDequeued(ctx, handoff)
}

func extractSummaryTag(text string) (string, bool) {
	return extractTaggedText(text, summaryTagOpen, summaryTagClose)
}

func extractTaggedText(text, openTag, closeTag string) (string, bool) {
	_, body, ok := strings.Cut(text, openTag)
	if !ok {
		return "", false
	}

	// NOTE: The body may quote either tag without its counterpart.
	end := strings.LastIndex(body, closeTag)
	if end < 0 {
		return "", false
	}
	body = strings.TrimSpace(body[:end])
	return body, body != ""
}

// finalizeTruncatedToolCalls closes out any tool call whose input was
// still streaming when the step hit the output token limit. The
// provider only reports a tool call once it closes that call's
// content block, so one truncated mid-argument never fires OnToolCall
// and would otherwise stay unfinished forever, leaving its card
// pending in the UI and a tool_use with no tool_result in the next
// request.
func (a *sessionAgent) finalizeTruncatedToolCalls(ctx context.Context, currentAssistant *message.Message) error {
	for _, tc := range currentAssistant.ToolCalls() {
		if tc.Finished {
			continue
		}
		tc.Finished = true
		tc.Input = "{}"
		currentAssistant.AddToolCall(tc)
		if err := a.messages.Update(ctx, *currentAssistant); err != nil {
			return err
		}
		toolResult := message.ToolResult{
			ToolCallID: tc.ID,
			Name:       tc.Name,
			Content:    "The response hit the output token limit before this tool call finished streaming, so it was never executed.",
			IsError:    true,
		}
		if _, err := a.messages.Create(ctx, currentAssistant.SessionID, message.CreateMessageParams{
			Role:  message.Tool,
			Parts: []message.ContentPart{toolResult},
		}); err != nil {
			return err
		}
	}
	return nil
}

// reresolve refreshes a dequeued call's agent against the session as it
// stands now. A prompt can sit in the queue across a model or agent
// switch, and the new turn it starts must honour that switch. Failure
// keeps the agent the call was queued with: running the prompt on a
// slightly stale agent beats dropping it.
func reresolve(ctx context.Context, call SessionAgentCall) SessionAgentCall {
	if call.Resolve == nil {
		return call
	}
	resolved, err := call.Resolve(ctx, call)
	if err != nil {
		slog.Warn("Failed to re-resolve the agent for a queued prompt; keeping the one it was queued with",
			"error", err, "sessionID", call.SessionID)
		return call
	}
	return resolved
}

func (a *sessionAgent) runDequeued(ctx context.Context, handoff *queuedHandoff) (*fantasy.AgentResult, error) {
	call := handoff.next
	if call.queuedCtx != nil {
		ctx = call.queuedCtx
		call.queuedCtx = nil
	}
	call = reresolve(handoff.owner.ctx, call)
	return a.runActive(ctx, call, handoff.owner, nil)
}

type storedPrompt struct {
	intro []fantasy.Message
	user  message.Message
}

// NOTE: A concurrent take owns the input only if the write did not commit.
func (a *sessionAgent) storePrompt(ctx context.Context, call SessionAgentCall, notices []string) (*storedPrompt, error) {
	if call.pending == nil {
		return a.writePrompt(ctx, call, notices)
	}
	writeCtx, ok := a.beginQueuedWrite(ctx, call)
	if !ok {
		return nil, nil
	}
	stored, err := a.writePrompt(writeCtx, call, notices)
	withdrawn := a.finishQueuedWrite(call, err == nil)
	if withdrawn && errors.Is(err, context.Canceled) {
		return nil, nil
	}
	return stored, err
}

func (a *sessionAgent) writePrompt(ctx context.Context, call SessionAgentCall, notices []string) (*storedPrompt, error) {
	var stored storedPrompt
	var introduce func(context.Context) error
	if len(notices) > 0 {
		introduce = func(ctx context.Context) error {
			for _, text := range notices {
				msg, err := a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
					Role:  message.User,
					Parts: []message.ContentPart{message.TextContent{Text: text}},
				})
				if err != nil {
					return fmt.Errorf("failed to persist prompt reminder: %w", err)
				}
				stored.intro = append(stored.intro, msg.ToAIMessage()...)
			}
			return nil
		}
	}
	var err error
	if call.pending == nil && introduce == nil {
		stored.user, err = a.createUserMessage(ctx, call)
	} else {
		stored.user, err = message.WriteQueuedPrompt(ctx, introduce, func(ctx context.Context) (message.Message, error) {
			return a.createUserMessage(ctx, call)
		})
	}
	if err != nil {
		return nil, err
	}
	return &stored, nil
}

func (a *sessionAgent) createUserMessage(ctx context.Context, call SessionAgentCall) (message.Message, error) {
	parts := []message.ContentPart{message.TextContent{Text: call.Prompt, Generated: !call.typed}}
	var attachmentParts []message.ContentPart
	for _, attachment := range call.Attachments {
		attachmentParts = append(attachmentParts, message.BinaryContent{Path: attachment.FilePath, MIMEType: attachment.MimeType, Data: attachment.Content})
	}
	parts = append(parts, attachmentParts...)
	msg, err := a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: parts,
	})
	if err != nil {
		return message.Message{}, fmt.Errorf("failed to create user message: %w", err)
	}
	return msg, nil
}

// foldedPromptStatement announces queued prompts folded into a running
// turn. They land right after the step's tool results, so without it a
// model reads them as more tool output rather than new requests. It is
// persisted as its own reminder ahead of the prompts, like every other
// reminder, so the next turn replays the same bytes this turn sent.
const foldedPromptStatement = "The user sent more messages while you were working. " +
	"The user messages that follow are new requests, not tool output. " +
	"Address them now, then continue with your task."

func (a *sessionAgent) AgentID() string {
	return a.agentID
}

// describeRunningBackgroundAgents renders one line per running agent for
// the reminder that follows a compaction.
func describeRunningBackgroundAgents(running []backgroundAgentInfo) []string {
	lines := make([]string, len(running))
	for i, info := range running {
		lines[i] = fmt.Sprintf("agentId %s (%s): %s", info.ID, info.AgentType, info.Task)
	}
	return lines
}

func providerRetryLogFields(err *fantasy.ProviderError, delay time.Duration) []any {
	fields := []any{
		"retry_delay", delay.String(),
	}
	if err == nil {
		return fields
	}
	fields = append(fields, "status_code", err.StatusCode)
	if err.Title != "" {
		fields = append(fields, "title", err.Title)
	}
	if err.Message != "" {
		fields = append(fields, "message", err.Message)
	}
	return fields
}

// isModelOutputPart reports whether a stream part is the model producing
// output, as opposed to a keepalive, warning, source, finish, or error.
func isModelOutputPart(t fantasy.StreamPartType) bool {
	switch t {
	case fantasy.StreamPartTypeTextStart,
		fantasy.StreamPartTypeTextDelta,
		fantasy.StreamPartTypeReasoningStart,
		fantasy.StreamPartTypeReasoningDelta,
		fantasy.StreamPartTypeToolInputStart,
		fantasy.StreamPartTypeToolInputDelta,
		fantasy.StreamPartTypeToolCall:
		return true
	}
	return false
}
