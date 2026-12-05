package agent

import (
	"cmp"
	"fmt"
	"log/slog"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/discover"
)

// responsesContinuationFor returns the continuation a model really gets, or
// empty when it gets none. The model's setting wins over the provider's, and
// "off" on either level means none. Models that talk chat completions skip it
// silently, because a provider-level setting reaches every model of the
// provider and warning for each of them on every turn would be noise.
func responsesContinuationFor(providerCfg config.ProviderConfig, model config.ProviderModel) config.ResponsesContinuation {
	continuation := cmp.Or(model.ResponsesContinuation, providerCfg.ResponsesContinuation)
	if continuation == "" || continuation == config.ResponsesContinuationOff {
		return ""
	}

	var reason string
	var usesResponses bool
	switch {
	case providerCfg.ID == string(catwalk.InferenceProviderCopilot):
		// NOTE: The Copilot client reads the plaintext body to pick X-Initiator, and WebSocket frames never reach it.
		reason = "the copilot client reads the plaintext request body"
	case providerCfg.Type == openai.Name:
		usesResponses = responsesAPIEnabled(providerCfg, model, model.ID)
	case providerCfg.Type == openaicompat.Name, discover.IsKnownCustomProvider(string(providerCfg.Type)):
		usesResponses = openaiCompatUsesResponses(providerCfg, model, model.ID)
	default:
		reason = "the provider has no Responses API continuation"
	}

	if reason != "" {
		slog.Warn("Ignoring responses_continuation for provider", "provider", providerCfg.ID, "reason", reason)
		return ""
	}
	if !usesResponses {
		return ""
	}
	return continuation
}

// responsesContinuationOptions turns the effective continuation into provider
// options. overHTTP and overWebSocket are the provider package's own
// constructors, so one function serves every provider.
func responsesContinuationOptions[O any](
	continuation config.ResponsesContinuation,
	overHTTP func() O,
	overWebSocket func() O,
) ([]O, error) {
	switch continuation {
	case "":
		return nil, nil
	case config.ResponsesContinuationHTTP:
		return []O{overHTTP()}, nil
	case config.ResponsesContinuationWebSocket:
		return []O{overWebSocket()}, nil
	default:
		return nil, fmt.Errorf("unknown responses_continuation %q", continuation)
	}
}
