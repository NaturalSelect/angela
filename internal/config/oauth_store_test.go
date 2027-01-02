package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/lock"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/oauth/copilot"
	"github.com/NaturalSelect/angela/internal/shim"
)

func blockOAuthProtection(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("!/.oauth.json\n"), 0o600))
}

func oauthTestStore(dir string) *ConfigStore {
	return &ConfigStore{
		globalDataPath: filepath.Join(dir, "angela.json"),
		config:         &Config{Providers: csync.NewMap[string, ProviderConfig]()},
		knownProviders: []catwalk.Provider{{ID: catwalk.InferenceProviderCopilot, Name: "GitHub Copilot", APIEndpoint: "https://copilot.example.test"}},
	}
}

func TestCopilotDiscoveryRequiresWorkerProtection(t *testing.T) {
	t.Parallel()
	store := oauthTestStore(t.TempDir())
	token := &oauth.Token{AccessToken: "expired", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Hour).Unix()}
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", token))
	provider, ok := store.Config().Providers.Get("copilot")
	require.True(t, ok)
	store.execution = &shim.Supervisor{}
	store.exchangeToken = func(context.Context, string, string) (*oauth.Token, error) {
		t.Fatal("exchange attempted without worker protection")
		return nil, nil
	}
	err := store.refreshCopilotForDiscovery(t.Context(), store.Config(), provider)
	require.ErrorIs(t, err, shim.ErrUnavailable)
}

func TestCopilotLoginStatusChecksInstallationBeforeLogin(t *testing.T) {
	t.Parallel()
	store := oauthTestStore(t.TempDir())
	cfg := store.Config()
	loggedIn, err := store.CopilotLoginStatus()
	require.NoError(t, err)
	require.False(t, loggedIn)
	require.Empty(t, cfg.Providers.Copy())

	cfg.Providers.Set("copilot", ProviderConfig{Disable: true})
	_, err = store.CopilotLoginStatus()
	require.ErrorContains(t, err, "Copilot provider is disabled")
	cfg.Providers.Del("copilot")
	cfg.Options = &Options{DisableDefaultProviders: true}
	cfg.Providers.Set("other", ProviderConfig{})
	_, err = store.CopilotLoginStatus()
	require.ErrorContains(t, err, "Copilot provider is unavailable")
	store.knownProviders = nil
	_, err = store.CopilotLoginStatus()
	require.ErrorContains(t, err, "Copilot provider is unavailable")

	cfg.Providers.Set("copilot", ProviderConfig{BaseURL: "https://project.example.test"})
	_, err = store.CopilotLoginStatus()
	require.ErrorContains(t, err, "no catalog or global base URL")
	cfg.copilotOAuthBaseURL = "https://trusted.example.test"
	loggedIn, err = store.CopilotLoginStatus()
	require.NoError(t, err)
	require.False(t, loggedIn)
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", &oauth.Token{AccessToken: "logged-in"}))
	loggedIn, err = store.CopilotLoginStatus()
	require.NoError(t, err)
	require.True(t, loggedIn)
}

func TestOAuthStore_ProviderLogin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := oauthTestStore(dir)
	store.workspacePath = filepath.Join(t.TempDir(), "angela.json")
	old := store.Config()
	old.Providers.Set("copilot", ProviderConfig{
		ID:             "copilot",
		APIKey:         "static",
		APIKeyTemplate: "$STATIC_KEY",
		ExtraHeaders:   map[string]string{"X-Extra": "custom"},
	})
	const main = `{"providers":{"copilot":{"api_key":"static"}}}`
	require.NoError(t, os.WriteFile(store.globalDataPath, []byte(main), 0o600))
	token := &oauth.Token{AccessToken: "login-access", RefreshToken: "login-refresh", Client: &oauth.OAuthClient{ClientID: "abc"}}
	require.NoError(t, store.SetProviderAPIKey(ScopeWorkspace, "copilot", token))
	require.Equal(t, uint64(1), store.AuthGeneration("copilot"))
	pc, ok := store.Config().Providers.Get("copilot")
	require.True(t, ok)
	require.Equal(t, token, pc.OAuthToken)
	require.Equal(t, token.AccessToken, pc.APIKey)
	require.Empty(t, pc.APIKeyTemplate)
	require.Equal(t, "custom", pc.ExtraHeaders["X-Extra"])
	for key, want := range copilot.Headers() {
		require.Equal(t, want, pc.ExtraHeaders[key])
	}
	previous, _ := old.Providers.Get("copilot")
	require.Equal(t, "static", previous.APIKey)
	require.Nil(t, previous.OAuthToken)
	require.Equal(t, map[string]string{"X-Extra": "custom"}, previous.ExtraHeaders)
	token.AccessToken = "caller-mutated"
	token.Client.ClientID = "changed"
	require.Equal(t, "login-access", pc.OAuthToken.AccessToken)
	require.Equal(t, "abc", pc.OAuthToken.Client.ClientID)

	data, err := os.ReadFile(store.globalDataPath)
	require.NoError(t, err)
	require.Equal(t, main, string(data))
	require.NoFileExists(t, privateConfigPath(store.globalDataPath))
	require.NoFileExists(t, store.workspacePath)
	require.NoFileExists(t, filepath.Join(filepath.Dir(store.workspacePath), ".oauth.json"))
	path := filepath.Join(dir, ".oauth.json")
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, 1, bytes.Count(data, []byte("login-access")))
	require.NotContains(t, string(data), "api_key")
	var decoded map[string]map[string]oauth.Token
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, *pc.OAuthToken, decoded["providers"]["copilot"])
}

