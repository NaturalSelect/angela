package agent

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/skills"
)

func skillReadPart(t testing.TB, id, path, text string, limit int) fantasy.ToolResultPart {
	t.Helper()
	metadata, err := json.Marshal(tools.ReadResponseMetadata{
		FilePath: path, Content: text, ResourceType: tools.ReadResourceSkill,
		FullSkillRead: &tools.ReadParams{FilePath: path, Limit: limit},
	})
	require.NoError(t, err)
	return fantasy.ToolResultPart{ToolCallID: id, ClientMetadata: string(metadata), Output: fantasy.ToolResultOutputContentText{Text: text}}
}

func skillResultText(part fantasy.MessagePart) string {
	return part.(fantasy.ToolResultPart).Output.(fantasy.ToolResultOutputContentText).Text
}

func TestSkillIndexUsesOnlyVisibleHistory(t *testing.T) {
	t.Parallel()
	const path = "/a/SKILL.md"
	tracker := skills.NewTracker([]*skills.Skill{{Name: "a", SkillFilePath: path}, {Name: "b", SkillFilePath: "/b/SKILL.md"}})
	a := &sessionAgent{skillTracker: tracker}
	history := []fantasy.Message{
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{skillReadPart(t, "first", path, "body", 0)}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			skillReadPart(t, "other", "/b/SKILL.md", "body", 0),
			skillReadPart(t, "again", path, "body", 0),
			skillReadPart(t, "forced", path, "body", 20),
		}},
	}
	wire := slices.Clone(history)
	index := a.skillIndex(resolvedAgent{}, nil)
	index.prepare(wire[:1])
	index.prepare(wire[1:])
	require.Equal(t, history[0], wire[0])
	require.Equal(t, "body", skillResultText(wire[1].Content[0]))
	require.Contains(t, skillResultText(wire[1].Content[1]), "limit 1000000")
	duplicate := wire[1].Content[1].(fantasy.ToolResultPart)
	require.Equal(t, "again", duplicate.ToolCallID)
	require.Empty(t, duplicate.ClientMetadata)
	require.NotEmpty(t, history[1].Content[1].(fantasy.ToolResultPart).ClientMetadata)
	require.Equal(t, "body", skillResultText(wire[1].Content[2]))
	require.Equal(t, "body", skillResultText(history[1].Content[1]))

	remaining := slices.Clone(history[1:])
	a.skillIndex(resolvedAgent{}, nil).prepare(remaining)
	require.Equal(t, history[1:], remaining, "undo or a summary dropped the first read")
	tracker.SetActive([]*skills.Skill{{Name: "a", SkillFilePath: "/override/a/SKILL.md"}})
	wire = slices.Clone(history)
	a.skillIndex(resolvedAgent{}, nil).prepare(wire)
	require.Equal(t, history, wire, "a shadowed path is no longer an activation")
}

func TestSkillIndexKeepsUnverifiedResults(t *testing.T) {
	t.Parallel()
	const path = "/a/SKILL.md"
	a := &sessionAgent{skillTracker: skills.NewTracker([]*skills.Skill{{Name: "a", SkillFilePath: path}})}
	part := skillReadPart(t, "read", path, "body", 0)
	provider := part
	provider.ProviderExecuted = true
	failed := part
	failed.Output = fantasy.ToolResultOutputContentError{Error: errors.New("unavailable")}
	hooked := part
	hooked.ClientMetadata = `{"hook":{},` + part.ClientMetadata[1:]
	unmarked := part
	unmarked.ClientMetadata = `{"file_path":"/a/SKILL.md","resource_type":"skill"}`
	for _, result := range []fantasy.ToolResultPart{provider, failed, hooked, unmarked} {
		history := []fantasy.Message{{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{result, result, part}}}
		wire := slices.Clone(history)
		a.skillIndex(resolvedAgent{}, nil).prepare(wire)
		require.Equal(t, history, wire)
	}
	for _, result := range []fantasy.ToolResultPart{hooked, unmarked} {
		history := []fantasy.Message{{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{part, result, part}}}
		wire := slices.Clone(history)
		a.skillIndex(resolvedAgent{}, nil).prepare(wire)
		require.Equal(t, history, wire, "an intervening read may have shown another version")
	}
}
