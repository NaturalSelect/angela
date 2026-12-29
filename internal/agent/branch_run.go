package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// forkedBranch is a branch that has been forked and announced but not yet
// resolved.
type forkedBranch struct {
	Session    session.Session
	ForkPrompt string
	Waiter     *branchWaiter
	Background bool
}

// runBranchAgent forks the caller's conversation into a session the user
// drives themselves, and suspends this tool call until they resolve it.
//
// It differs from runSubAgent in what it does not do. It does not run
// non-interactively, so it never marks its session unattended: a branch
// acts on the user's behalf in front of the user, and its prompts belong
// to them. And it does not read a result off the agent run at all: the
// first turn merely starts the conversation, and what crosses back is
// whatever the user eventually approves through the merge tool —
// possibly many turns later.
func (c *coordinator) runBranchAgent(ctx context.Context, params subAgentParams) tools.Result {
	if err := c.ensureSubagentReservation(ctx, &params); err != nil {
		return tools.Fail(err.Error())
	}
	defer params.releaseSlot()

	branch, err := c.forkBranch(ctx, params, false)
	if err != nil {
		return tools.Fail(err.Error())
	}
	out, ok := c.awaitBranch(ctx, branch, params)
	if !ok {
		return tools.Fail("cancelled")
	}
	if out.Merged {
		return tools.Ok(out.Payload)
	}
	return tools.Halt(out.Payload)
}

func (c *coordinator) forkBranch(ctx context.Context, params subAgentParams, background bool) (forkedBranch, error) {
	branchSessionID := c.sessions.CreateAgentToolSessionID(params.AgentMessageID, params.ToolCallID)
	sess, err := c.sessions.CreateTaskSession(ctx, branchSessionID, params.SessionID, params.SessionTitle)
	if err != nil {
		return forkedBranch{}, fmt.Errorf("create branch session: %w", err)
	}
	setupCtx, cancelSetup := context.WithCancel(ctx)
	defer cancelSetup()
	waiter := c.branches.register(sess.ID, params.waitingParent(background), cancelSetup)
	c.trackSubSession(ctx, sess.ID, params, tools.SubSessionKindBranch, nil)
	forked := false
	defer func() {
		if forked {
			return
		}
		c.branches.Forget(branchSessionID)
		removeWebFetchScratch(c.cfg.Config().Options.DataDirectory, branchSessionID)
		c.subSessions.end(branchSessionID, tools.SubSessionFailed)
	}()

	c.registerSubagentRoute(sess.ID, params.Resolved.ID, params.Agent)
	c.permissions.RegisterChild(sess.ID, params.SessionID)

	if err := c.sessions.UpdateActiveAgent(ctx, sess.ID, dispatchedState(params.Resolved.Host)); err != nil {
		slog.Warn(
			"Failed to record the branch agent on its session",
			"session", sess.ID,
			"agent", params.Resolved.ID,
			"error", err,
		)
	}

	parentSession, err := c.sessions.Get(ctx, params.SessionID)
	if err != nil {
		return forkedBranch{}, fmt.Errorf("look up parent session: %w", err)
	}

	// Everything the caller had said and seen up to the call that forked
	// it, then the step that made the call (see seedForkingStep).
	//
	// When the parent was compacted, its own turns never see anything
	// before its summary either — copying further back would hand the
	// branch exactly the history compaction was meant to discard.
	// NOTE: Snapshot first so no completion races past the copy.
	pending := c.translations.snapshot(params.SessionID)
	copies, err := c.messages.ForkSession(ctx, params.SessionID, sess.ID, parentSession.SummaryMessageID, params.AgentMessageID)
	if err != nil {
		return forkedBranch{}, fmt.Errorf("fork conversation into branch: %w", err)
	}
	if err := c.seedForkingStep(ctx, sess.ID, params, background, copies); err != nil {
		return forkedBranch{}, fmt.Errorf("copy forking step into branch: %w", err)
	}
	baseID, err := c.messages.GetLastMessageID(ctx, sess.ID)
	if err != nil {
		return forkedBranch{}, fmt.Errorf("read forked conversation: %w", err)
	}
	if baseID != "" {
		if err := c.sessions.SetForkBoundary(ctx, sess.ID, baseID, copies[parentSession.SummaryMessageID]); err != nil {
			return forkedBranch{}, fmt.Errorf("record branch starting point: %w", err)
		}
	}

	c.inheritTranslations(sess.ID, copies, pending)
	tr, _ := c.newTranslator()
	parentTitle, childTitle := tr.branchTitles(setupCtx, parentSession, sess)
	if childTitle.Communication != "" && setupCtx.Err() == nil {
		if err := c.sessions.RenameIfProvisional(ctx, sess.ID, sess.Title, childTitle); err != nil {
			return forkedBranch{}, fmt.Errorf("save branch title: %w", err)
		}
	}
	sess, err = c.sessions.Get(ctx, branchSessionID)
	if err != nil {
		return forkedBranch{}, fmt.Errorf("read branch session: %w", err)
	}
	forkPrompt, err := renderBranchForkPrompt(branchForkPrompt{
		ParentTitle: parentTitle,
		Prompt:      params.Prompt,
		Background:  background,
	})
	if err != nil {
		return forkedBranch{}, fmt.Errorf("render branch prompt: %w", err)
	}

	// NOTE: A follow-up can arrive before awaitBranch starts.
	waiter.opening = params.Agent.BeginAccepted(sess.ID)
	waiter.opening.registered = make(chan struct{})
	waiter.ready.Store(true)
	if c.notify != nil && c.branches.Waiting(sess.ID) {
		c.notify.Publish(pubsub.CreatedEvent, notify.Notification{
			Type:                    notify.TypeBranchForked,
			SessionID:               sess.ID,
			SessionTitle:            sess.Title,
			SessionTitleTranslation: sess.TitleTranslation,
		})
	}

	forked = true
	return forkedBranch{
		Session:    sess,
		ForkPrompt: forkPrompt,
		Waiter:     waiter,
		Background: background,
	}, nil
}

