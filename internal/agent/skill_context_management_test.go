package agent

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/skills"
)

func TestSkillResidencyServerEditsContext(t *testing.T) {
	t.Parallel()
	require.False(t, serverEditsContext(nil))
	for _, option := range []fantasy.ProviderOptionsData{
		&anthropic.ProviderOptions{}, &openrouter.ProviderOptions{},
		&vercel.ProviderOptions{}, &openaicompat.ProviderOptions{},
		&google.ProviderOptions{}, &openai.ProviderOptions{}, &openai.ResponsesProviderOptions{},
	} {
		require.False(t, serverEditsContext(fantasy.ProviderOptions{"provider": option}), "unexpected bypass for %T", option)
	}
	unreadable := &anthropic.ProviderOptions{ExtraBody: map[string]any{"invalid": make(chan int)}}
	require.True(t, serverEditsContext(fantasy.ProviderOptions{anthropic.Name: unreadable}))
}

func TestSkillResidencyServerEditsContextFromMergedOptions(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		opts    map[string]any
		managed bool
	}{
		{"nested", extraBody("context_management", map[string]any{"edits": []any{map[string]any{"type": "future_edit"}}}), true},
		{"dotted", extraBody("context_management.edits.0.type", "future_edit"), true},
		{"unrelated", extraBody("speed", "fast"), false},
	} {
		for _, backend := range []catwalk.Type{anthropic.Name, openaicompat.Name, openrouter.Name, vercel.Name} {
			t.Run(tt.name+"/"+string(backend), func(t *testing.T) {
				t.Parallel()
				provider := config.ProviderConfig{Type: backend, ProviderOptions: tt.opts}
				require.Equal(t, tt.managed, serverEditsContext(getProviderOptions(Model{}, provider, "")))

				provider.ProviderOptions = nil
				model := Model{}
				model.CatwalkCfg.Options.ProviderOptions = tt.opts
				require.Equal(t, tt.managed, serverEditsContext(getProviderOptions(model, provider, "")))

				base := config.ProviderModel{Variants: map[string]config.SelectedModelOverride{"variant": {ProviderOptions: tt.opts}}}
				model.CatwalkCfg, _ = base.WithVariants(config.VariantStack{"variant"})
				require.Equal(t, tt.managed, serverEditsContext(getProviderOptions(model, provider, "")))
			})
		}
	}
}

func TestSkillResidencyBypassesServerManagedContext(t *testing.T) {
	t.Parallel()
	for _, edit := range []string{
		"clear_tool_uses_20250919", "compact_20260112", "unknown_edit", "client_extra_body",
		"client_dotted_extra_body", "dotted_provider_option", "dotted_variant_option",
	} {
		t.Run(edit, func(t *testing.T) {
			t.Parallel()
			e := newNoticeAgentEnv(t)
			e.sa.generateTitle = nil
			sess, err := e.env.sessions.Create(t.Context(), "session")
			require.NoError(t, err)
			e.sa.skillTracker = skills.NewTracker(skills.DiscoverBuiltin())
			read := tools.NewReadTool(nil, nil, e.sa.skillTracker, t.TempDir(), config.ToolRead{})
			model := newMockLanguageModel(t)
			agent := largeWindowAgent(model)
			provider := config.ProviderConfig{Type: anthropic.Name}
			opts := extraBody("context_management", map[string]any{"edits": []any{map[string]any{"type": edit}}})
			switch edit {
			case "client_extra_body", "client_dotted_extra_body":
				coord := newModelPrefTestCoordinator(t, nil)
				providers := coord.cfg.Config().Providers
				cfg, ok := providers.Get("mock")
				require.True(t, ok)
				cfg.Type = openaicompat.Name
				cfg.ExtraBody = extraBodyOf(opts)
				if edit == "client_dotted_extra_body" {
					cfg.ExtraBody = map[string]any{"context_management.edits.0.type": "future_edit"}
				}
				providers.Set("mock", cfg)
				agent = resolveCoder(t, coord)
				require.True(t, agent.serverManagedContext)
				compact := coord.buildCompactAgent(t.Context(), agent.Host)
				require.NoError(t, compact.Err)
				require.True(t, compact.editsContextOnServer(nil))
				agent.Model.Model = model
				provider = cfg
			case "compact_20260112":
				agent.Model.CatwalkCfg.Options.ProviderOptions = opts
			case "dotted_provider_option":
				provider.ProviderOptions = extraBody("context_management.edits.0.type", "future_edit")
			case "dotted_variant_option":
				agent.Model.CatwalkCfg.Variants = map[string]config.SelectedModelOverride{
					"managed": {ProviderOptions: extraBody("context_management.edits.0.type", "future_edit")},
				}
				agent.Model.CatwalkCfg, _ = agent.Model.CatwalkCfg.WithVariants(config.VariantStack{"managed"})
			default:
				provider.ProviderOptions = opts
			}
			agent.FormalTools = []fantasy.AgentTool{read}
			agent.ActualTools = agent.FormalTools
			call := SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "read jq", ProviderOptions: getProviderOptions(agent.Model, provider, "")}
			sent := runSkillTurn(t, e, model, call, skillReadStream("first"), skillReadStream("again"))
			require.Contains(t, sent["first"], "name: jq")
			require.Equal(t, sent["first"], sent["again"])
			require.Equal(t, sent, runSkillTurn(t, e, model, call), "replay must preserve both bodies")
		})
	}
}
