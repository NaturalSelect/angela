package agent

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func skillReadPair(id, input, text string) []fantasy.Message {
	return []fantasy.Message{
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: id, ToolName: toolnames.Read, Input: input}}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: id, Output: fantasy.ToolResultOutputContentText{Text: text}}}},
	}
}

func skillResultText(m fantasy.Message) string {
	return m.Content[0].(fantasy.ToolResultPart).Output.(fantasy.ToolResultOutputContentText).Text
}

func indexHistory(history []fantasy.Message, tracker *skills.Tracker) []fantasy.Message {
	index := skillResidency{tracker: tracker}
	wire := slices.Clone(history)
	index.observe(wire)
	return wire
}

func TestSkillResidencyUsesPreparedHistory(t *testing.T) {
	t.Parallel()
	tracker := skills.NewTracker(skills.DiscoverBuiltin())
	path := skills.BuiltinPrefix + "jq/SKILL.md"
	data, err := json.Marshal(tools.ReadParams{FilePath: path})
	require.NoError(t, err)
	read := tools.NewReadTool(nil, nil, tracker, t.TempDir(), config.ToolRead{})
	resp, err := read.Run(t.Context(), fantasy.ToolCall{ID: "one", Name: toolnames.Read, Input: string(data)})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.True(t, tracker.IsLoaded("jq"))
	first := skillReadPair("one", string(data), resp.Content)
	second := skillReadPair("two", string(data), resp.Content)
	history := slices.Concat(first, second)
	wire := indexHistory(history, tracker)
	require.Equal(t, resp.Content, skillResultText(wire[1]))
	require.Equal(t, tools.ResidentSkillNotice(path), skillResultText(wire[3]))
	require.Equal(t, "two", wire[3].Content[0].(fantasy.ToolResultPart).ToolCallID)
	require.Equal(t, resp.Content, skillResultText(history[3]), "stored result must survive replay")
	// A different session, compaction or undo retains only the second pair.
	require.Equal(t, resp.Content, skillResultText(indexHistory(history[2:], tracker)[1]))
	tracker.SetActive([]*skills.Skill{{Name: "jq", SkillFilePath: "/override/SKILL.md"}})
	require.Equal(t, history, indexHistory(history, tracker), "a shadowed path is no longer an activation")
}

func TestSkillResidencyParallelReads(t *testing.T) {
	t.Parallel()
	tracker := skills.NewTracker([]*skills.Skill{{Name: "a", SkillFilePath: "/a/SKILL.md"}, {Name: "b", SkillFilePath: "/b/SKILL.md"}})
	const body = "<file>\n     1|same content\n</file>\n"
	a := skillReadPair("first", `{"file_path":"/a/SKILL.md"}`, body)
	b := skillReadPair("other", `{"file_path":"/b/SKILL.md"}`, body)
	c := skillReadPair("again", `{"file_path":"/a/SKILL.md"}`, body)
	history := []fantasy.Message{
		{Role: fantasy.MessageRoleAssistant, Content: slices.Concat(a[0].Content, b[0].Content, c[0].Content)},
		{Role: fantasy.MessageRoleTool, Content: slices.Concat(a[1].Content, b[1].Content, c[1].Content)},
	}
	out := indexHistory(history, tracker)
	for i, want := range []string{body, body, tools.ResidentSkillNotice("/a/SKILL.md")} {
		result := out[1].Content[i].(fantasy.ToolResultPart)
		require.Equal(t, want, result.Output.(fantasy.ToolResultOutputContentText).Text)
		require.Equal(t, body, history[1].Content[i].(fantasy.ToolResultPart).Output.(fantasy.ToolResultOutputContentText).Text)
	}
}

func TestSkillResidencyIncrementalSnapshots(t *testing.T) {
	t.Parallel()
	const path = "/review/SKILL.md"
	const input = `{"file_path":"/review/SKILL.md"}`
	const v1 = "<file>\n     1|v1\n</file>\n"
	const v2 = "<file>\n     1|v2\n</file>\n"
	index := skillResidency{tracker: skills.NewTracker([]*skills.Skill{{Name: "review", SkillFilePath: path}})}
	first := skillReadPair("first", input, v1)
	index.observe(first[:1])
	require.Empty(t, index.resident, "attempts alone do not establish residency")
	index.observe(first[1:])
	snapshot := index.resident
	require.Equal(t, v1, snapshot[path])
	again := skillReadPair("again", input, v1)
	index.observe(again[:1])
	index.observe(again[1:])
	require.Equal(t, tools.ResidentSkillNotice(path), skillResultText(again[1]))
	changed := skillReadPair("changed", input, v2)
	index.observe(changed[:1])
	index.observe(changed[1:])
	require.Equal(t, v2, index.resident[path])
	require.Equal(t, v1, snapshot[path], "later steps must not mutate a published snapshot")
	require.Empty(t, index.pending)
}

func TestSkillResidencyVersionChanges(t *testing.T) {
	t.Parallel()
	tracker := skills.NewTracker([]*skills.Skill{{Name: "review", SkillFilePath: "/review/SKILL.md"}})
	const input = `{"file_path":"/review/SKILL.md"}`
	const a = "<file>\n     1|v1\n</file>\n"
	const b = "<file>\n     1|v2\n</file>\n"
	history := slices.Concat(skillReadPair("a", input, a), skillReadPair("b", input, b), skillReadPair("c", input, a), skillReadPair("d", input, a))
	out := indexHistory(history, tracker)
	for i, want := range []string{a, b, a, tools.ResidentSkillNotice("/review/SKILL.md")} {
		require.Equal(t, want, skillResultText(out[i*2+1]))
	}
}

func TestSkillResidencyKeepsNonActivations(t *testing.T) {
	t.Parallel()
	tracker := skills.NewTracker([]*skills.Skill{{Name: "review", SkillFilePath: "/review/SKILL.md"}, {Name: "manual", SkillFilePath: "/manual/SKILL.md", DisableModelInvocation: true}})
	const input = `{"file_path":"/review/SKILL.md"}`
	const body = "<file>\n     1|text\n</file>\n"
	for _, tt := range []struct{ name, input, body string }{
		{"manual", `{"file_path":"/manual/SKILL.md"}`, body},
		{"reference", `{"file_path":"/review/reference.md"}`, body},
		{"limit", `{"file_path":"/review/SKILL.md","limit":2}`, body},
		{"offset", `{"file_path":"/review/SKILL.md","offset":2}`, body},
		{"invalid", "{", body},
		{"partial", input, "<file>\n     1|text\n\n(File has more lines.)\n</file>\n"},
		{"diagnostics", input, body + "more diagnostics"},
		{"no envelope", input, "truncated"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			history := slices.Concat(skillReadPair("a", tt.input, tt.body), skillReadPair("b", tt.input, tt.body))
			require.Equal(t, history, indexHistory(history, tracker))
		})
	}
	fail := skillReadPair("failure", input, body)
	fail[1].Content[0] = fantasy.ToolResultPart{ToolCallID: "failure", Output: fantasy.ToolResultOutputContentError{Error: errors.New("unavailable")}}
	history := slices.Concat(fail, skillReadPair("retry", input, body))
	require.Equal(t, history, indexHistory(history, tracker))
}
