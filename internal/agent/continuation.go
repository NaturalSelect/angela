package agent

import (
	"cmp"
	"fmt"
	"log/slog"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/discover"
)

// continuationFor returns the continuation a model really gets, or empty when
// it gets none. The model's setting wins over the provider's, and "off" on
// either level means none. Models that talk chat completions skip it silently,
// because a provider-level setting reaches every model of the provider and
// warning for each of them on every turn would be noise.
func continuationFor(providerCfg config.ProviderConfig, model config.ProviderModel) config.Continuation {
	continuation := cmp.Or(model.Continuation, providerCfg.Continuation)
	if continuation == "" || continuation == config.ContinuationOff {
		return ""
	}

	var reason string
	var supported bool
	switch {
	case providerCfg.ID == string(catwalk.InferenceProviderCopilot):
		// NOTE: The Copilot client reads the plaintext body to pick X-Initiator, and WebSocket frames never reach it.
		reason = "the copilot client reads the plaintext request body"
	case providerCfg.Type == openai.Name:
		supported = responsesAPIEnabled(providerCfg, model, model.ID)
	case providerCfg.Type == openaicompat.Name, discover.IsKnownCustomProvider(string(providerCfg.Type)):
		supported = openaiCompatUsesResponses(providerCfg, model, model.ID)
	case providerCfg.Type == anthropic.Name:
		if continuation == config.ContinuationWebSocket {
			reason = "anthropic message threads only continue over http"
		} else {
			supported = true
		}
	default:
		reason = "the provider type has no continuation"
	}

	if reason != "" {
		slog.Warn("Ignoring continuation for provider", "provider", providerCfg.ID, "reason", reason)
		return ""
	}
	if !supported {
		return ""
	}
	return continuation
}

// continuationOptions turns the effective continuation into provider options.
// overHTTP and overWebSocket are the provider package's own constructors, so
// one function serves every provider. A provider without a WebSocket
// transport passes nil for overWebSocket.
func continuationOptions[O any](
	continuation config.Continuation,
	overHTTP func() O,
	overWebSocket func() O,
) ([]O, error) {
	switch continuation {
	case "":
		return nil, nil
	case config.ContinuationHTTP:
		return []O{overHTTP()}, nil
	case config.ContinuationWebSocket:
		if overWebSocket == nil {
			return nil, fmt.Errorf("continuation %q is not supported by this provider", continuation)
		}
		return []O{overWebSocket()}, nil
	default:
		return nil, fmt.Errorf("unknown continuation %q", continuation)
	}
}
