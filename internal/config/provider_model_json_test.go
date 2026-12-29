package config

import (
	"encoding/json"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"
)

func TestProviderModelJSON_WritesRenamedKeys(t *testing.T) {
	t.Parallel()

	out, err := json.Marshal(ProviderModel{Model: catwalk.Model{
		ID:                     "m",
		DefaultMaxTokens:       8192,
		DefaultReasoningEffort: "high",
	}})
	require.NoError(t, err)

	var keys map[string]any
	require.NoError(t, json.Unmarshal(out, &keys))
	require.EqualValues(t, 8192, keys["max_tokens"])
	require.Equal(t, "high", keys["reasoning_effort"])
	require.NotContains(t, keys, "default_max_tokens")
	require.NotContains(t, keys, "default_reasoning_effort")
}

func TestProviderModelJSON_OmitsEmptyReasoningEffort(t *testing.T) {
	t.Parallel()

	out, err := json.Marshal(ProviderModel{Model: catwalk.Model{ID: "m"}})
	require.NoError(t, err)
	require.NotContains(t, string(out), "reasoning_effort")
}

func TestProviderModelJSON_Attachments(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		input, output        string
		images, audio, video bool
	}{
		{`false`, `false`, false, false, false},
		{`true`, `true`, true, false, false},
		{`[]`, `false`, false, false, false},
		{`["image"]`, `true`, true, false, false},
		{`["audio"]`, `["audio"]`, false, true, false},
		{`["video"]`, `["video"]`, false, false, true},
		{`["pdf"]`, `["pdf"]`, false, false, false},
		{`["image","pdf"]`, `["image","pdf"]`, true, false, false},
		{`["image","video"]`, `["image","video"]`, true, false, true},
		{`["audio","video"]`, `["audio","video"]`, false, true, true},
		{`["image","video","audio"]`, `["image","video","audio"]`, true, true, true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()
			model := ProviderModel{Model: catwalk.Model{SupportsImages: !tc.images}}
			require.NoError(t, json.Unmarshal([]byte(`{"supports_attachments":`+tc.input+`}`), &model))
			require.Equal(t, tc.images, model.SupportsImages)
			for _, defaults := range []bool{false, true} {
				audio, video := model.Attachments.RecordingSupport(defaults)
				require.Equal(t, tc.audio, audio)
				require.Equal(t, tc.video, video)
			}

			out, err := json.Marshal(model.clone())
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(out, &fields))
			require.JSONEq(t, tc.output, string(fields["supports_attachments"]))
			require.NotContains(t, fields, "supports_audio")
			require.NotContains(t, fields, "supports_video")
		})
	}
}

func TestProviderModelJSON_OmittedAttachmentsKeepDefaults(t *testing.T) {
	t.Parallel()

	model := ProviderModel{Model: catwalk.Model{SupportsImages: true}}
	require.NoError(t, json.Unmarshal([]byte(`{"id":"model"}`), &model))
	require.True(t, model.SupportsImages)
	require.Nil(t, model.Attachments)
	out, err := json.Marshal(model)
	require.NoError(t, err)
	require.NotContains(t, string(out), "supports_attachments")
}

func TestProviderModelJSON_RejectsInvalidAttachments(t *testing.T) {
	t.Parallel()

	for _, value := range []string{`null`, `1`, `"audio"`, `{}`, `[null]`, `[false]`, `["image","docx"]`, `["audio","audio"]`, `["pdf","pdf"]`} {
		_, err := loadFromBytes([][]byte{[]byte(`{"providers":{"acme":{"models":[{"id":"m","supports_attachments":` + value + `}]}}}`)})
		require.ErrorContains(t, err, "supports_attachments", value)
	}
}

