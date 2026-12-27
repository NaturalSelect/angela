package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAgentPromptJSON(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		input string
		want  AgentPrompt
	}{
		{`"Review."`, AgentPrompt{Action: PromptReplace, Content: "Review."}},
		{`{"action":"replace","content":"Review."}`, AgentPrompt{Action: PromptReplace, Content: "Review."}},
		{`{"action":"append","content":"Review."}`, AgentPrompt{Action: PromptAppend, Content: "Review."}},
	} {
		var prompt AgentPrompt
		require.NoError(t, json.Unmarshal([]byte(tc.input), &prompt))
		require.Equal(t, tc.want, prompt)
		encoded, err := json.Marshal(prompt)
		require.NoError(t, err)
		require.JSONEq(t, `{"action":"`+string(tc.want.Action)+`","content":"Review."}`, string(encoded))
	}
	encoded, err := json.Marshal(Agent{})
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(encoded))
}

func TestAgentPromptRejectsInvalidConfig(t *testing.T) {
	t.Parallel()
	for _, input := range []string{
		`null`, `[]`, `false`, `{"content":"text"}`, `{"action":"append"}`,
		`{"action":"prepend","content":"text"}`, `{"action":"append","content":null}`,
		`{"action":"replace","content":42}`, `{"action":"append","content":"text","typo":true}`,
	} {
		_, err := loadFromBytes([][]byte{[]byte(`{"agents":{"coder":{"prompt":` + input + `}}}`)})
		require.ErrorContains(t, err, `agent "coder": invalid prompt`, input)
	}
}

func TestAgentPromptEmptyOverrides(t *testing.T) {
	t.Parallel()
	require.Equal(t, "Default.", AgentPrompt{Action: PromptReplace}.ApplyTo("Default."))

	global := []byte(`{"agents":{
		"coder":{"prompt":"Global."},
		"helper":{"prompt":{"action":"append","content":"Global."}},
		"explore":{"prompt":"Keep."},
		"reviewer":{"prompt":"Keep."}
	}}`)
	project := []byte(`{"agents":{
		"coder":{"prompt":""},
		"helper":{"prompt":{"action":"replace","content":""}},
		"explore":{"prompt":{"action":"append","content":""}},
		"reviewer":{}
	}}`)
	workspace := []byte(`{"agents":{
		"coder":{"prompt":{"action":"append","content":"Workspace."}},
		"helper":{"prompt":{"action":"append","content":"Workspace."}},
		"explore":{"prompt":{"action":"replace","content":""}},
		"reviewer":{"prompt":""}
	}}`)
	md := newAgentTestConfig(t, map[string]string{"helper": "Markdown.", "reviewer": "Review."})
	lower, err := loadFromBytes([][]byte{global, project})
	require.NoError(t, err)
	lower.Options = md.Options
	agents := lower.ResolveAgents()
	require.Equal(t, "Default.", agents[AgentCoder].Prompt.ApplyTo("Default."))
	require.Equal(t, "Markdown.", agents["helper"].Prompt.ApplyTo("Default."))
	require.Equal(t, "Keep.", agents[AgentExplore].Prompt.ApplyTo("Default."))
	require.Equal(t, "Keep.", agents["reviewer"].Prompt.ApplyTo("Default."))

	for _, layers := range [][][]byte{{global, project, workspace}, {mustMarshalConfig(lower), workspace}} {
		cfg, err := loadFromBytes(layers)
		require.NoError(t, err)
		cfg.Options = md.Options
		agents := cfg.ResolveAgents()
		require.Equal(t, "Default.\n\nWorkspace.", agents[AgentCoder].Prompt.ApplyTo("Default."))
		require.Equal(t, "Markdown.\n\nWorkspace.", agents["helper"].Prompt.ApplyTo("Default."))
		require.Equal(t, "Default.", agents[AgentExplore].Prompt.ApplyTo("Default."))
		require.Equal(t, "Review.", agents["reviewer"].Prompt.ApplyTo("Default."))
	}
}

func TestAgentPromptLayers(t *testing.T) {
	t.Parallel()
	global := []byte(`{"agents":{
		"coder":{"prompt":{"action":"append","content":"Global."}},
		"reviewer":{"prompt":"Review."},
		"explore":{"prompt":{"action":"append","content":"Discard."}},
		"title":{"prompt":"Discard."}
	}}`)
	project := []byte(`{"agents":{
		"coder":{"Prompt":{"action":"append","content":"Project."}},
		"reviewer":{"prompt":{"action":"append","content":"Report."}},
		"explore":{"prompt":"Search."},
		"title":{"prompt":{"action":"replace","content":"Name it."}},
		"helper":{"prompt":{"action":"append","content":"Help."}}
	}}`)
	lower, err := loadFromBytes([][]byte{global})
	require.NoError(t, err)
	md := newAgentTestConfig(t, map[string]string{"helper": "Markdown.", "reviewer": "Discard."})
	for _, base := range [][]byte{global, mustMarshalConfig(lower)} {
		cfg, err := loadFromBytes([][]byte{base, project})
		require.NoError(t, err)
		cfg.Options = md.Options
		agents := cfg.ResolveAgents()
		require.Equal(t, "Default.\n\nGlobal.\n\nProject.", agents[AgentCoder].Prompt.ApplyTo("Default.\n"))
		require.Equal(t, "Review.\n\nReport.", agents["reviewer"].Prompt.ApplyTo("Default."))
		require.Equal(t, "Search.", agents[AgentExplore].Prompt.ApplyTo("Default."))
		require.Equal(t, "Name it.", agents[AgentTitle].Prompt.ApplyTo("Default."))
		require.Equal(t, "Markdown.\n\nHelp.", agents["helper"].Prompt.ApplyTo("Default."))
		require.Equal(t, agents, cfg.ResolveAgents())
	}
}
