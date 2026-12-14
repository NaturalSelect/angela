package agent

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func skillReadStream(ids ...string) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		for _, id := range ids {
			if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: id, ToolCallName: toolnames.Read, ToolCallInput: `{"file_path":"angela://skills/jq/SKILL.md"}`}) {
				return
			}
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}
}

func TestSkillResidencyParallelBatchOnWire(t *testing.T) {
	t.Parallel()
	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	e.sa.skillTracker = skills.NewTracker(skills.DiscoverBuiltin())
	model := newMockLanguageModel(t)
	agent := largeWindowAgent(model)
	agent.MaxParallelToolCalls = 2
	agent.FormalTools = []fantasy.AgentTool{tools.NewReadTool(nil, nil, e.sa.skillTracker, t.TempDir(), config.ToolRead{})}
	agent.ActualTools = agent.FormalTools
	var prompts [][]string
	record := func(response fantasy.StreamResponse) func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
		return func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
			var texts []string
			for _, m := range call.Prompt {
				if m.Role != fantasy.MessageRoleTool {
					continue
				}
				for _, part := range m.Content {
					result := part.(fantasy.ToolResultPart)
					texts = append(texts, result.Output.(fantasy.ToolResultOutputContentText).Text)
				}
			}
			prompts = append(prompts, texts)
			return response, nil
		}
	}
	gomock.InOrder(
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(skillReadStream("first", "parallel"), nil),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(record(skillReadStream("later"))),
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(record(streamOf([]string{"done"}, fantasy.FinishReasonStop))),
	)
	_, err = e.sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "load jq"})
	require.NoError(t, err)
	require.Len(t, prompts, 2)
	require.Len(t, prompts[0], 2)
	require.Contains(t, prompts[0][0], "name: jq")
	notice := prompts[0][1]
	require.Contains(t, notice, skills.BuiltinPrefix+"jq/SKILL.md")
	require.Contains(t, notice, "limit 1000000")
	require.Equal(t, []string{prompts[0][0], notice, notice}, prompts[1], "the next step must retain the rewritten prefix")

	// Rebuild the same prefix from storage, where both parallel results
	// still contain the entire skill. Use the one-shot request's own gate.
	managed := fantasy.ProviderOptions{anthropic.Name: &anthropic.ProviderOptions{ExtraBody: map[string]any{"context_management": map[string]any{}}}}
	for _, opts := range []fantasy.ProviderOptions{nil, managed} {
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(record(streamOf([]string{"answer"}, fantasy.FinishReasonStop)))
		_, err = e.sa.SideQuestion(t.Context(), sess.ID, "why?", agent, opts)
		require.NoError(t, err)
	}
	require.Equal(t, prompts[1], prompts[2], "side question must reuse the turn prefix")
	require.Equal(t, []string{prompts[0][0], prompts[0][0], notice}, prompts[3], "server-managed side question must retain stored bodies")
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(record(streamOf([]string{summaryTagOpen, "summary", summaryTagClose}, fantasy.FinishReasonStop)))
	require.NoError(t, e.sa.Summarize(t.Context(), sess.ID, sharedPrefixCompact(model), nil, nil))
	require.Equal(t, prompts[1], prompts[4], "summary must reuse the turn prefix")
}

func TestSkillResidencyPreflightAcrossCompaction(t *testing.T) {
	t.Parallel()
	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	tracker := skills.NewTracker(skills.DiscoverBuiltin())
	e.sa.skillTracker = tracker
	read := tools.NewReadTool(nil, nil, tracker, t.TempDir(), config.ToolRead{})
	model := newMockLanguageModel(t)
	agent := largeWindowAgent(model)
	agent.FormalTools = []fantasy.AgentTool{read}
	agent.ActualTools = agent.FormalTools
	run := func(ids ...string) {
		for _, id := range ids {
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(skillReadStream(id), nil)
		}
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(streamOf([]string{"done"}, fantasy.FinishReasonStop), nil)
		_, err := e.sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "load jq"})
		require.NoError(t, err)
	}
	run("first", "again")
	run("next-turn")
	// Adopt a summary through the session store, just as Summarize does.
	summary, err := e.env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: message.Assistant, IsSummaryMessage: true, Parts: []message.ContentPart{message.TextContent{Text: "summary mentions jq but contains no instructions"}}})
	require.NoError(t, err)
	sess.SummaryMessageID = summary.ID
	_, err = e.env.sessions.Save(t.Context(), sess)
	require.NoError(t, err)
	run("after-summary")
	stored, err := e.env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	results := map[string]string{}
	for _, m := range stored {
		for _, result := range m.ToolResults() {
			results[result.ToolCallID] = result.Content
		}
	}
	// Inspect persisted tool output, not just what a later wire rewrite shows.
	require.Contains(t, results["first"], "name: jq")
	notice := results["again"]
	require.Contains(t, notice, "limit 1000000")
	require.Equal(t, notice, results["next-turn"])
	require.Equal(t, results["first"], results["after-summary"])
}
