package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/stretchr/testify/require"
)

// TestRetryAfterUnauthorizedWithNoRefreshMechanismIsANoOp pins the
// switch's default case: a provider with neither an OAuth token, an
// AWS refresh command, nor a resolvable API key template has nothing
// to retry with, so the 401 stands.
func TestRetryAfterUnauthorizedWithNoRefreshMechanismIsANoOp(t *testing.T) {
	t.Parallel()

	coord := newGateTestCoordinator(t, false)
	err := coord.retryAfterUnauthorized(t.Context(), config.ProviderConfig{ID: "mock"})
	require.NoError(t, err)
}

// TestRetryAfterUnauthorizedRoutesAWSProvidersToSSORefresh pins that
// the AWS branch of the switch is chosen purely from AWSAuthRefresh
// being set, and that it delegates to refreshAWSCredentials (whose own
// no-notify guard makes this deterministic and offline).
func TestRetryAfterUnauthorizedRoutesAWSProvidersToSSORefresh(t *testing.T) {
	t.Parallel()

	coord := newGateTestCoordinator(t, false)
	coord.notify = nil // refreshAWSCredentials fails fast without a notifier.

	err := coord.retryAfterUnauthorized(t.Context(), config.ProviderConfig{
		ID:             "mock",
		AWSAuthRefresh: "aws sso login",
	})
	require.ErrorIs(t, err, errNoInteractiveAuth)
}

func mockWithKeyTemplate(t *testing.T, coord *coordinator, template string) config.ProviderConfig {
	t.Helper()
	providers := coord.cfg.Config().Providers
	provider, ok := providers.Get("mock")
	require.True(t, ok)
	provider.APIKey = template
	provider.APIKeyTemplate = template
	providers.Set(provider.ID, provider)
	return provider
}

// TestRetryAfterUnauthorizedRoutesTemplatedKeysToReresolution pins
// that the API-key-template branch is chosen purely from the template
// containing a "$", and that a resolution failure propagates.
//
// Uses newTrustedGateTestCoordinator (no t.Parallel: it sets
// ANGELA_GLOBAL_CONFIG via t.Setenv) so the "mock" provider's api_key
// resolves through the full shell resolver rather than the env-only
// fallback an untrusted project config would get -- only the former can
// fail on a lone "$". See dataFieldTrust.
func TestRetryAfterUnauthorizedRoutesTemplatedKeysToReresolution(t *testing.T) {
	coord := newTrustedGateTestCoordinator(t, false)
	err := coord.retryAfterUnauthorized(t.Context(), mockWithKeyTemplate(t, coord, "$"))
	require.ErrorContains(t, err, "invalid value format")
}

// TestRetryAfterUnauthorizedPropagatesNonRevokedOAuthErrors pins that
// an OAuth refresh failure which is not a revoked-refresh-token error
// is returned as-is, without opening the interactive re-auth dialog.
func TestRetryAfterUnauthorizedPropagatesNonRevokedOAuthErrors(t *testing.T) {
	t.Parallel()

	coord := newGateTestCoordinator(t, false)
	err := coord.retryAfterUnauthorized(t.Context(), config.ProviderConfig{
		ID:         "a-provider-with-no-config-entry",
		OAuthToken: &oauth.Token{},
	})
	require.ErrorContains(t, err, "not found")
}

// TestRefreshOAuth2TokenReturnsErrorForUnknownProvider pins that a
// provider missing from config surfaces the underlying store error
// rather than attempting a network exchange.
func TestRefreshOAuth2TokenReturnsErrorForUnknownProvider(t *testing.T) {
	t.Parallel()

	coord := newGateTestCoordinator(t, false)
	err := coord.refreshOAuth2Token(t.Context(), config.ProviderConfig{ID: "not-configured-provider"})
	require.ErrorContains(t, err, "not found")
}