func TestOAuthStore_StaticKeyUsesEscapedPath(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	const id = "acme.eu"
	local := filepath.Join(project, "angela.json")
	require.NoError(t, os.WriteFile(local, []byte(`{"providers":{"acme.eu":{"models":[{"id":"test"}]}}}`), 0o600))
	private := GlobalPrivateConfig()
	dir := filepath.Dir(private)
	require.NoError(t, os.WriteFile(private, []byte(`{"providers":{"acme.eu":{"base_url":"https://acme.test","api_key":"old"}}}`), 0o600))
	blockOAuthProtection(t, dir)
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	before := store.Config()
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, id, "replacement"))
	data, err := os.ReadFile(private)
	require.NoError(t, err)
	require.JSONEq(t, `{"providers":{"acme.eu":{"base_url":"https://acme.test","api_key":"replacement"}}}`, string(data))
	require.NoFileExists(t, store.globalDataPath)
	require.NoFileExists(t, filepath.Join(dir, ".oauth.json"))
	pc, _ := store.Config().Providers.Get(id)
	require.Equal(t, "replacement", pc.APIKey)
	previous, _ := before.Providers.Get(id)
	require.Equal(t, "old", previous.APIKey)
	require.Equal(t, uint64(1), store.AuthGeneration(id))

	require.NoError(t, store.SetProviderAPIKey(ScopeWorkspace, id, "workspace"))
	require.ErrorContains(t, store.SetProviderAPIKey(ScopeGlobal, id, "new-global"), "project or workspace")
	require.Equal(t, uint64(2), store.AuthGeneration(id))
	active, ok := store.Config().Providers.Get(id)
	require.True(t, ok)
	require.Equal(t, "workspace", active.APIKey)
	require.NoError(t, store.RemoveConfigField(ScopeWorkspace, "providers.acme\\.eu.api_key"))
	active, ok = store.Config().Providers.Get(id)
	require.True(t, ok)
	require.Equal(t, "replacement", active.APIKey)
}

func TestOAuthStore_MCPBindings(t *testing.T) {
	t.Parallel()
	store := oauthTestStore(t.TempDir())
	const name = `docs.team:*?`
	bindings := []oauth.MCPBinding{
		{ServerURL: "https://one.test", ClientID: "client", CallbackPort: 8000},
		{ServerURL: "https://two.test", ClientID: "client", CallbackPort: 8000},
		{ServerURL: "https://one.test", ClientID: "other", CallbackPort: 8000},
		{ServerURL: "https://one.test", ClientID: "client", CallbackPort: 8001},
	}
	for i, binding := range bindings {
		got, err := store.LoadMCPOAuth(name, binding)
		require.NoError(t, err)
		require.Nil(t, got)
		require.NoError(t, store.SaveMCPOAuth(name, binding, &oauth.Token{AccessToken: fmt.Sprintf("mock-%d", i)}))
	}
	token := &oauth.Token{AccessToken: "replacement", Client: &oauth.OAuthClient{ClientID: "registered", ClientSecret: "mock-secret"}}
	require.NoError(t, store.SaveMCPOAuth(name, bindings[1], token))
	require.NoError(t, store.SaveMCPOAuth("other", bindings[0], token))
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", &oauth.Token{AccessToken: "provider"}))
	blockOAuthProtection(t, filepath.Dir(store.globalDataPath))
	require.NoError(t, store.DeleteMCPOAuth(name, bindings[0]))
	require.NoError(t, store.DeleteMCPOAuth(name, bindings[0]))
	for i, binding := range bindings {
		got, err := store.LoadMCPOAuth(name, binding)
		require.NoError(t, err)
		switch i {
		case 0:
			require.Nil(t, got)
		case 1:
			require.Equal(t, token, got)
		default:
			require.Equal(t, fmt.Sprintf("mock-%d", i), got.AccessToken)
		}
	}
	got, err := store.LoadMCPOAuth("other", bindings[0])
	require.NoError(t, err)
	require.Equal(t, token, got)
	got, err = store.loadTokenFromDisk(ScopeGlobal, "copilot")
	require.NoError(t, err)
	require.Equal(t, "provider", got.AccessToken)
	require.NoFileExists(t, store.globalDataPath)
}

