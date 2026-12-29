package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func skillReadStream(ids ...string) fantasy.StreamResponse {
	var parts []fantasy.StreamPart
	for _, id := range ids {
		parts = append(parts, fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: id, ToolCallName: toolnames.Read, ToolCallInput: `{"file_path":"angela://skills/jq/SKILL.md"}`})
	}
	return skillToolBatch(parts...)
}

func skillToolBatch(parts ...fantasy.StreamPart) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		for _, part := range parts {
			if !yield(part) {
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

	managed := fantasy.ProviderOptions{anthropic.Name: &anthropic.ProviderOptions{ExtraBody: map[string]any{"context_management": map[string]any{}}}}
	for _, opts := range []fantasy.ProviderOptions{nil, managed} {
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(record(streamOf([]string{"answer"}, fantasy.FinishReasonStop)))
		_, err = e.sa.SideQuestion(t.Context(), sess.ID, "why?", "", agent, opts)
		require.NoError(t, err)
	}
	require.Equal(t, prompts[1], prompts[2], "side question must reuse the turn prefix")
	require.Equal(t, []string{prompts[0][0], prompts[0][0], prompts[0][0]}, prompts[3], "server-managed side question must retain stored bodies")
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(record(streamOf([]string{summaryTagOpen, "summary", summaryTagClose}, fantasy.FinishReasonStop)))
	require.NoError(t, e.sa.Summarize(t.Context(), sess.ID, sharedPrefixCompact(model), nil, nil))
	require.Equal(t, prompts[1], prompts[4], "summary must reuse the turn prefix")
}

func runSkillTurn(t *testing.T, e *noticeAgentEnv, model *MockLanguageModel, call SessionAgentCall, steps ...fantasy.StreamResponse) map[string]string {
	t.Helper()
	for _, step := range steps {
		model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(step, nil)
	}
	sent := make(map[string]string)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c fantasy.Call) (fantasy.StreamResponse, error) {
		for _, m := range c.Prompt {
			for _, p := range m.Content {
				if result, ok := p.(fantasy.ToolResultPart); ok {
					sent[result.ToolCallID] = skillResultText(result)
				}
			}
		}
		return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
	})
	_, err := e.sa.Run(t.Context(), call)
	require.NoError(t, err)
	return sent
}

func TestSkillResidencyAcrossCompaction(t *testing.T) {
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
	e.sa.generateTitle = nil
	call := SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "load jq"}
	sent := runSkillTurn(t, e, model, call, skillReadStream("first"), skillReadStream("again"))
	body := sent["first"]
	require.Contains(t, body, "name: jq")
	notice := sent["again"]
	require.Contains(t, notice, "limit 1000000")
	sent = runSkillTurn(t, e, model, call, skillReadStream("next-turn"))
	require.Equal(t, map[string]string{"first": body, "again": notice, "next-turn": notice}, sent)
	call.Agent.serverManagedContext = true
	sent = runSkillTurn(t, e, model, call, skillReadStream("managed"))
	require.Equal(t, map[string]string{"first": body, "again": body, "next-turn": body, "managed": body}, sent)
	call.Agent.serverManagedContext = false

	adoptSummary := func(id string) {
		t.Helper()
		s, err := e.env.sessions.Get(t.Context(), id)
		require.NoError(t, err)
		summary, err := e.env.messages.Create(t.Context(), id, message.CreateMessageParams{
			Role: message.Assistant, IsSummaryMessage: true, Parts: []message.ContentPart{message.TextContent{Text: "summary without instructions"}},
		})
		require.NoError(t, err)
		s.SummaryMessageID = summary.ID
		_, err = e.env.sessions.Save(t.Context(), s)
		require.NoError(t, err)
	}
	adoptSummary(sess.ID)
	sent = runSkillTurn(t, e, model, call, skillReadStream("after-summary"))
	require.Equal(t, map[string]string{"after-summary": body}, sent)
	require.Contains(t, strings.Join(e.userTexts(t, sess.ID), "\n"), "- jq")
	stored, err := e.env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	results := map[string]string{}
	for _, m := range stored {
		for _, result := range m.ToolResults() {
			results[result.ToolCallID] = result.Content
		}
	}
	require.Equal(t, map[string]string{"first": body, "again": body, "next-turn": body, "managed": body, "after-summary": body}, results)

	other, err := e.env.sessions.Create(t.Context(), "other")
	require.NoError(t, err)
	adoptSummary(other.ID)
	call.SessionID = other.ID
	runSkillTurn(t, e, model, call)
	require.NotContains(t, strings.Join(e.userTexts(t, other.ID), "\n"), "- jq")
}

func TestSkillResidencyDiskVersionsOnWire(t *testing.T) {
	t.Parallel()
	e := newNoticeAgentEnv(t)
	e.sa.generateTitle = nil
	sess, err := e.env.sessions.Create(t.Context(), "disk skill")
	require.NoError(t, err)
	root := t.TempDir()
	path := filepath.Join(root, "example", skills.SkillFileName)
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
	write := func(version string) error {
		body := "---\nname: example\ndescription: proof\n---\nVERSION-" + version + "\n" + reminder.Wrap("example")
		return os.WriteFile(path, []byte(body), 0o600)
	}
	require.NoError(t, write("A"))
	e.sa.skillTracker = skills.NewTracker(skills.Discover([]string{root}))
	model := newMockLanguageModel(t)
	agent := largeWindowAgent(model)
	read := tools.NewReadTool(nil, *e.env.filetracker, e.sa.skillTracker, root, config.ToolRead{}, root)
	restore := tools.NewTool("RestoreA", "Restore A", func(context.Context, struct{}, fantasy.ToolCall) tools.Result {
		if err := write("A"); err != nil {
			return tools.FailErr("restore", err)
		}
		return tools.Ok("done")
	})
	agent.FormalTools = []fantasy.AgentTool{read, restore}
	agent.ActualTools = agent.FormalTools
	call := SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "read"}
	activate := func(id string, limit int) fantasy.StreamPart {
		return fantasy.StreamPart{
			Type: fantasy.StreamPartTypeToolCall, ID: id, ToolCallName: toolnames.Read,
			ToolCallInput: fmt.Sprintf(`{"file_path":%q,"limit":%d}`, path, limit),
		}
	}
	sent := runSkillTurn(t, e, model, call, skillToolBatch(activate("first", 0)))
	original := sent["first"]
	require.Contains(t, original, "VERSION-A")
	require.Contains(t, original, "&lt;"+reminder.Tag+"&gt;")
	sent = runSkillTurn(t, e, model, call, skillToolBatch(activate("again", 0)))
	require.Equal(t, original, sent["first"])
	require.Contains(t, sent["again"], "limit 1000000")

	require.NoError(t, write("B"))
	sent = runSkillTurn(t, e, model, call, skillToolBatch(
		activate("edited", 0),
		fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "restore", ToolCallName: "RestoreA", ToolCallInput: `{}`},
		activate("restored", 0),
	))
	require.Contains(t, sent["edited"], "VERSION-B")
	require.Equal(t, original, sent["restored"])

	require.NoError(t, write("B"))
	sent = runSkillTurn(t, e, model, call, skillToolBatch(activate("forced", tools.SkillReadLimit)))
	require.Contains(t, sent["forced"], "VERSION-B")
	require.NoError(t, write("A"))
	sent = runSkillTurn(t, e, model, call, skillToolBatch(activate("final", 0)))
	require.Equal(t, original, sent["final"])
}