func (c *coordinator) awaitBranch(ctx context.Context, branch forkedBranch, params subAgentParams) (branchOutcome, bool) {
	branchStatus := tools.SubSessionStopped
	defer func() { c.subSessions.end(branch.Session.ID, branchStatus) }()
	defer removeWebFetchScratch(c.cfg.Config().Options.DataDirectory, branch.Session.ID)
	defer func() {
		c.branches.Forget(branch.Session.ID)
		if c.notify != nil {
			c.notify.Publish(pubsub.CreatedEvent, notify.Notification{
				Type:                    notify.TypeBranchEnded,
				SessionID:               branch.Session.ID,
				SessionTitle:            branch.Session.Title,
				SessionTitleTranslation: branch.Session.TitleTranslation,
			})
		}
	}()
	defer c.proposals.Discard(branch.Session.ID)
	defer c.endBranchBackgroundAgents(branch.Session.ID)

	if err := c.startBranchTurn(ctx, branch, params); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrBranchNotReady) {
		// A branch only ever ends three ways: a successful merge, an
		// explicit AbandonBranch, or its parent's own cancel, and the
		// opening turn is no exception. Whatever it failed with here — a
		// dropped connection, a retry fantasy gave up on, any other error
		// that is not a cancellation — is none of those three, so it
		// says nothing about whether the branch is worth keeping, and
		// that call belongs to the user alone. Logging is all this does;
		// the branch is left alive and idle, with the failure already
		// visible as its own error banner in the branch's history, for
		// the user to retry from or give up on outright with
		// AbandonBranch.
		slog.Error("Branch first turn failed", "session", branch.Session.ID, "error", err)
	}

	select {
	case <-ctx.Done():
		// The third way a branch can end: the parent's own cancel shares
		// this context, so it resolves the wait right here without ever
		// touching Signal. The Result returned here is discarded either
		// way: this method's caller goes through tools.NewParallelTool,
		// whose adapter reads ctx.Err() itself once Run returns and
		// reports cancellation as a Go error instead of a tool result.
		return branchOutcome{}, false
	case out := <-branch.Waiter.out:
		if out.Merged {
			branchStatus = tools.SubSessionCompleted
		}
		return out, true
	}
}