func TestAuthRefreshSharesOneOpaqueKeyBetweenSessions(t *testing.T) {
	coord := newTrustedGateTestCoordinator(t, false)
	marker := filepath.Join(t.TempDir(), "expansions")
	t.Setenv("TEST_REFRESH_MARKER", marker)
	const literal = "fresh-$TEST_OTHER-$(printf expanded)"
	t.Setenv("TEST_OTHER", "should-not-expand")
	t.Setenv("TEST_REFRESH_KEY", literal)
	provider := mockWithKeyTemplate(t, coord, `$(printf x >> "$TEST_REFRESH_MARKER"; printf %s "$TEST_REFRESH_KEY")`)
	active := instantiate(t, coord, config.AgentCoder)
	var got string
	stubProviderTransport(t, func(req *http.Request) *http.Response {
		got = req.Header.Get("Authorization")
		return providerJSON(chatCompletion)
	})
	makeRetry := func(session string) (func() error, func(string)) {
		retry := new(atomic.Pointer[fantasy.LanguageModel])
		agent := resolvedAgent{RebuildModel: coord.models().rebuilder(active, false)}
		refresh := authRefreshRebuilding(session, agent, coord.makeAuthRefreshCallback(provider), retry)
		return func() error {
				return refresh(t.Context(), &fantasy.ProviderError{StatusCode: http.StatusUnauthorized})
			}, func(want string) {
				t.Helper()
				require.NotNil(t, retry.Load())
				got = ""
				_, err := (*retry.Load()).Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
				require.NoError(t, err)
				require.Equal(t, "Bearer "+want, got)
			}
	}
	first, checkFirst := makeRetry("first")
	second, checkSecond := makeRetry("second")
	late, checkLate := makeRetry("late")
	refreshPeers := func(want string) {
		t.Helper()
		results := make(chan error, 2)
		go func() { results <- first() }()
		go func() { results <- second() }()
		firstErr, secondErr := <-results, <-results
		require.NoError(t, firstErr)
		require.NoError(t, secondErr)
		checkFirst(want)
		checkSecond(want)
	}
	refreshPeers(literal)
	t.Setenv("TEST_REFRESH_KEY", "another-key")
	refreshPeers("another-key")
	t.Setenv("TEST_REFRESH_KEY", "too-late")
	require.NoError(t, late())
	checkLate(literal)
	require.NoError(t, late())
	checkLate("another-key")
	calls, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "xx", string(calls))
	stored, ok := coord.cfg.Config().Providers.Get(provider.ID)
	require.True(t, ok)
	require.Equal(t, provider, stored, "a literal credential must not replace a template in config")
}

