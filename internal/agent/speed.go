package agent

import (
	"cmp"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/NaturalSelect/angela/internal/config"
)

// NOTE: An empty key leaves native options alone; an empty value clears them.
type requestSpeed struct {
	key       string
	value     string
	extraBody bool
}

func speedFor(provider config.ProviderConfig, model config.ProviderModel) requestSpeed {
	speed := cmp.Or(model.Speed, provider.Speed)
	if speed == "" {
		return requestSpeed{}
	}

	var mode requestSpeed
	switch provider.Type {
	case openai.Name, openaicompat.Name:
		if usesOpenCodeMessages(provider.ID, model.ID) {
			break
		}
		tier := requestSpeed{key: "service_tier", extraBody: provider.Type == openaicompat.Name}
		switch speed {
		case config.SpeedFast:
			tier.value = "priority"
		case config.SpeedStandard:
			tier.value = "default"
		case config.SpeedUltrafast, config.SpeedFlex:
			tier.value = string(speed)
		}
		return tier
	case anthropic.Name:
		mode = requestSpeed{key: "speed", extraBody: true}
		if speed == config.SpeedFast || speed == config.SpeedStandard {
			mode.value = string(speed)
			return mode
		}
	}
	if speed != config.SpeedAuto {
		warnings.warn("Ignoring unsupported speed", "provider", provider.ID, "model", model.ID, "speed", speed)
	}
	return mode
}

func (s requestSpeed) applyTo(options map[string]any) {
	if s.key == "" {
		return
	}
	body := extraBodyOf(options)
	delete(options, s.key)
	delete(body, s.key)
	if s.value == "" {
		return
	}
	if s.extraBody {
		if body == nil {
			body = make(map[string]any)
			options["extra_body"] = body
		}
		body[s.key] = s.value
	} else {
		options[s.key] = s.value
	}
}

func speedOnlyOptions(provider config.ProviderConfig, model config.ProviderModel) fantasy.ProviderOptions {
	speed := speedFor(provider, model)
	if speed.value == "" {
		return nil
	}
	return parseRequestOptions(provider, model, map[string]any{}, speed)
}