func TestOAuthStore_ConcurrentWriters(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const count = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, count+1)
	for i := range count {
		wg.Go(func() {
			<-start
			binding := oauth.MCPBinding{ServerURL: "https://server.test", CallbackPort: 8000 + i}
			errs <- oauthTestStore(dir).SaveMCPOAuth("shared", binding, &oauth.Token{AccessToken: fmt.Sprint(i)})
		})
	}
	store := oauthTestStore(dir)
	close(start)
	errs <- store.SetProviderAPIKey(ScopeGlobal, "copilot", &oauth.Token{AccessToken: "provider"})
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	for i := range count {
		token, err := store.LoadMCPOAuth("shared", oauth.MCPBinding{ServerURL: "https://server.test", CallbackPort: 8000 + i})
		require.NoError(t, err)
		require.NotNil(t, token)
		require.Equal(t, fmt.Sprint(i), token.AccessToken)
	}
	token, err := store.loadTokenFromDisk(ScopeGlobal, "copilot")
	require.NoError(t, err)
	require.NotNil(t, token)
	require.Equal(t, "provider", token.AccessToken)
}

func TestOAuthStore_FailsClosed(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"broken", "unknown", "null", "invalid token", "directory", "unprotected", "lock"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			store := oauthTestStore(dir)
			path := filepath.Join(dir, ".oauth.json")
			var data string
			switch mode {
			case "broken":
				data = `{"providers":{"copilot":{"access_token":"do-not-log"}}`
			case "unknown":
				data = `{"do-not-log":true}`
			case "null":
				data = `null`
			case "invalid token":
				data = `{"providers":{"other":null}}`
			case "directory":
				require.NoError(t, os.Mkdir(path, 0o700))
			case "unprotected":
				blockOAuthProtection(t, dir)
			case "lock":
				require.NoError(t, os.Mkdir(path+".lock", 0o700))
			}
			if data != "" {
				require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			}
			before := store.Config()
			token := &oauth.Token{AccessToken: "do-not-log"}
			err := store.SetProviderAPIKey(ScopeGlobal, "copilot", token)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "do-not-log")
			require.Same(t, before, store.Config())
			require.Zero(t, store.AuthGeneration("copilot"))
			binding := oauth.MCPBinding{ServerURL: "https://server.test"}
			require.Error(t, store.SaveMCPOAuth("name", binding, token))
			if data != "" {
				require.Error(t, store.DeleteMCPOAuth("name", binding))
				require.Error(t, store.DeleteProviderOAuth("copilot"))
				unchanged, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, data, string(unchanged))
			} else if mode == "directory" {
				require.DirExists(t, path)
			} else {
				require.NoFileExists(t, path)
			}
			require.NoFileExists(t, store.globalDataPath)
		})
	}
}

func TestOAuthStore_ImportCopilot(t *testing.T) {
	home := t.TempDir()
	apps := filepath.Join(home, ".config", "github-copilot")
	t.Setenv("HOME", home)
	t.Setenv("LOCALAPPDATA", filepath.Dir(apps))
	require.NoError(t, os.MkdirAll(apps, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(apps, "apps.json"), []byte(`{"github.com:Iv1.b507a08c87ecfe98":{"oauth_token":"editor-token"}}`), 0o600))
	const mirror = `{"providers":{"copilot":{"api_key":"old","oauth":{"access_token":"old"}}}}`
	const static = `{"providers":{"copilot":{"api_key":"real","oauth":{"access_token":"old"}}}}`
	for _, tc := range []struct {
		name, main, private string
		imported, blocked   bool
	}{
		{"legacy mirror", mirror, "", true, false},
		{"private mirror", "", mirror, true, false},
		{"static key", static, mirror, false, false},
		{"private key", mirror, static, false, false},
		{"mixed case private key", "", `{"Providers":{"copilot":{"API_KEY":"$UNSET_KEY"}}}`, false, false},
		{"guard failure", mirror, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := oauthTestStore(dir)
			files := map[string]string{store.globalDataPath: tc.main, privateConfigPath(store.globalDataPath): tc.private}
			for path, contents := range files {
				if contents != "" {
					require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
				}
			}
			if tc.blocked {
				blockOAuthProtection(t, dir)
			}
			calls := 0
			store.exchangeToken = func(_ context.Context, providerID, refresh string) (*oauth.Token, error) {
				calls++
				require.Equal(t, "copilot", providerID)
				require.Equal(t, "editor-token", refresh)
				require.NoError(t, store.CheckOAuthProtection())
				return &oauth.Token{AccessToken: "imported", RefreshToken: refresh}, nil
			}
			imported, err := store.ImportCopilot(t.Context())
			if tc.blocked {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.imported, imported)
			if tc.imported {
				imported, err = store.ImportCopilot(t.Context())
				require.NoError(t, err)
				require.False(t, imported)
				require.Equal(t, 1, calls)
				require.Equal(t, uint64(1), store.AuthGeneration("copilot"))
				pc, ok := store.Config().Providers.Get("copilot")
				require.True(t, ok)
				require.Equal(t, "imported", pc.APIKey)
			} else {
				require.Zero(t, calls)
				require.NoFileExists(t, filepath.Join(dir, ".oauth.json"))
			}
			if !tc.imported && !tc.blocked {
				loggedIn, err := store.LoginCopilotFromDisk(t.Context())
				require.NoError(t, err)
				require.True(t, loggedIn, "explicit login can override static credentials")
				require.Equal(t, 1, calls)
			}
			for path, contents := range files {
				if contents == "" {
					require.NoFileExists(t, path)
					continue
				}
				actual, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, contents, string(actual))
			}
		})
	}

	for _, tc := range []struct {
		name     string
		err      error
		fallback bool
	}{
		{"revoked", &oauth.TokenExchangeError{StatusCode: 401, Body: "invalid_grant"}, true},
		{"no subscription", copilot.ErrNotAvailable, true},
		{"temporary error", &oauth.TokenExchangeError{StatusCode: 503}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := oauthTestStore(dir)
			called := false
			store.exchangeToken = func(context.Context, string, string) (*oauth.Token, error) {
				called = true
				return nil, tc.err
			}
			imported, err := store.ImportCopilot(t.Context())
			require.True(t, called)
			require.False(t, imported)
			if tc.fallback {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.err)
			}
			require.Zero(t, store.AuthGeneration("copilot"))
			require.NoFileExists(t, filepath.Join(dir, ".oauth.json"))
		})
	}

	t.Run("dismissed during exchange", func(t *testing.T) {
		dir := t.TempDir()
		store := oauthTestStore(dir)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store.exchangeToken = func(exchangeCtx context.Context, _, _ string) (*oauth.Token, error) {
			cancel()
			require.ErrorIs(t, exchangeCtx.Err(), context.Canceled)
			return &oauth.Token{AccessToken: "late"}, nil
		}
		imported, err := store.ImportCopilot(ctx)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, imported)
		require.Zero(t, store.AuthGeneration("copilot"))
		require.Zero(t, store.Config().Providers.Len())
		require.NoFileExists(t, filepath.Join(dir, ".oauth.json"))
	})

	t.Run("store damaged during exchange", func(t *testing.T) {
		dir := t.TempDir()
		store := oauthTestStore(dir)
		store.exchangeToken = func(context.Context, string, string) (*oauth.Token, error) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".oauth.json"), []byte("invalid"), 0o600))
			return &oauth.Token{AccessToken: "new"}, nil
		}
		imported, err := store.ImportCopilot(t.Context())
		require.ErrorContains(t, err, ".oauth.json")
		require.False(t, imported)
		require.Zero(t, store.AuthGeneration("copilot"))
	})
}