func TestAuthRefreshRebuildsLoadedCustomProviderTwice(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "true")
	t.Setenv("TEST_GATEWAY_KEY", "initial")
	project := t.TempDir()
	const local = `{"providers":{"gateway":{"type":"openai","base_url":"https://relay.invalid/v1",
		"api_key":"$TEST_GATEWAY_KEY","models":[{"id":"m"}]}}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := config.Load(project, t.TempDir(), false)
	require.NoError(t, err)
	coord := &coordinator{cfg: store}
	provider, ok := store.Config().Providers.Get("gateway")
	require.True(t, ok)
	require.Equal(t, "$TEST_GATEWAY_KEY", provider.APIKeyTemplate)
	active := config.ActiveAgent{Model: config.SelectedModel{Provider: provider.ID, Model: "m"}}
	factory := coord.models()
	model, err := factory.buildModel(t.Context(), active, false)
	require.NoError(t, err)
	var retry atomic.Pointer[fantasy.LanguageModel]
	retry.Store(&model.Model)
	agent := resolvedAgent{Model: model, RebuildModel: factory.rebuilder(active, false)}
	refresh := authRefreshRebuilding("session", agent, coord.makeAuthRefreshCallback(provider), &retry)
	require.NotNil(t, refresh)
	var got string
	stubProviderTransport(t, func(req *http.Request) *http.Response {
		got = req.Header.Get("Authorization")
		return providerJSON(chatCompletion)
	})
	unauthorized := &fantasy.ProviderError{StatusCode: http.StatusUnauthorized}
	for _, key := range []string{"initial", "first-$TEST_GATEWAY_KEY", "second-$(printf literal)"} {
		if key != "initial" {
			t.Setenv("TEST_GATEWAY_KEY", key)
			require.NoError(t, refresh(t.Context(), unauthorized))
		}
		_, err := (*retry.Load()).Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
		require.NoError(t, err)
		require.Equal(t, "Bearer "+key, got)
	}
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.ErrorIs(t, refresh(t.Context(), unauthorized), errProviderChanged)
}

func TestAuthRefreshRejectsChangedSourceAfterPeerRefresh(t *testing.T) {
	t.Setenv("TEST_REFRESH_KEY", "fresh")
	coord := newGateTestCoordinator(t, false)
	provider := mockWithKeyTemplate(t, coord, "$TEST_REFRESH_KEY")
	providers := coord.cfg.Config().Providers
	for _, change := range []func(*config.ProviderConfig){
		func(p *config.ProviderConfig) { p.Disable = true },
		func(p *config.ProviderConfig) { p.Type = "google" },
		func(p *config.ProviderConfig) { p.BaseURL = "https://other.invalid" },
		func(p *config.ProviderConfig) { p.APIKey = "replacement" },
		func(p *config.ProviderConfig) { p.APIKeyTemplate = "$OTHER" },
		func(p *config.ProviderConfig) { p.ExtraHeaders = map[string]string{"Authorization": "Custom"} },
		func(p *config.ProviderConfig) { p.OAuthToken = &oauth.Token{} },
		func(p *config.ProviderConfig) { p.AWSAuthRefresh = "other" },
	} {
		providers.Set(provider.ID, provider)
		first := coord.makeAuthRefreshCallback(provider)
		second := coord.makeAuthRefreshCallback(provider)
		require.NoError(t, first(t.Context(), nil))
		changed := provider
		change(&changed)
		providers.Set(provider.ID, changed)
		require.ErrorIs(t, second(t.Context(), nil), errProviderChanged)
		stored, ok := providers.Get(provider.ID)
		require.True(t, ok)
		require.Equal(t, changed, stored)
	}
}

// TestRefreshApiKeyTemplateReturnsResolveError pins that a malformed
// template fails instead of silently storing an empty key.
//
// Uses newTrustedGateTestCoordinator (no t.Parallel: it sets
// ANGELA_GLOBAL_CONFIG via t.Setenv) so the "mock" provider's api_key
// resolves through the full shell resolver rather than the env-only
// fallback an untrusted project config would get -- only the former can
// fail on a lone "$". See dataFieldTrust.
func TestRefreshApiKeyTemplateReturnsResolveError(t *testing.T) {
	coord := newTrustedGateTestCoordinator(t, false)
	err := coord.refreshApiKeyTemplate(t.Context(), mockWithKeyTemplate(t, coord, "$"))
	require.ErrorContains(t, err, "invalid value format")
}

func TestAuthRefreshCallbackDoesNotRestoreProviderAfterReload(t *testing.T) {
	coord := newGateTestCoordinator(t, false)
	provider := mockWithKeyTemplate(t, coord, "$TEST_REFRESH_KEY")
	old := coord.cfg.Config()
	refresh := coord.makeAuthRefreshCallback(provider)
	require.NotNil(t, refresh)

	t.Setenv("TEST_REFRESH_KEY", "replacement-key")
	const replacement = `{
		"options":{"disable_default_providers":true,"disable_provider_auto_update":true},
		"providers":{"mock":{"type":"openai","base_url":"https://new.example.test/v1",
			"api_key":"$TEST_REFRESH_KEY","models":[{"id":"mock-model"}]}}
	}`
	path := filepath.Join(coord.cfg.WorkingDir(), "angela.json")
	require.NoError(t, os.WriteFile(path, []byte(replacement), 0o600))
	require.NoError(t, coord.cfg.ReloadFromDisk(t.Context()))
	current := mockWithKeyTemplate(t, coord, provider.APIKeyTemplate)
	require.NotEqual(t, provider.BaseURL, current.BaseURL)
	_, err := resolveProviderKey(coord.cfg, old, provider)
	require.ErrorIs(t, err, errProviderChanged)
	require.ErrorIs(t, refresh(t.Context(), nil), errProviderChanged)
	stored, ok := coord.cfg.Config().Providers.Get(provider.ID)
	require.True(t, ok)
	require.Equal(t, current, stored)

	coord.cfg.Config().Providers.Del(provider.ID)
	require.ErrorIs(t, refresh(t.Context(), nil), errProviderChanged)
	_, ok = coord.cfg.Config().Providers.Get(provider.ID)
	require.False(t, ok)
}

// TestWaitForInteractiveReauthSucceedsWhenAlreadySignaled pins the
// generation-based rendezvous: a signal recorded before the wait
// starts still counts, so waitForInteractiveReauth returns
// immediately rather than blocking for a signal that already
// happened.
func TestWaitForInteractiveReauthSucceedsWhenAlreadySignaled(t *testing.T) {
	t.Parallel()

	coord := newGateTestCoordinator(t, false)
	since := coord.cfg.AuthGeneration("mock")
	coord.cfg.SignalAuthComplete("mock")

	err := coord.waitForInteractiveReauth(t.Context(), "mock", since)
	require.NoError(t, err)
}

// TestWaitForInteractiveReauthSurfacesCancellationAfterTheSignal pins
// that once the wait itself resolves, a turn whose own context was
// separately cancelled is reported as cancelled rather than retried
// with UpdateModels never having been reached.
func TestWaitForInteractiveReauthSurfacesCancellationAfterTheSignal(t *testing.T) {
	t.Parallel()

	coord := newGateTestCoordinator(t, false)
	since := coord.cfg.AuthGeneration("mock")
	coord.cfg.SignalAuthComplete("mock")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := coord.waitForInteractiveReauth(ctx, "mock", since)
	require.ErrorIs(t, err, context.Canceled)
}
