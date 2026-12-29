package config

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/stretchr/testify/require"
)

// TestCloneForWrite_Isolation verifies that mutating a clone never reaches
// back into the original Config. This is the contract the store's
// copy-on-write mutators depend on for race-free publishing.
func TestCloneForWrite_Isolation(t *testing.T) {
	t.Parallel()

	orig := &Config{
		Slots: map[SlotName]SlotDefinition{
			SlotMain: {Provider: "openai", Model: "gpt-4"},
		},
		RecentModels: map[SlotName][]SelectedModel{
			SlotMain: {{Provider: "openai", Model: "gpt-4"}},
		},
		MCP:       MCPs{"a": {}},
		Providers: csync.NewMap[string, ProviderConfig](),
		Options: &Options{
			TUI:         &TUIOptions{CompactMode: false},
			Translation: &TranslationOptions{WorkingLanguage: "English"},
		},
	}

	clone := orig.cloneForWrite()

	// Mutate every field the typed mutators touch.
	clone.Slots[SlotMain] = SlotDefinition{Provider: "anthropic", Model: "claude"}
	clone.RecentModels[SlotMain] = []SelectedModel{{Provider: "anthropic", Model: "claude"}}
	clone.MCP["b"] = MCPConfig{}
	clone.Options.TUI.CompactMode = true
	clone.Options.Translation.WorkingLanguage = "French"
	enabled := true
	clone.Options.TUI.Transparent = &enabled

	// The original must be untouched.
	require.Equal(t, "openai", orig.Slots[SlotMain].Provider, "Models leaked")
	require.Equal(t, "openai", orig.RecentModels[SlotMain][0].Provider, "RecentModels leaked")
	require.NotContains(t, orig.MCP, "b", "MCP leaked")
	require.False(t, orig.Options.TUI.CompactMode, "Options.TUI.CompactMode leaked")
	require.Nil(t, orig.Options.TUI.Transparent, "Options.TUI.Transparent leaked")
	require.Equal(t, "English", orig.Options.Translation.WorkingLanguage)
}

// TestActiveAgentCloneSharesNothing pins C2. A session's instance is
// handed out from the published config, so anything the clone still
// aliases is state two sessions share — and that the global config
// hands out again on the next instantiation. The shallow copy reached
// exactly one level; every field below walks one of the paths it
// missed.
func TestActiveAgentCloneSharesNothing(t *testing.T) {
	t.Parallel()

	// Every field gets its own variable: sharing one would let a
	// single mutation trip an unrelated assertion and point at the
	// wrong path.
	agentDisabled, agentHidden := true, true
	agentTokens, agentTemp := int64(100), 0.5
	pick := VariantStack{"low"}

	orig := ActiveAgent{
		Agent: Agent{
			ID:            "coder",
			Model:         ModelSelection{Slot: SlotMain, Variant: &pick},
			Disabled:      &agentDisabled,
			Hidden:        &agentHidden,
			MaxTokens:     &agentTokens,
			Temperature:   &agentTemp,
			DisabledTools: []string{"bash"},
			ContextPaths:  []string{"AGENTS.md"},
			AllowedTools:  &AllowedToolSet{Kind: ToolSetScope, Tools: []string{"read"}},
			AllowedMCP: &AllowedMCPSet{
				Kind:    ToolSetScope,
				Servers: map[string][]string{"github": {"create_issue"}},
			},
		},
		Model:        SelectedModel{Provider: "openai", Model: "gpt-4", Variant: pick},
		SessionModel: ModelSelection{Provider: "openai", Model: "gpt-4", Variant: &pick},
		AgentPicks: map[string]ModelSelection{
			"coder": {Provider: "openai", Model: "gpt-4", Variant: &pick},
		},
	}

	clone := orig.Clone()

	// Mutate every mutable thing the clone reaches.
	*clone.Agent.Disabled = false
	*clone.Agent.Hidden = false
	*clone.Agent.MaxTokens = 999
	*clone.Agent.Temperature = 9.9
	clone.Agent.DisabledTools[0] = "edit"
	clone.Agent.ContextPaths[0] = "OTHER.md"
	clone.Agent.AllowedTools.Tools[0] = "write"
	clone.Agent.AllowedMCP.Servers["github"][0] = "delete_repo"
	clone.Agent.AllowedMCP.Servers["gitlab"] = []string{"anything"}

	(*clone.Agent.Model.Variant)[0] = "high"
	clone.Model.Variant[0] = "high"

	clone.AgentPicks["explore"] = ModelSelection{Provider: "groq", Model: "llama"}
	(*clone.AgentPicks["coder"].Variant)[0] = "high"
	(*clone.SessionModel.Variant)[0] = "high"

	// Nothing above may be visible through the original.
	require.True(t, *orig.Agent.Disabled, "Agent.Disabled leaked")
	require.True(t, *orig.Agent.Hidden, "Agent.Hidden leaked")
	require.Equal(t, int64(100), *orig.Agent.MaxTokens, "Agent.MaxTokens leaked")
	require.InDelta(t, 0.5, *orig.Agent.Temperature, 0.0001, "Agent.Temperature leaked")
	require.Equal(t, []string{"bash"}, orig.Agent.DisabledTools, "Agent.DisabledTools leaked")
	require.Equal(t, []string{"AGENTS.md"}, orig.Agent.ContextPaths, "Agent.ContextPaths leaked")
	require.Equal(t, []string{"read"}, orig.Agent.AllowedTools.Tools, "AllowedTools.Tools leaked")
	require.Equal(t, []string{"create_issue"}, orig.Agent.AllowedMCP.Servers["github"], "AllowedMCP tool list leaked")
	require.NotContains(t, orig.Agent.AllowedMCP.Servers, "gitlab", "AllowedMCP.Servers leaked")

	require.Equal(t, VariantStack{"low"}, *orig.Agent.Model.Variant, "configured variant leaked")
	require.Equal(t, VariantStack{"low"}, orig.Model.Variant, "resolved variant leaked")
	require.NotContains(t, orig.AgentPicks, "explore", "AgentPicks leaked")
	require.Equal(t, VariantStack{"low"}, *orig.AgentPicks["coder"].Variant, "AgentPicks variant leaked")
	require.Equal(t, VariantStack{"low"}, *orig.SessionModel.Variant, "SessionModel variant leaked")
}