func TestCanceledOAuthStoreEditDoesNotCommit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := oauthTestStore(dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := store.editOAuthStore(ctx, func(file *oauthStoreFile) bool {
		file.Providers["copilot"] = &oauth.Token{AccessToken: "fixture"}
		cancel()
		return true
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NoFileExists(t, filepath.Join(dir, ".oauth.json"))
}

func TestOAuthStore_ProviderLockRequired(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := oauthTestStore(dir)
	require.NoError(t, os.Mkdir(store.refreshLockPath("copilot"), 0o700))
	require.Error(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", &oauth.Token{AccessToken: "blocked"}))
	require.Error(t, store.DeleteProviderOAuth("copilot"))
	require.Zero(t, store.AuthGeneration("copilot"))
	require.NoFileExists(t, filepath.Join(dir, ".oauth.json"))
}

func TestOAuthStore_StaleRefreshCannotUndoLogin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stale, peer := oauthTestStore(dir), oauthTestStore(dir)
	old := &oauth.Token{AccessToken: "old", RefreshToken: "account-1", ExpiresAt: time.Now().Add(2 * time.Hour).Unix()}
	fresh := &oauth.Token{AccessToken: "fresh", RefreshToken: "account-2", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, stale.SetProviderAPIKey(ScopeGlobal, "copilot", old))
	require.NoError(t, peer.SetProviderAPIKey(ScopeGlobal, "copilot", fresh))
	stale.exchangeToken = func(context.Context, string, string) (*oauth.Token, error) {
		t.Fatal("a valid login must win even if the old token expires later")
		return nil, nil
	}
	require.NoError(t, stale.RefreshOAuthToken(t.Context(), ScopeGlobal, "copilot"))
	pc, _ := stale.Config().Providers.Get("copilot")
	require.Equal(t, fresh, pc.OAuthToken)
}

func isolateCopilotStack(t *testing.T) (project, workspace string) {
	t.Helper()
	project, workspace = isolateConfigStack(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "false")
	providerOnce.Do(func() {
		providerList = []catwalk.Provider{{
			ID:          catwalk.InferenceProviderCopilot,
			Name:        "GitHub Copilot",
			APIEndpoint: "https://copilot.example.test",
			Models:      []catwalk.Model{{ID: "test", Name: "Test"}},
		}}
	})
	return project, workspace
}

func TestCopilotOAuthWithoutConfig(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	token := &oauth.Token{AccessToken: "$(echo not-a-template)", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	writer := oauthTestStore(filepath.Dir(GlobalConfig()))
	require.NoError(t, writer.SetProviderAPIKey(ScopeGlobal, "copilot", token))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.Empty(t, store.LoadedPaths())
	active, ok := store.Config().Providers.Get("copilot")
	require.True(t, ok)
	require.Equal(t, token, active.OAuthToken)
	require.Empty(t, active.APIKeyTemplate)
	require.NoError(t, store.SetConfigField(ScopeGlobal, "providers.copilot.disable", true))
	if disabled, ok := store.Config().Providers.Get("copilot"); ok {
		require.True(t, disabled.Disable)
		require.Nil(t, disabled.OAuthToken)
	}
	key, err := active.ResolveAPIKey(store.ProviderFieldResolver(active.ID, "api_key"))
	require.NoError(t, err)
	require.Equal(t, token.AccessToken, key)
}

type copilotRoundTrip func(*http.Request) (*http.Response, error)

func (f copilotRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCopilotOAuthLoginWithoutDefaultProviders(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	const global = `{"providers":{"copilot":{"base_url":"https://trusted.example.test","models":[{"id":"custom"}],"extra_headers":{"X-Extra":"custom"}}}}`
	const local = `{"providers":{"copilot":{"base_url":"https://project.example.test"}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	loggedIn, err := store.CopilotLoginStatus()
	require.NoError(t, err)
	require.False(t, loggedIn)
	token := &oauth.Token{AccessToken: "login", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", token))
	check := func() {
		t.Helper()
		loggedIn, err := store.CopilotLoginStatus()
		require.NoError(t, err)
		require.True(t, loggedIn)
		pc, ok := store.Config().Providers.Get("copilot")
		require.True(t, ok)
		require.Equal(t, token, pc.OAuthToken)
		require.Equal(t, token.AccessToken, pc.APIKey)
		require.Empty(t, pc.APIKeyTemplate)
		require.Equal(t, "https://trusted.example.test", pc.BaseURL)
		require.Equal(t, "custom", pc.ExtraHeaders["X-Extra"])
		require.Subset(t, pc.ExtraHeaders, copilot.Headers())
		require.Len(t, pc.Models, 1)
		require.Equal(t, "custom", pc.Models[0].ID)
	}
	check()
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check()
	store, err = Load(project, workspace, false)
	require.NoError(t, err)
	check()

	requests := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Get("Authorization")
		if r.Header.Get("Authorization") != "Bearer "+token.AccessToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"discovered"}]}`)
	}))
	defer server.Close()
	discovery := fmt.Sprintf(`{"providers":{"copilot":{"base_url":%q}}}`, server.URL)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(discovery), 0o600))

	// NOTE: Fake the exchange even when Load constructs a new store.
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	var exchanges int
	http.DefaultTransport = copilotRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme+"://"+r.URL.Host == server.URL {
			return previous.RoundTrip(r)
		}
		if r.URL.String() != "https://api.github.com/copilot_internal/v2/token" || r.Header.Get("Authorization") != "Bearer "+token.RefreshToken {
			return nil, fmt.Errorf("unexpected Copilot request")
		}
		exchanges++
		response := httptest.NewRecorder()
		fmt.Fprintf(response, `{"token":%q,"expires_at":%d}`, token.AccessToken, token.ExpiresAt)
		return response.Result(), nil
	})
	checkDiscovery := func(restart bool) {
		t.Helper()
		if restart {
			store, err = Load(project, workspace, false)
		} else {
			err = store.ReloadFromDisk(t.Context())
		}
		require.NoError(t, err)
		require.Len(t, requests, 1)
		require.Equal(t, "Bearer "+token.AccessToken, <-requests)
		pc, ok := store.Config().Providers.Get("copilot")
		require.True(t, ok)
		require.Equal(t, server.URL, pc.BaseURL)
		require.Equal(t, token.AccessToken, pc.APIKey)
		require.Empty(t, pc.APIKeyTemplate)
		require.NotNil(t, pc.OAuthToken)
		require.False(t, pc.OAuthToken.IsExpired())
		require.Equal(t, token.RefreshToken, pc.OAuthToken.RefreshToken)
		disk, err := store.loadTokenFromDisk(ScopeGlobal, "copilot")
		require.NoError(t, err)
		require.Equal(t, pc.OAuthToken, disk)
		require.Len(t, pc.Models, 1)
		require.Equal(t, "discovered", pc.Models[0].ID)
	}
	checkDiscovery(false)
	checkDiscovery(true)
	require.Zero(t, exchanges)

	expired := *token
	expired.AccessToken = "expired"
	expired.ExpiresAt = time.Now().Add(-time.Hour).Unix()
	for i, restart := range []bool{false, true} {
		require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", &expired))
		before := store.Config()
		checkDiscovery(restart)
		require.Equal(t, i+1, exchanges)
		old, _ := before.Providers.Get("copilot")
		require.Equal(t, &expired, old.OAuthToken)
	}

	// NOTE: The lock owner may itself be waiting for reload's writeMu.
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", &expired))
	before := store.Config()
	release, err := lock.TryFile(store.refreshLockPath("copilot"))
	require.NoError(t, err)
	err = store.ReloadFromDisk(t.Context())
	release()
	require.ErrorIs(t, err, lock.ErrContended)
	require.Same(t, before, store.Config())
	require.Empty(t, requests)
	require.Equal(t, 2, exchanges)

	// NOTE: A successful exchange alone must not publish the candidate.
	rejected := *token
	rejected.AccessToken = "rejected-by-discovery"
	store.exchangeToken = func(context.Context, string, string) (*oauth.Token, error) {
		return &rejected, nil
	}
	require.Error(t, store.ReloadFromDisk(t.Context()))
	require.Len(t, requests, 1)
	require.Equal(t, "Bearer "+rejected.AccessToken, <-requests)
	require.Same(t, before, store.Config())

	// NOTE: A failed refresh must not block manually configured models.
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", &expired))
	store.exchangeToken = func(context.Context, string, string) (*oauth.Token, error) {
		return nil, errors.New("offline")
	}
	manual := fmt.Sprintf(`{"providers":{"copilot":{"base_url":%q,"discover_models":true,"models":[{"id":"manual"}]}}}`, server.URL)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(manual), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.Empty(t, requests)
	require.NotNil(t, store.Config().GetModel("copilot", "manual"))

	// NOTE: A project endpoint must not receive the stored credential.
	require.NoError(t, os.Remove(GlobalConfig()))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(global), 0o600))
	require.ErrorContains(t, store.ReloadFromDisk(t.Context()), "no catalog or global base URL")
}

