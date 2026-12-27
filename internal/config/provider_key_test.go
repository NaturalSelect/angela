package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/csync"
)

type unexpectedProbe struct{ calls int }

func (p *unexpectedProbe) RoundTrip(*http.Request) (*http.Response, error) {
	p.calls++
	return nil, fmt.Errorf("unexpected request")
}

func TestConnectionRejectsUnresolvedOverride(t *testing.T) {
	transport := &unexpectedProbe{}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	resolver := NewShellVariableResolver(envSnapshot{"EMPTY_ENDPOINT": ""})
	for _, typ := range []catwalk.Type{catwalk.TypeOpenAI, catwalk.TypeOpenAICompat, catwalk.TypeOpenRouter, catwalk.TypeGoogle, catwalk.TypeAnthropic} {
		for _, template := range []string{"$EMPTY_ENDPOINT", "${EMPTY_ENDPOINT:?required}", "$(false)"} {
			p := ProviderConfig{ID: "test", Type: typ, BaseURL: template, APIKey: "fixture"}
			require.ErrorContains(t, p.TestConnection(resolver), "base_url")
		}
	}
	require.Zero(t, transport.calls)
}

func TestGlobalProviderDestinationRejectsHostlessURL(t *testing.T) {
	t.Parallel()
	cfg := Config{providerEnv: envSnapshot{"EMPTY_ENDPOINT": ""}}
	p := catwalk.Provider{ID: "example", Type: catwalk.TypeOpenAICompat}
	for _, value := range []string{"$EMPTY_ENDPOINT/v1", "https://", "not a URL"} {
		destination, err := cfg.GlobalProviderDestination(p, value)
		require.ErrorContains(t, err, "base_url")
		require.Nil(t, destination)
	}
}

func TestOpenRouterRejectsUnsupportedEndpointBeforeSave(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	p := catwalk.Provider{ID: catwalk.InferenceProviderOpenRouter, Type: catwalk.TypeOpenRouter}
	providerOnce.Do(func() { providerList = []catwalk.Provider{p} })
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	defaultDest, err := store.Config().GlobalProviderDestination(p, "")
	require.NoError(t, err)
	require.Equal(t, "https://openrouter.ai/api/v1", defaultDest.BaseURL)
	const override = "https://relay.invalid/v1"
	_, err = store.Config().GlobalProviderDestination(p, override)
	require.ErrorContains(t, err, "does not support a custom base_url")
	update := APIKeyUpdate{Key: "fixture", BaseURL: new(override)}
	require.ErrorContains(t, store.SetProviderAPIKey(ScopeGlobal, "openrouter", update), "does not support a custom base_url")
	require.NoFileExists(t, GlobalConfig())
	require.Zero(t, store.AuthGeneration("openrouter"))
}

func TestCloudProvidersRejectLocalEndpointWithImplicitCredentials(t *testing.T) {
	t.Parallel()
	for _, typ := range []catwalk.Type{catwalk.TypeBedrock, catwalk.TypeVertexAI} {
		p := ProviderConfig{ID: "cloud", Type: typ, BaseURL: "https://project.invalid"}
		cfg := Config{providerSetup: map[string]ProviderSetup{p.ID: {LocalEndpoint: true}}}
		err := cfg.bindProviderEndpoint(&p, nil, IdentityResolver(), IdentityResolver())
		require.ErrorContains(t, err, "local base_url")
	}
}

func TestCreateCustomProviderDiscoversAtProbedURL(t *testing.T) {
	for _, suffix := range []string{"/chat/completions", "/responses"} {
		t.Run(suffix, func(t *testing.T) {
			project, workspace := isolateConfigStack(t)
			paths := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths <- r.URL.Path
				if r.URL.Path != "/v1/models" {
					http.NotFound(w, r)
					return
				}
				fmt.Fprint(w, `{"data":[{"id":"discovered"}]}`)
			}))
			defer server.Close()
			t.Setenv("TEST_GATEWAY", server.URL)
			store, err := Load(project, workspace, false)
			require.NoError(t, err)
			template := "$TEST_GATEWAY/v1" + suffix
			p := catwalk.Provider{ID: "gateway", Type: catwalk.TypeOpenAICompat}
			dest, err := store.Config().GlobalProviderDestination(p, template)
			require.NoError(t, err)
			require.NoError(t, dest.TestKey("fixture", IdentityResolver()))
			saved, err := store.CreateCustomProvider(CustomProviderUpdate{
				Name: "Gateway", BaseURL: template, Key: "fixture", Destination: *dest,
			})
			require.NoError(t, err)
			require.Len(t, paths, 2)
			require.Equal(t, "/v1/models", <-paths)
			require.Equal(t, "/v1/models", <-paths)
			require.Equal(t, "discovered", saved.Models[0].ID)
			require.Equal(t, template, store.Config().ProviderSetup("gateway").BaseURL)
		})
	}
}