// TestProviderModelCloneSharesNothing pins the same isolation contract
// for a catalog model's own preset — sampling parameters and named
// variants — which now lives on ProviderModel instead of on the
// session's SelectedModel reference. A shallow copy would leave two
// providers (or two variant lookups) sharing the same options map.
func TestProviderModelCloneSharesNothing(t *testing.T) {
	t.Parallel()

	modelTemp, modelTopK := 0.5, int64(100)
	variantEffort, variantTokens := "low", int64(100)
	useResponses := true

	orig := ProviderModel{
		Model: catwalk.Model{
			ID: "gpt-4",
			Options: catwalk.ModelOptions{
				Temperature: &modelTemp,
				TopK:        &modelTopK,
				ProviderOptions: map[string]any{
					"extra_body": map[string]any{"beta": "on"},
					"stop":       []any{"END"},
				},
			},
			ReasoningLevels: []string{"low", "high"},
		},
		UseResponses:  &useResponses,
		SupportsAudio: new(true),
		SupportsVideo: new(false),
		Variants: map[string]SelectedModelOverride{
			"deep": {
				ReasoningEffort: &variantEffort,
				ContextWindow:   new(int64(64000)),
				MaxTokens:       &variantTokens,
				ProviderOptions: map[string]any{"nested": map[string]any{"k": "v"}},
			},
		},
	}

	clone := orig.clone()

	// Mutate every mutable thing the clone reaches.
	*clone.Options.Temperature = 9.9
	*clone.Options.TopK = 999
	clone.Options.ProviderOptions["extra_body"].(map[string]any)["beta"] = "off"
	clone.Options.ProviderOptions["stop"].([]any)[0] = "STOP"
	clone.Options.ProviderOptions["added"] = true
	clone.ReasoningLevels[0] = "medium"
	*clone.UseResponses = false
	*clone.SupportsAudio = false
	*clone.SupportsVideo = true

	deepVariant := clone.Variants["deep"]
	*deepVariant.ReasoningEffort = "high"
	*deepVariant.ContextWindow = 128000
	*deepVariant.MaxTokens = 999
	deepVariant.ProviderOptions["nested"].(map[string]any)["k"] = "changed"
	clone.Variants["extra"] = SelectedModelOverride{}

	// Nothing above may be visible through the original.
	require.InDelta(t, 0.5, *orig.Options.Temperature, 0.0001, "Options.Temperature leaked")
	require.Equal(t, int64(100), *orig.Options.TopK, "Options.TopK leaked")
	require.Equal(t, "on", orig.Options.ProviderOptions["extra_body"].(map[string]any)["beta"],
		"nested ProviderOptions map leaked")
	require.Equal(t, "END", orig.Options.ProviderOptions["stop"].([]any)[0],
		"nested ProviderOptions slice leaked")
	require.NotContains(t, orig.Options.ProviderOptions, "added", "ProviderOptions leaked")
	require.Equal(t, "low", orig.ReasoningLevels[0], "ReasoningLevels leaked")
	require.True(t, *orig.UseResponses, "UseResponses leaked")
	require.True(t, *orig.SupportsAudio, "SupportsAudio leaked")
	require.False(t, *orig.SupportsVideo, "SupportsVideo leaked")

	origVariant := orig.Variants["deep"]
	require.Equal(t, "low", *origVariant.ReasoningEffort, "variant ReasoningEffort leaked")
	require.Equal(t, int64(64000), *origVariant.ContextWindow, "variant ContextWindow leaked")
	require.Equal(t, int64(100), *origVariant.MaxTokens, "variant MaxTokens leaked")
	require.Equal(t, "v", origVariant.ProviderOptions["nested"].(map[string]any)["k"],
		"variant nested ProviderOptions leaked")
	require.NotContains(t, orig.Variants, "extra", "Variants leaked")
}
