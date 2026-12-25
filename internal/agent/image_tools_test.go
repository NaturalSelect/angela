package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/imagegen"
	"github.com/NaturalSelect/angela/internal/images"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// fakeImageStore is a minimal images.Service: the gating tests below
// only need a non-nil store, never a working one.
type fakeImageStore struct{}

var _ images.Service = fakeImageStore{}

func (fakeImageStore) Create(context.Context, images.CreateParams) (images.Image, error) {
	return images.Image{}, nil
}

func (fakeImageStore) Get(context.Context, string) (images.Image, error) {
	return images.Image{}, images.ErrNotFound
}

func (fakeImageStore) ListBySession(context.Context, string) ([]images.Image, error) {
	return nil, nil
}

// newImageReadyCoordinator builds a coordinator on top of
// newGateTestCoordinator's hermetic config, with every precondition
// the built-in image tools need already satisfied: an "openai"
// provider that imageSelection's zero-config fallback finds by
// default, a fake image store, and a client that has proven
// Kitty-graphics support. Individual tests then flip exactly one
// condition to pin what turns the tools back off.
func newImageReadyCoordinator(t *testing.T) *coordinator {
	t.Helper()

	coord := newGateTestCoordinator(t, true)
	coord.cfg.Config().Providers.Set("openai", config.ProviderConfig{
		ID:     "openai",
		Type:   openai.Name,
		APIKey: "test-key",
	})
	coord.images = fakeImageStore{}
	coord.imageSupport = func() bool { return true }
	return coord
}

// TestBuildToolsImageToolsGating pins every precondition ImageGenerate
// and ImageEdit share: both are registered only when every one of
// depth, interactivity, the images store, a usable image-model
// provider, and either client image support or an explicit
// enable_image_tools=true holds. enable_image_tools=false turns both
// tools off even when everything else holds.
// Flipping any single one must drop both tools, and appending them
// ahead of the allowed_tools/disabled_tools filter (rather than
// special-casing it) must still let that filter exclude them.
func TestBuildToolsImageToolsGating(t *testing.T) {
	type gateCase struct {
		name   string
		depth  int
		mutate func(t *testing.T, coord *coordinator)
		wantOK bool
	}

	cases := []gateCase{
		{
			name:   "all conditions satisfied",
			wantOK: true,
		},
		{
			name: "non-interactive session",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.interactive = false
			},
		},
		{
			name:  "sub-agent depth",
			depth: 1,
		},
		{
			name: "client never reported image support",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.imageSupport = nil
			},
		},
		{
			name: "client image support explicitly false",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.imageSupport = func() bool { return false }
			},
		},
		{
			name: "no image storage service configured",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.images = nil
			},
		},
		{
			name: "disabled via options.enable_image_tools=false",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.cfg.Config().Options.EnableImageTools = new(false)
			},
		},
		{
			name: "disabled via --enable-image-tools=false runtime override",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.cfg.Overrides().EnableImageTools = new(false)
			},
		},
		{
			name: "--enable-image-tools=false override wins over options.enable_image_tools=true",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.cfg.Config().Options.EnableImageTools = new(true)
				coord.cfg.Overrides().EnableImageTools = new(false)
			},
		},
		{
			name: "options.enable_image_tools=true registers tools without client image support",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.imageSupport = nil
				coord.cfg.Config().Options.EnableImageTools = new(true)
			},
			wantOK: true,
		},
		{
			name: "--enable-image-tools override registers tools when client reports no support",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.imageSupport = func() bool { return false }
				coord.cfg.Overrides().EnableImageTools = new(true)
			},
			wantOK: true,
		},
		{
			name: "options.enable_image_tools=true does not bypass the interactive gate",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.interactive = false
				coord.cfg.Config().Options.EnableImageTools = new(true)
			},
		},
		{
			name: "disabled_tools lists ImageGenerate and ImageEdit",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.cfg.Config().Options.DisabledTools = []string{toolnames.ImageGenerate, toolnames.ImageEdit}
				coord.cfg.SetupAgents()
			},
		},
		{
			name: "image agent's provider missing from config",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.cfg.Config().Providers.Del("openai")
			},
		},
		{
			name: "image agent's provider is a non-OpenAI-family type",
			mutate: func(t *testing.T, coord *coordinator) {
				coord.cfg.Config().Providers.Set("claude", config.ProviderConfig{
					ID:     "claude",
					Type:   anthropic.Name,
					APIKey: "test-key",
				})
				coord.cfg.Config().Slots[config.SlotImage] = config.SlotDefinition{
					Provider: "claude",
					Model:    "claude-3-5-sonnet",
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			coord := newImageReadyCoordinator(t)
			if tc.mutate != nil {
				tc.mutate(t, coord)
			}

			// Fetched after mutate, not before: a mutation that calls
			// SetupAgents publishes a brand-new *config.Config, and an
			// agent snapshot taken earlier would still carry the
			// stale, pre-mutation AllowedTools.
			agentCfg, ok := coord.cfg.Config().Agents[config.AgentCoder]
			require.True(t, ok, "coder agent must be configured")

			toolList, err := coord.buildTools(agentCfg, config.ActiveAgent{}, "", tc.depth)
			require.NoError(t, err)

			var names []string
			for _, tool := range toolList {
				names = append(names, tool.Info().Name)
			}

			if tc.wantOK {
				require.Contains(t, names, toolnames.ImageGenerate)
				require.Contains(t, names, toolnames.ImageEdit)
			} else {
				require.NotContains(t, names, toolnames.ImageGenerate,
					"ImageGenerate must be absent")
				require.NotContains(t, names, toolnames.ImageEdit,
					"ImageEdit must be absent")
			}
		})
	}
}