// Stand-in results for the calls of the step that forked a branch. The real
// results belong to the conversation that made the calls, which is still
// waiting on them, so the branch only learns that they exist.
const (
	forkSelfPlaceholder           = "This call forked the branch you are in. The conversation that made it is suspended, waiting on this branch."
	forkSelfBackgroundPlaceholder = "This call forked the branch you are in, in the background. The conversation that made it keeps working and receives your merged proposal as a notification."
	forkSiblingPlaceholder        = "This call ran in the conversation this branch was forked from. Its result was not carried over."
)

// seedForkingStep appends the step that forked the branch to the branch's
// history, after the messages ForkSession copied. That step holds the text
// and reasoning the caller wrote before the call, and the calls it made in
// parallel with it.
//
// Every call in the step gets a placeholder result. A call left without one
// would be read back as interrupted, which is wrong for a sibling that is
// still running in the parent. Nothing is published, for the reason given on
// message.Service.ForkSession.
//
// The row is read after a flush because the call is dispatched only once the
// whole step has streamed in, but the debounced write may not have landed. A
// step with no tool calls cannot have dispatched this branch, so it is left
// out and the branch starts as it did before this step was copied.
func (c *coordinator) seedForkingStep(ctx context.Context, branchSessionID string, params subAgentParams, background bool, copies map[string]string) error {
	if err := c.messages.Flush(ctx, params.AgentMessageID); err != nil {
		return fmt.Errorf("flush forking message: %w", err)
	}
	forking, err := c.messages.Get(ctx, params.AgentMessageID)
	if err != nil {
		return fmt.Errorf("read forking message: %w", err)
	}
	calls := forking.ToolCalls()
	if len(calls) == 0 {
		slog.Warn("Forking message has no tool calls", "session", params.SessionID, "message", params.AgentMessageID)
		return nil
	}

	step := forking.Clone()
	step.AddFinish(message.FinishReasonToolUse, "", "")
	copied, err := c.messages.CreateUnpublished(ctx, branchSessionID, message.CreateMessageParams{
		Role:        message.Assistant,
		Parts:       step.Parts,
		Translation: step.Translation,
		Model:       step.Model,
		Provider:    step.Provider,
		Agent:       step.Agent,
	})
	if err != nil {
		return fmt.Errorf("copy forking message: %w", err)
	}
	copies[forking.ID] = copied.ID

	placeholderMeta, err := json.Marshal(tools.AgentResponseMetadata{ForkPlaceholder: true})
	if err != nil {
		return fmt.Errorf("encode placeholder metadata: %w", err)
	}
	results := make([]message.ContentPart, len(calls))
	for i, call := range calls {
		result := message.ToolResult{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    forkSiblingPlaceholder,
		}
		if call.ID == params.ToolCallID {
			if background {
				result.Content = forkSelfBackgroundPlaceholder
			} else {
				result.Content = forkSelfPlaceholder
			}
		}
		// NOTE: The marker is only read from Agent results, and other tools
		// keep metadata of their own shape, so only Agent calls get it.
		if call.Name == toolnames.Agent {
			result.Metadata = string(placeholderMeta)
		}
		results[i] = result
	}
	if _, err := c.messages.CreateUnpublished(ctx, branchSessionID, message.CreateMessageParams{
		Role:  message.Tool,
		Parts: results,
	}); err != nil {
		return fmt.Errorf("add placeholder results: %w", err)
	}
	return nil
}

