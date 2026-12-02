package agent

import (
	"fmt"
	"log/slog"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/NaturalSelect/angela/internal/config"
)

var fantasyRequestEncodings = map[config.RequestEncoding]fantasy.RequestEncoding{
	config.RequestEncodingGzip:    fantasy.RequestEncodingGzip,
	config.RequestEncodingBrotli:  fantasy.RequestEncodingBrotli,
	config.RequestEncodingZstd:    fantasy.RequestEncodingZstd,
	config.RequestEncodingDeflate: fantasy.RequestEncodingDeflate,
}

// requestCompressionFor returns the provider's request_compression setting,
// or nil when it is unset or the provider cannot honour it. Providers that
// cannot honour it send plaintext and log a warning instead of failing.
func requestCompressionFor(providerCfg config.ProviderConfig) *config.RequestCompression {
	if providerCfg.RequestCompression == nil {
		return nil
	}

	var reason string
	switch {
	case providerCfg.Type == bedrock.Name:
		// NOTE: Bedrock signs the request body, so changing it breaks the signature.
		reason = "bedrock signs the request body"
	case providerCfg.Type == openrouter.Name, providerCfg.Type == vercel.Name, providerCfg.Type == azure.Name:
		reason = "the provider has no request compression support"
	case providerCfg.ID == string(catwalk.InferenceProviderCopilot):
		// NOTE: The Copilot client reads the plaintext body to pick X-Initiator.
		reason = "the copilot client reads the plaintext request body"
	default:
		return providerCfg.RequestCompression
	}

	slog.Warn("Ignoring request_compression for provider", "provider", providerCfg.ID, "reason", reason)
	return nil
}

// requestCompressionOptions turns the setting into provider options. enable
// and setLevel are the provider package's own constructors, so one function
// serves every provider. The level is checked by fantasy when the provider is
// built, not here.
func requestCompressionOptions[O any](
	compression *config.RequestCompression,
	enable func(...fantasy.RequestEncoding) O,
	setLevel func(fantasy.RequestEncoding, string) O,
) ([]O, error) {
	if compression == nil {
		return nil, nil
	}
	encoding, ok := fantasyRequestEncodings[compression.Encoding]
	if !ok {
		return nil, fmt.Errorf("unknown request_compression encoding %q", compression.Encoding)
	}
	opts := []O{enable(encoding)}
	if compression.Level != "" {
		opts = append(opts, setLevel(encoding, compression.Level))
	}
	return opts, nil
}