func TestProviderKeyBindsResolvedCredentialBeforeSaving(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprintf("custom=%t", custom), func(t *testing.T) {
			project, workspace := isolateConfigStack(t)
			t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
			t.Setenv("TEST_PROVIDER_GRANT", "")
			const template = "$TEST_PROVIDER_GRANT"
			const original = `{"env":{"TEST_PROVIDER_GRANT":"first-value"}}`
			const changed = `{"env":{"TEST_PROVIDER_GRANT":"second-value"}}`
			require.NoError(t, os.WriteFile(GlobalConfig(), []byte(original), 0o600))
			requests := make(chan string, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.Header.Get("Authorization")
				fmt.Fprint(w, `{"data":[{"id":"discovered"}]}`)
			}))
			defer server.Close()
			p := catwalk.Provider{ID: "gateway", Type: catwalk.TypeOpenAICompat, APIEndpoint: server.URL, Models: []catwalk.Model{{ID: "manual"}}}
			providerOnce.Do(func() {
				if !custom {
					providerList = []catwalk.Provider{p}
				}
			})
			store, err := Load(project, workspace, false)
			require.NoError(t, err)
			before := store.Config()
			dest, err := before.GlobalProviderDestination(p, server.URL)
			require.NoError(t, err)
			require.NoError(t, dest.TestKey(template, store.Resolver()))
			require.Len(t, requests, 1)
			require.Equal(t, "Bearer first-value", <-requests)
			encoded, err := json.Marshal(dest)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "first-value")
			require.NotContains(t, fmt.Sprintf("%#v", *dest), "first-value")

			save := func() error {
				if custom {
					_, err := store.CreateCustomProvider(CustomProviderUpdate{Name: "Gateway", BaseURL: server.URL, Key: template, Destination: *dest})
					return err
				}
				return store.SetProviderAPIKey(ScopeGlobal, "gateway", APIKeyUpdate{Key: template, Destination: dest})
			}
			// NOTE: Only the staged config sees the change before discovery.
			require.NoError(t, os.WriteFile(GlobalConfig(), []byte(changed), 0o600))
			err = save()
			require.ErrorIs(t, err, ErrProviderVerificationRequired)
			require.NotContains(t, err.Error(), "first-value")
			require.NotContains(t, err.Error(), "second-value")
			require.Empty(t, requests)
			require.Same(t, before, store.Config())
			require.Equal(t, "first-value", os.Getenv("TEST_PROVIDER_GRANT"))
			require.Zero(t, store.AuthGeneration("gateway"))
			body, err := os.ReadFile(GlobalConfig())
			require.NoError(t, err)
			require.Equal(t, changed, string(body))

			require.NoError(t, store.ReloadFromDisk(t.Context()))
			require.NoError(t, dest.TestKey(template, store.Resolver()))
			require.NoError(t, save())
			require.EqualValues(t, 1, store.AuthGeneration("gateway"))
			saved, ok := store.Config().Providers.Get("gateway")
			require.True(t, ok)
			require.Equal(t, template, saved.APIKey)
			body, err = os.ReadFile(GlobalConfig())
			require.NoError(t, err)
			require.Contains(t, string(body), template)
			require.NotContains(t, string(body), "first-value")
			for len(requests) > 0 {
				require.Equal(t, "Bearer second-value", <-requests)
			}
		})
	}
}