// startBranchTurn runs the branch's opening turn, the one seeded with the
// fork prompt. Every turn after it is driven by the user through the normal
// session path.
func (c *coordinator) startBranchTurn(ctx context.Context, branch forkedBranch, params subAgentParams) error {
	sessionID := branch.Session.ID
	defer branch.Waiter.opening.Close()
	if !c.branches.Waiting(sessionID) {
		return context.Canceled
	}
	model := params.Resolved.Model
	providerCfg, ok := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	if !ok {
		return errModelProviderNotConfigured
	}

	compact := c.compactFor(ctx, sessionID, params.Resolved)
	defer c.trackCost(ctx, sessionID, params.waitingParent(branch.Background))()
	if !c.branches.Waiting(sessionID) {
		return context.Canceled
	}
	_, err := params.Agent.Run(ctx, SessionAgentCall{
		Accepted:                 branch.Waiter.opening,
		branchEnded:              branch.Waiter.ended,
		SessionID:                sessionID,
		Agent:                    params.Resolved,
		Prompt:                   branch.ForkPrompt,
		MaxOutputTokens:          params.Resolved.MaxTokens,
		ProviderOptions:          getProviderOptions(model, providerCfg, buildPromptCacheKey(sessionID, params.Resolved.ID)),
		SummarizeProviderOptions: compact.options,
		Compact:                  compact.agent,
		SummarizeOnAuthRefresh:   compact.onAuthRefresh,
		Temperature:              model.CatwalkCfg.Options.Temperature,
		TopP:                     model.CatwalkCfg.Options.TopP,
		TopK:                     model.CatwalkCfg.Options.TopK,
		FrequencyPenalty:         model.CatwalkCfg.Options.FrequencyPenalty,
		PresencePenalty:          model.CatwalkCfg.Options.PresencePenalty,
		OnAuthRefresh:            c.makeAuthRefreshCallback(providerCfg),
	})
	return err
}

// NOTE: The tree retains the branch kind after the waiter is gone.
// After a restart only the resolved agent mode is available.
func (c *coordinator) branchAdmission(ctx context.Context, sessionID string) (<-chan struct{}, error) {
	if !c.sessions.IsAgentToolSession(sessionID) {
		return nil, nil
	}
	if w, ok := c.branches.waiters.Get(sessionID); ok {
		if err := w.waitForOpening(ctx); err != nil {
			return nil, err
		}
		return w.ended, nil
	}
	if node, ok := c.subSessions.find(sessionID); ok && node.info.Kind == tools.SubSessionKindBranch {
		return nil, ErrBranchNotReady
	}
	return nil, nil
}

func (call SessionAgentCall) branchClosed() bool {
	select {
	case <-call.branchEnded:
		return true
	default:
		return false
	}
}

// NOTE: branchForkRefusal is the one branch gate: it reports why caller, at
// the given dispatch depth, may not fork a branch, or "" when it may. The
// agent tool's description filter and the call-time refusal both read it, so
// the two cannot disagree. The chain it allows is primary -> branch* ->
// subagent*.
//
// A subagent cannot fork because a branch hands the conversation to the user,
// and a subagent's turn usually runs where a forked branch would go unnoticed.
// The test is Mode == branch rather than Mode != subagent, since an agent
// with no Mode is dispatched as a subagent too. Being suspended on a branch
// already is not a refusal: several outstanding branches let the user hold
// alternative directions side by side. Every refusal names the alternative so
// the model can act on it. Budget is not checked here: dispatchDepth counts a
// branch hop like any other, and buildTools already withholds the agent tool
// once options.subagent_depth is used up. backgroundAgentsAvailable reads
// this same gate, so a caller that can fork a branch can also background.
func (c *coordinator) branchForkRefusal(caller config.Agent, depth int) string {
	if !c.interactive {
		return "A branch hands the conversation to the user, so it needs an interactive session. " +
			"Dispatch a regular subagent instead."
	}
	if c.noBranchAgents {
		return "This front end cannot hand the conversation to a branch. " +
			"Dispatch a regular subagent instead."
	}
	if depth > 0 && caller.Mode != config.AgentModeBranch {
		return "Only the top-level conversation or another branch can fork a branch; a subagent can only dispatch subagents. " +
			"Dispatch a regular subagent instead."
	}
	return ""
}
