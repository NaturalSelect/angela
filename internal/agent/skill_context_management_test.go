package agent

import (
	"context"
	"reflect"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/skills"
)

func TestSkillResidencyServerEditsContext(t *testing.T) {
	t.Parallel()
	body := map[string]any{"context_management": map[string]any{}}
	require.False(t, serverEditsContext(nil))
	require.False(t, serverEditsContext(getProviderOptions(Model{}, config.ProviderConfig{Type: anthropic.Name, ProviderOptions: extraBody("speed", "fast")}, "")))
	// Include every options type produced by getProviderOptions, even
	// those without ExtraBody today. An SDK adding that field must not
	// silently enable deduplication for server-managed requests.
	for _, option := range []fantasy.ProviderOptionsData{
		&anthropic.ProviderOptions{}, &openrouter.ProviderOptions{},
		&vercel.ProviderOptions{}, &openaicompat.ProviderOptions{},
		&google.ProviderOptions{}, &openai.ProviderOptions{}, &openai.ResponsesProviderOptions{},
	} {
		field := reflect.ValueOf(option).Elem().FieldByName("ExtraBody")
		if !field.IsValid() {
			continue
		}
		field.Set(reflect.ValueOf(body))
		require.True(t, serverEditsContext(fantasy.ProviderOptions{"provider": option}), "missing context management check for %T", option)
	}
	require.True(t, serverEditsContext(fantasy.ProviderOptions{openaicompat.Name: &openaicompat.ProviderOptions{ExtraBody: map[string]any{"context_management.edits.0.type": "future_edit"}}}))
}

func TestSkillResidencyBypassesServerManagedContext(t *testing.T) {
	t.Parallel()
	for _, edit := range []string{"clear_tool_uses_20250919", "compact_20260112", "unknown_edit", "client_extra_body"} {
		t.Run(edit, func(t *testing.T) {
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
			provider := config.ProviderConfig{Type: anthropic.Name}
			opts := extraBody("context_management", map[string]any{"edits": []any{map[string]any{"type": edit}}})
			switch edit {
			case "client_extra_body":
				coord := newModelPrefTestCoordinator(t, nil)
				providers := coord.cfg.Config().Providers
				cfg, ok := providers.Get("mock")
				require.True(t, ok)
				cfg.Type = openaicompat.Name
				cfg.ExtraBody = extraBodyOf(opts)
				providers.Set("mock", cfg)
				resolved := resolveCoder(t, coord)
				require.True(t, resolved.serverManagedContext)
				compact := coord.buildCompactAgent(t.Context(), resolved.Host)
				require.NoError(t, compact.Err)
				require.True(t, compact.editsContextOnServer(nil))
				// Keep the resolved client configuration, replacing only the
				// network model and tools with the local test dependencies.
				resolved.Model.Model = model
				resolved.FormalTools = agent.FormalTools
				resolved.ActualTools = agent.ActualTools
				agent = resolved
				provider = cfg
			case "compact_20260112":
				agent.Model.CatwalkCfg.Options.ProviderOptions = opts
			default:
				provider.ProviderOptions = opts
			}
			call := SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "read jq", ProviderOptions: getProviderOptions(agent.Model, provider, "")}
			var sent []fantasy.Call
			finish := func(_ context.Context, c fantasy.Call) (fantasy.StreamResponse, error) {
				sent = append(sent, c)
				return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
			}
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(skillReadStream("first"), nil)
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(skillReadStream("again"), nil)
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(finish)
			_, err = e.sa.Run(t.Context(), call)
			require.NoError(t, err)
			// A subsequent turn must preserve both results when replaying history too.
			model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(finish)
			_, err = e.sa.Run(t.Context(), call)
			require.NoError(t, err)
			require.Len(t, sent, 2)
			for _, request := range sent {
				results := map[string]string{}
				for _, m := range request.Prompt {
					if m.Role != fantasy.MessageRoleTool {
						continue
					}
					for _, part := range m.Content {
						tr := part.(fantasy.ToolResultPart)
						results[tr.ToolCallID] = tr.Output.(fantasy.ToolResultOutputContentText).Text
					}
				}
				require.Contains(t, results["first"], "name: jq")
				require.Equal(t, results["first"], results["again"], "neither Read preflight nor replay may suppress a full copy")
			}
		})
	}
}
