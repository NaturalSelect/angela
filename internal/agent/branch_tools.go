package agent

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

//go:embed merge.md
var mergeDescription string

// mergeParams is empty on purpose. What crosses back is the proposal
// the branch has been drafting, so there is nothing left for the call
// itself to carry.
type mergeParams struct{}

// mergeTool ends a branch and hands its proposal back to the suspended
// conversation that forked it.
//
// It lives here rather than in package tools because it needs the
// coordinator's branch controller, and tools cannot import agent.
//
// It plans rather than simply running because the user approves the
// finished proposal, and the proposal is in the store rather than in
// the call — PreviewOf is handed the raw arguments alone and cannot
// reach it.
//
// Not a parallel tool: it resolves the branch, so running two at once
// would race to decide which proposal crosses back.
type mergeTool struct {
	fantasy.AgentTool

	c *coordinator
}

func (c *coordinator) mergeTool() fantasy.AgentTool {
	t := &mergeTool{c: c}
	t.AgentTool = tools.NewTool(toolnames.Merge, mergeDescription, t.run)
	return t
}

func (t *mergeTool) run(ctx context.Context, params mergeParams, call fantasy.ToolCall) tools.Result {
	plan := t.plan(ctx)
	if plan.Response != nil {
		return *plan.Response
	}
	return plan.Apply(ctx)
}

func (t *mergeTool) Plan(ctx context.Context, call fantasy.ToolCall) (tools.Plan, error) {
	return t.plan(ctx), nil
}

func (t *mergeTool) plan(ctx context.Context) tools.Plan {
	sessionID := tools.GetSessionFromContext(ctx)
	if sessionID == "" {
		result := tools.Fail("session id missing from context")
		return tools.Plan{Response: &result}
	}

	doc, ok := t.c.proposals.Get(sessionID)
	if !ok || doc == "" {
		// Settled before the gate: an empty proposal is the model's
		// mistake to fix, not a decision to put to the user, and
		// leaving the branch unresolved lets it draft and try again.
		result := tools.Fail("There is no proposal to merge. Draft it with " + toolnames.ProposalWrite + " first.")
		return tools.Plan{Response: &result}
	}

	// NOTE: Merging ends the branch, and ending it stops its background
	// agents and drops their notices. Refusing here keeps their work from
	// being thrown away unread. A result that lands while the user is still
	// approving the merge is lost with the branch, which is the accepted cost.
	if refusal := t.backgroundAgentsRefusal(sessionID); refusal != "" {
		result := tools.Fail(refusal)
		return tools.Plan{Response: &result}
	}

	return tools.Plan{
		Preview: permission.Preview{
			Description: "Merge this branch and hand back its proposal:",
			Translator:  t.c.proposalTranslator(sessionID, doc),
			Params: tools.MergePermissionsParams{
				Name: tools.ProposalDocumentName,
				// The whole proposal reads as an addition. The user is
				// approving this document, not the revisions made to it
				// since a merge they already declined.
				OldContent: "",
				NewContent: doc,
			},
		},
		Apply: func(ctx context.Context) tools.Result {
			return t.apply(sessionID, doc)
		},
	}
}

// backgroundAgentsRefusal explains why the branch cannot merge yet, or
// returns "" when nothing it launched is still outstanding. A stopped agent
// still counts until it has unwound and reported, so the model is told to
// wait for that report instead of retrying at once. AgentStop is offered
// only for agents, since a background branch is the user's to end.
func (t *mergeTool) backgroundAgentsRefusal(sessionID string) string {
	var agentIDs, branchIDs []string
	for _, info := range t.c.background.running(sessionID) {
		if info.Branch {
			branchIDs = append(branchIDs, info.ID)
		} else {
			agentIDs = append(agentIDs, info.ID)
		}
	}

	var reasons []string
	if len(agentIDs) > 0 {
		reasons = append(reasons, fmt.Sprintf(
			"Background agents launched from this branch are still running: %s. "+
				"Wait for their completion notices, or end them with %s and wait for the stop notice.",
			strings.Join(agentIDs, ", "), toolnames.AgentStop,
		))
	}
	if len(branchIDs) > 0 {
		reasons = append(reasons, fmt.Sprintf(
			"Background branches launched from this branch are still open: %s. %s",
			strings.Join(branchIDs, ", "), backgroundBranchStopRefusal,
		))
	}
	if len(reasons) > 0 {
		return "Cannot merge yet. " + strings.Join(reasons, " ") + " Merge once they have all reported."
	}
	if t.c.notices.Has(sessionID) {
		return "A background agent's result has arrived that you have not read yet. " +
			"It is shown to you at your next step; read it, then merge."
	}
	return ""
}

func (t *mergeTool) apply(sessionID, doc string) tools.Result {
	// False means the rendezvous is already resolved — the user
	// abandoned the branch while this call was being approved.
	// Reporting it as a tool error rather than an error keeps the
	// branch usable instead of tearing down its turn.
	if !t.c.branches.Signal(sessionID, branchOutcome{Merged: true, Payload: doc}) {
		return tools.Fail("No conversation is waiting on this branch any more, so there is nothing to merge into.")
	}

	// A prompt queued behind this turn — sent while the merge sat at the
	// approval prompt, say — would otherwise fire as one more request
	// once StopTurn below ends the turn: the branch's own Run hands off
	// to whatever is queued regardless of why the turn ended, and by now
	// the result has already crossed back to the parent with no one left
	// to read a further reply.
	t.c.ClearQueue(sessionID)

	// The full proposal goes into this branch's own result, not just the
	// parent's: the proposal store is discarded once the branch ends, so
	// this is the only place it survives for the user to reopen later.
	resp := fantasy.NewTextResponse(doc)
	resp.StopTurn = true
	return tools.FromResponse(resp)
}