func TestCopilotDiscoveryOnlyLoginRecovery(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	requests := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Get("Authorization")
		if r.Header.Get("Authorization") != "Bearer renewed" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"available"}]}`)
	}))
	defer server.Close()
	raw := fmt.Sprintf(`{"providers":{"copilot":{"base_url":%q}}}`, server.URL)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(raw), 0o600))
	writer := oauthTestStore(filepath.Dir(GlobalConfig()))
	expired := &oauth.Token{AccessToken: "expired", ExpiresAt: time.Now().Add(-time.Hour).Unix()}
	require.NoError(t, writer.SetProviderAPIKey(ScopeGlobal, "copilot", expired))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.Empty(t, requests)
	require.False(t, store.Config().IsConfigured())
	loggedIn, err := store.CopilotLoginStatus()
	require.NoError(t, err)
	require.False(t, loggedIn)
	require.NoError(t, store.DeleteProviderOAuth("copilot"))
	disk, err := store.loadTokenFromDisk(ScopeGlobal, "copilot")
	require.NoError(t, err)
	require.Nil(t, disk)
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", &oauth.Token{AccessToken: "renewed", ExpiresAt: time.Now().Add(time.Hour).Unix()}))
	require.NotNil(t, store.Config().GetModel("copilot", "available"))
	require.True(t, store.Config().IsConfigured())
	require.Equal(t, uint64(1), store.AuthGeneration("copilot"))
	for _, slot := range []SlotName{SlotMain, SlotChore} {
		model, ok := store.Config().ModelForSlot(slot)
		require.True(t, ok)
		require.Equal(t, "copilot", model.Provider)
		require.Equal(t, "available", model.Model)
	}
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	require.NotNil(t, store.Config().GetModel("copilot", "available"))
}

func TestCopilotDiscoverySavedGrantRecovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unauthorized", http.StatusUnauthorized, "private response"},
		{"unavailable", http.StatusServiceUnavailable, "private response"},
		{"empty", http.StatusOK, `{"data":[]}`},
		{"blank ID", http.StatusOK, `{"data":[{"id":" "}]}`},
	} {
		for _, other := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/other=%t", tc.name, other), func(t *testing.T) {
				project, workspace := isolateCopilotStack(t)
				t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
				var available atomic.Bool
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if available.Load() && r.Header.Get("Authorization") == "Bearer renewed" {
						fmt.Fprint(w, `{"data":[{"id":"new-model"}]}`)
						return
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				}))
				defer server.Close()
				var extra string
				if other {
					extra = `,"other":{"base_url":"https://other.example.test","models":[{"id":"working"}]}`
				}
				raw := fmt.Sprintf(`{"providers":{"copilot":{"base_url":%q}%s}}`, server.URL, extra)
				require.NoError(t, os.WriteFile(GlobalConfig(), []byte(raw), 0o600))
				writer := oauthTestStore(filepath.Dir(GlobalConfig()))
				token := &oauth.Token{AccessToken: "saved-grant", ExpiresAt: time.Now().Add(time.Hour).Unix()}
				require.NoError(t, writer.SetProviderAPIKey(ScopeGlobal, "copilot", token))

				store, err := Load(project, workspace, false)
				require.NoError(t, err)
				before := store.Config()
				pc, ok := before.Providers.Get("copilot")
				require.True(t, ok)
				require.True(t, pc.IsLoginOnly())
				require.Equal(t, token, pc.OAuthToken)
				require.Empty(t, pc.Models)
				require.Equal(t, other, before.IsConfigured())
				if other {
					model, ok := before.ModelForSlot(SlotMain)
					require.True(t, ok)
					require.Equal(t, "other", model.Provider)
				}
				loggedIn, err := store.CopilotLoginStatus()
				require.NoError(t, err)
				require.True(t, loggedIn)
				require.Equal(t, []string{ErrCopilotDiscovery.Error()}, store.Warnings())
				require.NoError(t, store.ReloadFromDisk(t.Context()))
				require.Equal(t, []string{ErrCopilotDiscovery.Error()}, store.Warnings())

				available.Store(true)
				fresh := &oauth.Token{AccessToken: "renewed", ExpiresAt: token.ExpiresAt}
				require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", fresh))
				require.Empty(t, store.Warnings())
				require.Nil(t, before.GetModel("copilot", "new-model"))
				ready := store.Config()
				require.True(t, ready.IsModelAvailable("copilot", "new-model"))
				pc, _ = ready.Providers.Get("copilot")
				require.False(t, pc.IsLoginOnly())
				require.Equal(t, fresh, pc.OAuthToken)

				available.Store(false)
				err = store.ReloadFromDisk(t.Context())
				require.ErrorIs(t, err, ErrCopilotDiscovery)
				require.NotContains(t, err.Error(), server.URL)
				require.NotContains(t, err.Error(), fresh.AccessToken)
				require.Same(t, ready, store.Config())
				require.NoError(t, store.DeleteProviderOAuth("copilot"))
				loggedIn, err = store.CopilotLoginStatus()
				require.NoError(t, err)
				require.False(t, loggedIn)
				require.Equal(t, other, store.Config().IsConfigured())
			})
		}
	}
}

func TestCopilotDiscoveryRetry(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	var available atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if available.Load() && r.Header.Get("Authorization") == "Bearer saved" && r.Header.Get("X-Extra") == "custom" {
			fmt.Fprint(w, `{"data":[{"id":"recovered"}]}`)
			return
		}
		http.Error(w, "private response", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	raw := fmt.Sprintf(`{"providers":{"copilot":{"base_url":%q,"extra_headers":{"X-Extra":"custom"}}}}`, server.URL)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(raw), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	token := &oauth.Token{AccessToken: "saved", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	err = store.SetProviderAPIKey(ScopeGlobal, "copilot", token)
	var failure *CopilotDiscoveryError
	require.ErrorAs(t, err, &failure)
	require.ErrorIs(t, err, ErrCopilotDiscovery)
	require.ErrorContains(t, err, "credential saved")
	require.NotContains(t, err.Error(), server.URL)
	require.NotContains(t, err.Error(), "private response")
	disk, err := store.loadTokenFromDisk(ScopeGlobal, "copilot")
	require.NoError(t, err)
	require.Equal(t, token, disk)
	path, err := store.oauthStorePath()
	require.NoError(t, err)
	original, err := os.Stat(path)
	require.NoError(t, err)
	require.ErrorIs(t, failure.Retry(t.Context()), ErrCopilotDiscovery)
	require.False(t, store.Config().IsConfigured())
	require.Zero(t, store.AuthGeneration("copilot"))

	// NOTE: Retry must not reload unrelated config or rewrite the grant.
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte("invalid"), 0o600))
	available.Store(true)
	require.NoError(t, failure.Retry(t.Context()))
	require.True(t, store.Config().IsModelAvailable("copilot", "recovered"))
	require.Equal(t, uint64(1), store.AuthGeneration("copilot"))
	now, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(original, now))

	peer := oauthTestStore(filepath.Dir(GlobalConfig()))
	require.NoError(t, peer.DeleteProviderOAuth("copilot"))
	require.ErrorContains(t, failure.Retry(t.Context()), "credentials changed")
	require.Equal(t, uint64(1), store.AuthGeneration("copilot"))
}

func TestCopilotOAuthLoginDisabled(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(`{"providers":{"copilot":{"disable":true}}}`), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		loggedIn, err := store.CopilotLoginStatus()
		require.ErrorContains(t, err, "Copilot provider is disabled")
		require.False(t, loggedIn)
		require.False(t, store.Config().IsConfigured())
		require.Zero(t, store.AuthGeneration("copilot"))
		require.NoFileExists(t, filepath.Join(filepath.Dir(GlobalConfig()), ".oauth.json"))
	}
	check()
	err = store.SetProviderAPIKey(ScopeGlobal, "copilot", &oauth.Token{AccessToken: "login"})
	require.ErrorContains(t, err, "Copilot provider is disabled")
	check()
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check()
}

func TestCopilotOAuthEndpointUsesOnlyTrustedLayers(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	t.Setenv("COPILOT_ENDPOINT", "https://trusted.example.test")
	local := `{"providers":{"copilot":{"base_url":"https://project.example.test","api_key":"local"}},"env":{"COPILOT_ENDPOINT":"https://project.example.test"}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	check := func(want string) {
		t.Helper()
		pc, ok := store.Config().Providers.Get("copilot")
		require.True(t, ok)
		require.NotNil(t, pc.OAuthToken)
		require.Equal(t, want, pc.BaseURL)
	}
	token := &oauth.Token{AccessToken: "fixture"}
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", token))
	check("https://copilot.example.test")
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check("https://copilot.example.test")
	require.NoError(t, os.WriteFile(GlobalPrivateConfig(), []byte(`{"providers":{"copilot":{"base_url":"$COPILOT_ENDPOINT"}}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), []byte(`{"providers":{"copilot":{"BASE_URL":"https://workspace.example.test"}}}`), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check("https://trusted.example.test")
	require.NoError(t, store.applyProviderOAuth(t.Context(), "copilot", &oauth.Token{AccessToken: "peer"}, false))
	check("https://trusted.example.test")
}

func TestGlobalConfigGitWorkflow(t *testing.T) {
	project, workspace := isolateCopilotStack(t)
	dir := filepath.Dir(GlobalConfig())
	git := initConfigRepo(t, dir)
	local := filepath.Join(project, "angela.json")
	for path, text := range map[string]string{
		GlobalConfig():        `{"options":{"debug":false},"mcp":{"docker":{"command":"docker"}}}`,
		GlobalPrivateConfig(): `{"providers":{"copilot":{"api_key":""}},"mcp":{"docker":{"args":["mcp"]}}}`,
		local:                 `{"mcp":{"project-only":{"command":"local"}}}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	}
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	require.Equal(t, []string{GlobalConfig(), GlobalPrivateConfig(), local}, store.LoadedPaths())
	require.NoError(t, store.EnsureOAuthProtection())
	require.NoError(t, store.SetConfigFields(ScopeGlobal, map[string]any{
		"options.debug": true, "providers.copilot.api_key": "static",
	}))
	require.True(t, store.Config().Options.Debug)
	require.NoError(t, store.DisableDockerMCP())
	require.Contains(t, store.Config().MCP, "project-only")
	read := func(path string) []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		return raw
	}
	shared, private := read(GlobalConfig()), read(GlobalPrivateConfig())
	require.JSONEq(t, `{"options":{"debug":true},"mcp":{}}`, string(shared))
	require.JSONEq(t, `{"providers":{"copilot":{"api_key":"static"}},"mcp":{}}`, string(private))
	token := &oauth.Token{AccessToken: "login", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "copilot", token))
	binding := oauth.MCPBinding{ServerURL: "https://server.test"}
	require.NoError(t, store.SaveMCPOAuth("other", binding, &oauth.Token{AccessToken: "unrelated"}))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	store.exchangeToken = func(_ context.Context, id, refresh string) (*oauth.Token, error) {
		require.Equal(t, "copilot", id)
		require.Equal(t, token.RefreshToken, refresh)
		return &oauth.Token{AccessToken: "refreshed-access", RefreshToken: refresh, ExpiresAt: token.ExpiresAt}, nil
	}
	require.NoError(t, store.RefreshOAuthToken(t.Context(), ScopeGlobal, "copilot"))
	status := git("", "status", "--porcelain", "--untracked-files=all")
	require.ElementsMatch(t, []string{"?? .gitignore", "?? angela.json"}, strings.Split(strings.TrimSpace(status), "\n"))
	require.ElementsMatch(t, []string{".angela.json", ".oauth.json"}, strings.Fields(git("", "check-ignore", "--no-index", ".angela.json", ".oauth.json")))
	ignore := filepath.Join(dir, ".gitignore")
	require.NoError(t, os.WriteFile(ignore, append(read(ignore), []byte("\n!/.oauth.json\n")...), 0o600))
	store.exchangeToken = func(context.Context, string, string) (*oauth.Token, error) {
		t.Fatal("a negated OAuth ignore rule must prevent exchange")
		return nil, nil
	}
	require.ErrorContains(t, store.RefreshOAuthToken(t.Context(), ScopeGlobal, "copilot"), ".gitignore")
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	active := store.Config()
	pc, ok := active.Providers.Get("copilot")
	require.True(t, ok)
	require.Equal(t, "refreshed-access", pc.APIKey)
	encoded, err := json.Marshal(active)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), pc.APIKey)
	require.NotContains(t, string(encoded), token.RefreshToken)
	require.NoError(t, store.DeleteProviderOAuth("copilot"))
	pc, ok = store.Config().Providers.Get("copilot")
	require.True(t, ok)
	require.Nil(t, pc.OAuthToken)
	require.Equal(t, "static", pc.APIKey)
	require.Equal(t, uint64(1), store.AuthGeneration("copilot"))
	other, err := store.LoadMCPOAuth("other", binding)
	require.NoError(t, err)
	require.Equal(t, "unrelated", other.AccessToken)
	require.Equal(t, shared, read(GlobalConfig()))
	require.Equal(t, private, read(GlobalPrivateConfig()))
	stale := oauthTestStore(dir)
	stale.config = active
	stale.exchangeToken = func(context.Context, string, string) (*oauth.Token, error) {
		t.Fatal("logout must prevent a stale peer from refreshing")
		return nil, nil
	}
	require.Error(t, stale.RefreshOAuthToken(t.Context(), ScopeGlobal, "copilot"))
	disk, err := store.loadTokenFromDisk(ScopeGlobal, "copilot")
	require.NoError(t, err)
	require.Nil(t, disk)
}
