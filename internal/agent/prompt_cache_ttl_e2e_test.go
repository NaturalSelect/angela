package agent

import (
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
)

// cacheControlsIn collects every cache_control value in a request body.
func cacheControlsIn(value any) []any {
	var found []any
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if key == "cache_control" {
				found = append(found, child)
				continue
			}
			found = append(found, cacheControlsIn(child)...)
		}
	case []any:
		for _, child := range v {
			found = append(found, cacheControlsIn(child)...)
		}
	}
	return found
}

func TestAnthropicPromptCacheTTLReachesEveryBreakpoint(t *testing.T) {
	t.Parallel()

	fiveMinutes := map[string]any{"type": "ephemeral"}
	oneHour := map[string]any{"type": "ephemeral", "ttl": "1h"}
	tests := []struct {
		name     string
		provider config.ProviderConfig
		model    config.ProviderModel
		want     map[string]any
	}{
		{
			name:  "unset sends no ttl",
			model: config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:  fiveMinutes,
		},
		{
			name:     "provider level one hour",
			provider: config.ProviderConfig{PromptCacheTTL: config.PromptCacheTTL1h},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}},
			want:     oneHour,
		},
		{
			name:     "model level five minutes turns off the provider setting",
			provider: config.ProviderConfig{PromptCacheTTL: config.PromptCacheTTL1h},
			model:    config.ProviderModel{Model: catwalk.Model{ID: "m"}, PromptCacheTTL: config.PromptCacheTTL5m},
			want:     fiveMinutes,
		},
		{
			name:  "model level one hour",
			model: config.ProviderModel{Model: catwalk.Model{ID: "m"}, PromptCacheTTL: config.PromptCacheTTL1h},
			want:  oneHour,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			requests := runAnthropicLookupTurn(t, tt.provider, tt.model).recorded()

			require.Len(t, requests, 2)
			// NOTE: Request two has a breakpoint on the tools, the system prompt, the first user message and the tool result.
			require.Len(t, cacheControlsIn(requests[1].body), 4)
			for _, request := range requests {
				require.NotEmpty(t, cacheControlsIn(request.body))
				for _, cacheControl := range cacheControlsIn(request.body) {
					require.Equal(t, tt.want, cacheControl)
				}
			}
		})
	}
}

func TestAnthropicPromptCacheTTLSurvivesMessageThreads(t *testing.T) {
	t.Parallel()

	provider := config.ProviderConfig{PromptCacheTTL: config.PromptCacheTTL1h, Continuation: config.ContinuationHTTP}
	model := config.ProviderModel{Model: catwalk.Model{ID: "m"}}
	requests := runAnthropicLookupTurn(t, provider, model).recorded()

	require.Len(t, requests, 2)
	require.Equal(t, map[string]any{"type": "continue", "previous_message_id": "msg_1"}, requests[1].body["thread"])
	// NOTE: A continued request carries only the new messages, so the tool result holds the one breakpoint left.
	require.Equal(t, []any{map[string]any{"type": "ephemeral", "ttl": "1h"}}, cacheControlsIn(requests[1].body))
}