// TestImageToolsAvailableAlwaysReturnsAReason pins the contract that
// imageToolsAvailable's second return value is populated whether or
// not the tools end up available, since buildTools logs it either way.
func TestImageToolsAvailableAlwaysReturnsAReason(t *testing.T) {
	coord := newImageReadyCoordinator(t)
	agentCfg := coord.cfg.Config().Agents[config.AgentCoder]

	ok, reason := coord.imageToolsAvailable(agentCfg, nil, 0)
	require.True(t, ok)
	require.NotEmpty(t, reason)

	coord.interactive = false
	ok, reason = coord.imageToolsAvailable(agentCfg, nil, 0)
	require.False(t, ok)
	require.NotEmpty(t, reason)
}

// TestImageSelectionUsesConfiguredSlot pins that imageSelection reads
// slots.image when the config sets one, rather than always falling
// back to its default "openai"/imagegen.DefaultModel pair. An
// openai-compat provider is used here to also cover that provider
// family alongside the plain "openai" type exercised elsewhere.
func TestImageSelectionUsesConfiguredSlot(t *testing.T) {
	requests := make(chan *http.Request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"eA=="}],"output_format":"png"}`)
	}))
	defer srv.Close()

	coord := newImageReadyCoordinator(t)
	coord.cfg.Config().Providers.Set("gateway", config.ProviderConfig{
		ID:           "gateway",
		Type:         openaicompat.Name,
		APIKey:       "gateway-key",
		BaseURL:      srv.URL + "/gateway/v1/chat/completions/",
		ExtraHeaders: map[string]string{"User-Agent": "gateway-agent"},
	})
	coord.cfg.Config().Slots[config.SlotImage] = config.SlotDefinition{
		Provider: "gateway",
		Model:    "custom-image-model",
	}

	model, providerCfg, err := coord.imageSelection(coord.cfg.Config(), nil)
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "gateway", Model: "custom-image-model"}, model)
	require.Equal(t, "gateway", providerCfg.ID)
	require.Equal(t, openaicompat.Name, string(providerCfg.Type))

	client, err := coord.newImageClient(nil)(t.Context())
	require.NoError(t, err)
	out, err := client.Generate(t.Context(), imagegen.Request{Prompt: "x"})
	require.NoError(t, err)
	require.Equal(t, []byte("x"), out.Data)
	r := <-requests
	require.Equal(t, "/gateway/v1/images/generations", r.URL.Path)
	require.Equal(t, "Bearer gateway-key", r.Header.Get("Authorization"))
	require.Equal(t, "gateway-agent", r.UserAgent())
}

func TestImageSelectionUsesCustomSlot(t *testing.T) {
	t.Parallel()

	coord := newImageReadyCoordinator(t)
	cfg := coord.cfg.Config()
	cfg.Slots[config.SlotImage] = config.SlotDefinition{Provider: "openai", Model: "slot-image"}
	cfg.Providers.Set("gateway", config.ProviderConfig{ID: "gateway", Type: openaicompat.Name, APIKey: "test"})
	agent := cfg.Agents[config.AgentImage]
	cfg.Slots["art"] = config.SlotDefinition{Provider: "gateway", Model: "custom-image"}
	agent.Model = config.ModelSelection{Slot: "art"}
	cfg.Agents[config.AgentImage] = agent

	model, provider, err := coord.imageSelection(cfg, nil)
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "gateway", Model: "custom-image"}, model)
	require.Equal(t, "gateway", provider.ID)
}

func TestImageSelectionTreatsInheritedAsUnset(t *testing.T) {
	coord := newImageReadyCoordinator(t)
	agentCfg := coord.cfg.Config().Agents[config.AgentImage]
	agentCfg.Model = config.ModelSelection{Inherited: true}
	coord.cfg.Config().Agents[config.AgentImage] = agentCfg

	model, providerCfg, err := coord.imageSelection(coord.cfg.Config(), nil)
	require.NoError(t, err)
	require.Equal(t, defaultImageProvider, model.Provider)
	require.Equal(t, imagegen.DefaultModel, model.Model)
	require.Equal(t, defaultImageProvider, providerCfg.ID)
}