func TestProviderModelJSON_RoundTripKeepsEveryField(t *testing.T) {
	t.Parallel()

	useResponses := true
	effort := "low"
	want := ProviderModel{
		Model: catwalk.Model{
			ID:                     "m",
			Name:                   "M",
			ContextWindow:          200000,
			DefaultMaxTokens:       8192,
			CanReason:              true,
			ReasoningLevels:        []string{"low", "high"},
			DefaultReasoningEffort: "high",
			SupportsImages:         true,
		},
		Attachments:  AttachmentTypes{"image", "audio"},
		Think:        true,
		UseResponses: &useResponses,
		Continuation: ContinuationWebSocket,
		Speed:        SpeedStandard,
		Variants:     map[string]SelectedModelOverride{"quick": {ReasoningEffort: &effort, Speed: new(SpeedFast)}},
	}

	out, err := json.Marshal(want)
	require.NoError(t, err)

	var got ProviderModel
	require.NoError(t, json.Unmarshal(out, &got))
	require.Equal(t, want, got)
}

func TestLoadFromBytesReadsContinuationOnBothLevels(t *testing.T) {
	t.Parallel()

	cfg, err := loadFromBytes([][]byte{[]byte(`{
		"providers": {"acme": {
			"type": "openai",
			"continuation": "http",
			"models": [
				{"id": "inherits"},
				{"id": "overrides", "continuation": "off"}
			]
		}}
	}`)})
	require.NoError(t, err)

	provider, ok := cfg.Providers.Get("acme")
	require.True(t, ok)
	require.Equal(t, ContinuationHTTP, provider.Continuation)
	require.Equal(t, Continuation(""), provider.Models[0].Continuation)
	require.Equal(t, ContinuationOff, provider.Models[1].Continuation)
}

func TestLoadFromBytesReadsPromptCacheTTLOnBothLevels(t *testing.T) {
	t.Parallel()

	cfg, err := loadFromBytes([][]byte{[]byte(`{
		"providers": {"acme": {
			"type": "anthropic",
			"prompt_cache_ttl": "1h",
			"models": [
				{"id": "inherits"},
				{"id": "overrides", "prompt_cache_ttl": "5m"}
			]
		}}
	}`)})
	require.NoError(t, err)

	provider, ok := cfg.Providers.Get("acme")
	require.True(t, ok)
	require.Equal(t, PromptCacheTTL1h, provider.PromptCacheTTL)
	require.Equal(t, PromptCacheTTL(""), provider.Models[0].PromptCacheTTL)
	require.Equal(t, PromptCacheTTL5m, provider.Models[1].PromptCacheTTL)
}

func TestSpeedVariants(t *testing.T) {
	t.Parallel()

	cfg, err := loadFromBytes([][]byte{[]byte(`{"providers":{"acme":{
		"speed":"flex", "models":[{"id":"m", "speed":"standard", "variants":{
			"quick":{"speed":"fast"}, "reset":{"speed":"auto"}, "deep":{"reasoning_effort":"high"}
		}}]
	}}}`)})
	require.NoError(t, err)
	require.NoError(t, cfg.ValidateProviders())
	provider, ok := cfg.Providers.Get("acme")
	require.True(t, ok)
	require.Equal(t, SpeedFlex, provider.Speed)
	model := provider.Models[0]
	quick := model.Variants["quick"]
	require.NotSame(t, quick.Speed, quick.clone().Speed)
	fast, _ := model.WithVariants(VariantStack{"quick", "deep"})
	require.Equal(t, SpeedFast, fast.Speed)
	stack := VariantStack{"quick", "reset"}
	reset, _ := model.WithVariants(stack)
	require.Equal(t, SpeedAuto, reset.Speed)
	require.Equal(t, SpeedStandard, model.Speed)
	require.Equal(t, []VariantSetting{{Key: VariantKeySpeed, Value: "fast", OverriddenBy: "reset"}}, model.ExplainVariants(stack)[0].Settings)
}