func TestProviderKeyUsesExactlyTheProbedExpansion(t *testing.T) {
	t.Parallel()
	const template = "$GRANT"
	const resolved = "opaque-$NOT_ANOTHER_TEMPLATE"
	var calls int
	resolver := NewShellVariableResolver(envSnapshot{}, WithExpander(func(_ context.Context, value string, _ []string) (string, error) {
		calls++
		require.Equal(t, template, value)
		return resolved, nil
	}))
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	dest := ProviderDestination{ID: "gateway", Type: catwalk.TypeOpenAICompat, BaseURL: server.URL}
	err := dest.TestKey(template, resolver)
	require.Error(t, err)
	require.NotContains(t, err.Error(), resolved)
	require.Equal(t, 1, calls)
	require.Len(t, requests, 1)
	require.Equal(t, "Bearer "+resolved, <-requests)

	change := providerKeyChange{id: dest.ID, APIKeyUpdate: APIKeyUpdate{Key: template, Destination: &dest}}
	pc := ProviderConfig{ID: dest.ID, Type: dest.Type, BaseURL: dest.BaseURL, APIKey: template}
	change.bindKeyResolver(nil, resolver, IdentityResolver())
	require.NoError(t, change.checkProvider(pc))
	grant, err := change.resolveAPIKey(&pc, IdentityResolver())
	require.NoError(t, err)
	require.Equal(t, resolved, grant)
	require.NoError(t, change.checkProvider(pc))
	require.Equal(t, 2, calls, "discovery must reuse the checked key")
	change.bindKeyResolver(nil, NewShellVariableResolver(envSnapshot{"GRANT": "replacement"}), IdentityResolver())
	require.ErrorIs(t, change.checkProvider(pc), ErrProviderVerificationRequired)

	// NOTE: Failed expansion cannot authorize a later save.
	require.ErrorIs(t, dest.TestKey(template, NewShellVariableResolver(envSnapshot{})), ErrProviderVerificationRequired)
	change.bindKeyResolver(nil, resolver, IdentityResolver())
	require.ErrorIs(t, change.checkProvider(pc), ErrProviderVerificationRequired)
	require.Empty(t, requests)
}

func TestProviderKeyScopesExpansionToSubmittedField(t *testing.T) {
	t.Parallel()
	const template = "$GRANT"
	requests := make(chan http.Header, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Clone()
		fmt.Fprint(w, `{"data":[{"id":"discovered"}]}`)
	}))
	defer server.Close()
	dest := ProviderDestination{ID: "gateway", Type: catwalk.TypeOpenAICompat, BaseURL: server.URL}
	require.NoError(t, dest.TestKey(template, NewShellVariableResolver(envSnapshot{"GRANT": "checked"})))
	require.Len(t, requests, 1)
	require.Equal(t, "Bearer checked", (<-requests).Get("Authorization"))

	change := providerKeyChange{id: dest.ID, APIKeyUpdate: APIKeyUpdate{Key: template, Destination: &dest}}
	cfg := Config{Options: &Options{}, Providers: csync.NewMap[string, ProviderConfig]()}
	cfg.Providers.Set(dest.ID, ProviderConfig{
		BaseURL: server.URL, APIKey: template, ExtraHeaders: map[string]string{"X-Local": template},
	})
	cfg.Providers.Set("other", ProviderConfig{
		BaseURL: server.URL, APIKey: template, ExtraHeaders: map[string]string{"X-Other": template},
		Models: []ProviderModel{{Model: catwalk.Model{ID: "manual"}}},
	})
	trust := &dataFieldTrust{providers: map[string]map[string]bool{dest.ID: {"extra_headers": true}}}
	env := envSnapshot{"GRANT": "local"}
	var calls int
	resolver := NewShellVariableResolver(env, WithExpander(func(_ context.Context, value string, _ []string) (string, error) {
		if value != template {
			return value, nil
		}
		calls++
		if calls == 1 {
			return "checked", nil
		}
		return "independent", nil
	}))
	require.NoError(t, cfg.configureProviders(t.Context(), &ConfigStore{}, env, resolver, nil, withDataTrust(trust), withProviderKeyChange(&change)))
	require.NoError(t, change.checkActive(&cfg))
	require.Len(t, requests, 1)
	headers := <-requests
	require.Equal(t, "Bearer checked", headers.Get("Authorization"))
	require.Equal(t, "local", headers.Get("X-Local"))
	other, ok := cfg.Providers.Get("other")
	require.True(t, ok)
	require.Equal(t, "independent", other.ExtraHeaders["X-Other"])
	require.Equal(t, 3, calls, "one expansion per trusted key or header")
}