func TestValidateProvidersRejectsUnknownSettings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		payload string
		message string
	}{
		{
			name:    "provider speed",
			payload: `{"providers":{"acme":{"speed":"priority"}}}`,
			message: `provider "acme": speed "priority"`,
		},
		{
			name:    "model speed",
			payload: `{"providers":{"acme":{"models":[{"id":"m","speed":"quick"}]}}}`,
			message: `provider "acme" model "m": speed "quick"`,
		},
		{
			name:    "provider continuation",
			payload: `{"providers": {"acme": {"type": "azure", "continuation": "websockets"}}}`,
			message: `provider "acme": continuation "websockets" must be http, websocket or off`,
		},
		{
			name:    "provider prompt_cache_ttl",
			payload: `{"providers": {"acme": {"type": "openai", "prompt_cache_ttl": "1H"}}}`,
			message: `provider "acme": prompt_cache_ttl "1H" must be 5m or 1h`,
		},
		{
			name:    "model continuation",
			payload: `{"providers": {"acme": {"models": [{"id": "m", "continuation": "stored"}]}}}`,
			message: `provider "acme" model "m": continuation "stored" must be http, websocket or off`,
		},
		{
			name:    "model prompt_cache_ttl",
			payload: `{"providers": {"acme": {"models": [{"id": "m", "prompt_cache_ttl": "2h"}]}}}`,
			message: `provider "acme" model "m": prompt_cache_ttl "2h" must be 5m or 1h`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := loadFromBytes([][]byte{[]byte(tt.payload)})
			require.NoError(t, err)
			require.ErrorContains(t, cfg.ValidateProviders(), tt.message)
		})
	}
}

func TestValidateProvidersAcceptsEverySetting(t *testing.T) {
	t.Parallel()

	cfg, err := loadFromBytes([][]byte{[]byte(`{
		"providers": {"acme": {
			"type": "anthropic",
			"continuation": "websocket",
			"prompt_cache_ttl": "1h",
			"models": [
				{"id": "unset"},
				{"id": "off", "continuation": "off", "prompt_cache_ttl": "5m"},
				{"id": "http", "continuation": "http"}
			]
		}}
	}`)})
	require.NoError(t, err)
	require.NoError(t, cfg.ValidateProviders())
}

func TestProviderModelJSON_RejectsRenamedKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		payload string
		message string
	}{
		{"audio", `{"id":"m","supports_audio":false}`, "supports_attachments"},
		{"video", `{"id":"m","supports_video":true}`, "supports_attachments"},
		{"max tokens", `{"id":"m","default_max_tokens":8192}`, "default_max_tokens was renamed to max_tokens"},
		{"reasoning effort", `{"id":"m","default_reasoning_effort":"high"}`, "default_reasoning_effort was renamed to reasoning_effort"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var m ProviderModel
			err := json.Unmarshal([]byte(tt.payload), &m)
			require.ErrorContains(t, err, tt.message)
			require.ErrorContains(t, err, `"m"`)
		})
	}
}

func TestProviderModelJSON_RenamedKeysFailTheWholeConfigLoad(t *testing.T) {
	t.Parallel()

	_, err := loadFromBytes([][]byte{[]byte(`{
		"providers": {"acme": {"models": [{"id": "m", "default_max_tokens": 8192}]}}
	}`)})
	require.ErrorContains(t, err, "default_max_tokens was renamed to max_tokens")
}

func TestProviderModelJSON_ReadsRenamedKeys(t *testing.T) {
	t.Parallel()

	var m ProviderModel
	require.NoError(t, json.Unmarshal([]byte(`{"id":"m","max_tokens":4096,"reasoning_effort":"low"}`), &m))
	require.Equal(t, int64(4096), m.DefaultMaxTokens)
	require.Equal(t, "low", m.DefaultReasoningEffort)
}

func TestProviderModelJSON_MissingKeysKeepExistingValues(t *testing.T) {
	t.Parallel()

	m := ProviderModel{Model: catwalk.Model{DefaultMaxTokens: 100, DefaultReasoningEffort: "low"}}
	require.NoError(t, json.Unmarshal([]byte(`{"id":"m"}`), &m))
	require.Equal(t, int64(100), m.DefaultMaxTokens)
	require.Equal(t, "low", m.DefaultReasoningEffort)
}