func TestCreateCustomProviderRejectsNewCollision(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	update := CustomProviderUpdate{
		Name: "Local", BaseURL: "https://verified.invalid", ModelID: "manual",
		Destination: ProviderDestination{ID: "local", Type: catwalk.TypeOpenAICompat, BaseURL: "https://verified.invalid"},
	}
	original := `{"providers":{"local":{"base_url":"https://other.invalid","models":[{"id":"other"}]}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(original), 0o600))
	_, err = store.CreateCustomProvider(update)
	require.ErrorContains(t, err, "already exists")
	got, err := os.ReadFile(GlobalConfig())
	require.NoError(t, err)
	require.Equal(t, original, string(got))
}

func TestGlobalKeyRejectsChangedSetupBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name, layer, contents, want string
	}{
		{"new project endpoint", "project", `{"providers":{"copilot":{"base_url":"https://project.invalid"}}}`, "project or workspace"},
		{"new workspace endpoint", "workspace", `{"providers":{"copilot":{"BASE_URL":"https://workspace.invalid"}}}`, "project or workspace"},
		{"shadowed key", "project", `{"providers":{"copilot":{"api_key":"$UNSET_PROJECT_KEY"}}}`, "project or workspace"},
		{"empty key", "workspace", `{"providers":{"copilot":{"API_KEY":""}}}`, "project or workspace"},
		{"global endpoint", "global", `{"providers":{"copilot":{"base_url":"https://changed.invalid"}}}`, "endpoint"},
		{"global environment", "global", `{"env":{"REVIEW_ENDPOINT":"https://changed.invalid"},"providers":{"copilot":{"base_url":"$REVIEW_ENDPOINT"}}}`, "endpoint"},
		{"disabled provider", "project", `{"providers":{"copilot":{"disable":true}}}`, "submitted key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, workspace := isolateCopilotStack(t)
			store, err := Load(project, workspace, false)
			require.NoError(t, err)
			before := store.Config()
			destination, err := before.GlobalProviderDestination(store.KnownProviders()[0], "")
			require.NoError(t, err)
			path := map[string]string{
				"project":   filepath.Join(project, "angela.json"),
				"workspace": filepath.Join(workspace, "angela.json"),
				"global":    GlobalConfig(),
			}[tc.layer]
			require.NoError(t, os.WriteFile(path, []byte(tc.contents), 0o600))
			err = store.SetProviderAPIKey(ScopeGlobal, "copilot", APIKeyUpdate{Key: "fixture", Destination: destination})
			require.ErrorContains(t, err, tc.want)
			require.Same(t, before, store.Config())
			require.Zero(t, store.AuthGeneration("copilot"))
			if tc.layer != "global" {
				require.NoFileExists(t, GlobalConfig())
			}
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.contents, string(got))
		})
	}
}

func TestProviderKeyChecksForConcurrentEditsAfterDiscovery(t *testing.T) {
	for _, layer := range []string{"shared", "private", "project", "workspace"} {
		t.Run(layer, func(t *testing.T) {
			project, workspace := isolateConfigStack(t)
			require.NoError(t, os.WriteFile(GlobalConfig(), []byte(`{}`), 0o600))
			store, err := Load(project, workspace, false)
			require.NoError(t, err)
			before := store.Config()
			peer := &ConfigStore{globalDataPath: GlobalConfig()}
			peerResult := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if layer == "shared" {
					peerResult <- peer.SetConfigField(ScopeGlobal, "options.debug", true)
				} else {
					path := map[string]string{
						"private":   GlobalPrivateConfig(),
						"project":   filepath.Join(project, "angela.json"),
						"workspace": filepath.Join(workspace, "angela.json"),
					}[layer]
					peerResult <- os.WriteFile(path, []byte(`{"providers":{"custom":{"base_url":"https://changed.invalid"}}}`), 0o600)
				}
				fmt.Fprint(w, `{"data":[{"id":"discovered"}]}`)
			}))
			defer server.Close()
			update := APIKeyUpdate{Key: "fixture", BaseURL: &server.URL}
			err = store.SetProviderAPIKey(ScopeGlobal, "custom", update)
			require.ErrorContains(t, err, "changed during verification")
			require.NoError(t, <-peerResult)
			require.Same(t, before, store.Config())
			require.Zero(t, store.AuthGeneration("custom"))
			got, err := os.ReadFile(GlobalConfig())
			require.NoError(t, err)
			if layer == "shared" {
				require.JSONEq(t, `{"options":{"debug":true}}`, string(got))
			} else {
				require.JSONEq(t, `{}`, string(got))
			}
		})
	}
}

func TestProviderKeyRollsBackPartialSave(t *testing.T) {
	for _, original := range []string{"", `{}`, `{"providers":{"copilot":{"base_url":"https://old.invalid"}}}`} {
		t.Run(fmt.Sprintf("original-%d", len(original)), func(t *testing.T) {
			project, workspace := isolateCopilotStack(t)
			if original != "" {
				require.NoError(t, os.WriteFile(GlobalConfig(), []byte(original), 0o600))
			}
			store, err := Load(project, workspace, false)
			require.NoError(t, err)
			before := store.Config().ProviderSetup("copilot")
			update := APIKeyUpdate{Key: "fixture", BaseURL: new("https://new.invalid")}
			change := providerKeyChange{scope: ScopeGlobal, id: "copilot", APIKeyUpdate: update}
			_, err = store.saveProviderKey(change, func(files scopeEdits) error {
				// NOTE: Force the second atomic replacement to fail after validation.
				files[1].path = filepath.Join(t.TempDir(), "missing", ".angela.json")
				files[1].updated = []byte(`{"options":{"debug":true}}`)
				return files.set(map[string]any{"providers.copilot.base_url": *update.BaseURL, "providers.copilot.api_key": update.Key})
			})
			require.ErrorContains(t, err, "not attempted")
			require.ErrorContains(t, err, GlobalConfig())
			require.Zero(t, store.AuthGeneration("copilot"))
			require.Equal(t, before, store.Config().ProviderSetup("copilot"))
			require.False(t, store.ConfigStaleness().Dirty)
			if original == "" {
				require.NoFileExists(t, GlobalConfig())
			} else {
				got, err := os.ReadFile(GlobalConfig())
				require.NoError(t, err)
				require.Equal(t, original, string(got))
			}
		})
	}
}

func TestGlobalKeyRequiresEffectiveCredential(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("EMPTY_CUSTOM_KEY", "")
	original := `{"providers":{"custom":{"base_url":"https://custom.invalid","models":[{"id":"manual"}]}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(original), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.ErrorContains(t, store.SetProviderAPIKey(ScopeGlobal, "custom", "$EMPTY_CUSTOM_KEY"), "submitted key")
	require.Zero(t, store.AuthGeneration("custom"))
	got, err := os.ReadFile(GlobalConfig())
	require.NoError(t, err)
	require.Equal(t, original, string(got))
}

func TestGlobalKeyCannotClearSystemEndpoint(t *testing.T) {
	t.Parallel()
	if systemConfigPath == "" {
		t.Skip("no system config on this platform")
	}
	layers := [][]byte{[]byte(`{"providers":{"openai":{"base_url":"https://system.invalid"}}}`)}
	cfg, err := loadFromBytes(layers)
	require.NoError(t, err)
	_, err = ConfigStack{}.applyGlobalOnly(cfg, []string{systemConfigPath}, layers)
	require.NoError(t, err)
	change := providerKeyChange{scope: ScopeGlobal, id: "openai", APIKeyUpdate: APIKeyUpdate{BaseURL: new("")}}
	require.ErrorContains(t, change.checkSetup(cfg), "system base_url")
}

func TestGlobalKeyUsesTrustedEnvironmentAcrossReloads(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	t.Setenv("REVIEW_SOURCE", "https://trusted.example.test")
	t.Setenv("REVIEW_ENDPOINT", "")
	global := `{"env":{"REVIEW_ENDPOINT":"$REVIEW_SOURCE/v1"},"providers":{"copilot":{"base_url":"$REVIEW_ENDPOINT"}}}`
	local := `{"env":{"REVIEW_SOURCE":"https://other.invalid","REVIEW_ENDPOINT":"https://project.invalid"}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	path := filepath.Join(project, "angela.json")
	require.NoError(t, os.WriteFile(path, []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.Equal(t, "https://project.invalid", os.Getenv("REVIEW_ENDPOINT"))
	provider := store.KnownProviders()[0]
	destination, err := store.Config().GlobalProviderDestination(provider, "$REVIEW_ENDPOINT")
	require.NoError(t, err)
	require.Equal(t, "https://trusted.example.test/v1", destination.BaseURL)
	update := APIKeyUpdate{Key: "fixture", Destination: destination}
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", update))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	pc, ok := store.Config().Providers.Get("copilot")
	require.True(t, ok)
	require.Equal(t, destination.BaseURL, pc.BaseURL)
	require.Equal(t, "$REVIEW_ENDPOINT", store.Config().ProviderSetup("copilot").BaseURL)
	require.NoError(t, os.WriteFile(path, []byte(`{"providers":{"copilot":{"base_url":"https://project.invalid"}}}`), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	_, ok = store.Config().Providers.Get("copilot")
	require.False(t, ok)
}
