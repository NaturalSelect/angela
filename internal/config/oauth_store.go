package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"charm.land/catwalk/pkg/catwalk"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/discover"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

// NOTE: This file is not a config layer. Names are literal map keys.
type oauthStoreFile struct {
	Providers map[string]*oauth.Token     `json:"providers,omitempty"`
	MCP       map[string][]mcpOAuthRecord `json:"mcp,omitempty"`
}

type mcpOAuthRecord struct {
	Binding oauth.MCPBinding `json:"binding"`
	Token   *oauth.Token     `json:"token"`
}

func (s *ConfigStore) oauthStorePath() (string, error) {
	if s.globalDataPath == "" {
		return "", errors.New("no global config path for OAuth credentials")
	}
	path := filepath.Join(filepath.Dir(s.globalDataPath), ".oauth.json")
	if s.execution != nil {
		if err := sandbox.CheckStatePath(path); err != nil {
			return "", err
		}
	}
	return path, nil
}

func readOAuthStore(path string) (*oauthStoreFile, error) {
	store := &oauthStoreFile{
		Providers: make(map[string]*oauth.Token),
		MCP:       make(map[string][]mcpOAuthRecord),
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect OAuth store: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o444 == 0 {
		return nil, errors.New("OAuth store is not a readable regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read OAuth store: %w", err)
	}

	// NOTE: Decoder errors may expose credentials.
	invalid := errors.New("invalid .oauth.json; refusing to overwrite OAuth credentials")
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !json.Valid(data) || dec.Decode(&store) != nil || store == nil || store.Providers == nil || store.MCP == nil {
		return nil, invalid
	}
	for _, token := range store.Providers {
		if token == nil || token.AccessToken == "" {
			return nil, invalid
		}
	}
	for _, records := range store.MCP {
		if records == nil {
			return nil, invalid
		}
		seen := make(map[oauth.MCPBinding]bool, len(records))
		for _, record := range records {
			if record.Token == nil || record.Token.AccessToken == "" || seen[record.Binding] {
				return nil, invalid
			}
			seen[record.Binding] = true
		}
	}
	return store, nil
}

// NOTE: Readers see a complete file on either side of an atomic rename.
func (s *ConfigStore) loadTokenFromDisk(_ Scope, providerID string) (*oauth.Token, error) {
	path, err := s.oauthStorePath()
	if err != nil {
		return nil, err
	}
	store, err := readOAuthStore(path)
	if err != nil {
		return nil, err
	}
	return store.Providers[providerID], nil
}

// NOTE: Only additions need Git protection; logout must always work.
func (s *ConfigStore) editOAuthStore(ctx context.Context, edit func(*oauthStoreFile) bool) error {
	path, err := s.oauthStorePath()
	if err != nil {
		return err
	}
	unlock, err := s.lockPath(ctx, path)
	if err != nil {
		return err
	}
	defer unlock()

	store, err := readOAuthStore(path)
	if err != nil {
		return err
	}
	if !edit(store) {
		return ctx.Err()
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return errors.New("cannot encode OAuth credentials")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fsext.WriteFileAtomic(path, append(data, '\n'), 0o600)
}

func (s *ConfigStore) LoadMCPOAuth(name string, binding oauth.MCPBinding) (*oauth.Token, error) {
	path, err := s.oauthStorePath()
	if err != nil {
		return nil, err
	}
	store, err := readOAuthStore(path)
	if err != nil {
		return nil, err
	}
	for _, record := range store.MCP[name] {
		if record.Binding == binding {
			return record.Token, nil
		}
	}
	return nil, nil
}

func (s *ConfigStore) SaveMCPOAuth(name string, binding oauth.MCPBinding, token *oauth.Token) error {
	_, err := s.UpdateMCPOAuth(context.Background(), name, binding, nil, token)
	return err
}

func (s *ConfigStore) DeleteMCPOAuth(name string, binding oauth.MCPBinding) error {
	previous, err := s.LoadMCPOAuth(name, binding)
	if err != nil || previous == nil {
		return err
	}
	_, err = s.UpdateMCPOAuth(context.Background(), name, binding, previous, nil)
	return err
}

// NOTE: Only an explicit login can replace another instance's credential.
// Refresh and rejection must still match the full stored registration.
func (s *ConfigStore) UpdateMCPOAuth(ctx context.Context, name string, binding oauth.MCPBinding, previous, next *oauth.Token) (*oauth.Token, error) {
	if next == nil && previous == nil || next != nil && next.AccessToken == "" {
		return nil, errors.New("missing MCP access token")
	}
	if next != nil {
		if err := s.EnsureOAuthProtection(); err != nil {
			return nil, err
		}
	}
	var current *oauth.Token
	err := s.editOAuthStore(ctx, func(store *oauthStoreFile) bool {
		records := store.MCP[name]
		for i, record := range records {
			if record.Binding != binding {
				continue
			}
			if previous != nil && !reflect.DeepEqual(previous, record.Token) {
				current = record.Token
				return false
			}
			current = next
			if next != nil {
				records[i].Token = next
			} else if len(records) == 1 {
				delete(store.MCP, name)
			} else {
				store.MCP[name] = slices.Delete(records, i, i+1)
			}
			return true
		}
		if previous != nil {
			return false
		}
		current = next
		store.MCP[name] = append(records, mcpOAuthRecord{Binding: binding, Token: next})
		return true
	})
	if err != nil {
		return nil, err
	}
	return current, nil
}

// NOTE: Copy the shared provider table while holding writeMu.
func (s *ConfigStore) providerForWriteLocked(id string) (*Config, ProviderConfig, error) {
	current := s.Config()
	if current == nil {
		return nil, ProviderConfig{}, errors.New("provider configuration not loaded")
	}
	cfg := current.cloneForWrite()
	var providers map[string]ProviderConfig
	if current.Providers != nil {
		providers = current.Providers.Copy()
	}
	if providers == nil {
		providers = make(map[string]ProviderConfig)
	}
	cfg.Providers = csync.NewMapFrom(providers)
	provider, ok := cfg.Providers.Get(id)
	if !ok {
		i := slices.IndexFunc(s.knownProviders, func(p catwalk.Provider) bool { return string(p.ID) == id })
		if i < 0 || cfg.Options != nil && cfg.Options.DisableDefaultProviders {
			return nil, ProviderConfig{}, fmt.Errorf("provider with ID %s not found in known providers", id)
		}
		p := s.knownProviders[i]
		provider = ProviderConfig{
			ID:           id,
			Name:         p.Name,
			BaseURL:      p.APIEndpoint,
			catalogURL:   p.APIEndpoint,
			Type:         p.Type,
			ExtraHeaders: maps.Clone(p.DefaultHeaders),
			ExtraParams:  make(map[string]string),
			Models:       wrapCatwalkModels(p.Models, nil),
		}
	}
	if id == string(catwalk.InferenceProviderCopilot) {
		if provider.Disable {
			return nil, ProviderConfig{}, errors.New("the Copilot provider is disabled")
		}
		if err := cfg.setupCopilotOAuth(&provider, s.knownProviders, s.baseEnv); err != nil {
			return nil, ProviderConfig{}, err
		}
	}
	return cfg, provider, nil
}

func (s *ConfigStore) CopilotLoginStatus() (loggedIn bool, err error) {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	_, provider, err := s.providerForWriteLocked(string(catwalk.InferenceProviderCopilot))
	if err != nil {
		return false, fmt.Errorf("GitHub Copilot provider is unavailable; check options.disable_default_providers and the global Copilot base URL: %w", err)
	}
	return provider.OAuthToken != nil && (!provider.loginOnly || !provider.OAuthToken.IsExpired()), nil
}

// NOTE: Adopting a peer's saved token needs neither a write nor a Git guard.
func (s *ConfigStore) applyProviderOAuth(ctx context.Context, id string, token *oauth.Token, persist bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.applyProviderOAuthLocked(ctx, id, token, persist)
}

func (s *ConfigStore) applyProviderOAuthLocked(ctx context.Context, id string, token *oauth.Token, persist bool) error {
	if token == nil || token.AccessToken == "" {
		return errors.New("missing provider access token")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, provider, err := s.providerForWriteLocked(id)
	if err != nil {
		return err
	}
	provider.APIKeyTemplate = ""
	provider.OAuthToken = clonePtr(token)
	provider.OAuthToken.Client = clonePtr(token.Client)
	provider.APIKey = token.AccessToken
	if persist {
		if err := s.EnsureOAuthProtection(); err != nil {
			return err
		}
		if err := s.editOAuthStore(ctx, func(store *oauthStoreFile) bool {
			store.Providers[id] = provider.OAuthToken
			return true
		}); err != nil {
			return fmt.Errorf("save provider OAuth token: %w", err)
		}
	}
	cfg.Providers.Set(id, provider)
	if id == string(catwalk.InferenceProviderCopilot) && provider.loginOnly {
		// NOTE: Logout and retry need the saved grant even if
		// discovery fails.
		err = s.discoverCopilotLocked(ctx, cfg, provider)
	}
	s.setConfig(cfg)
	return err
}

// NOTE: Discovery errors can contain a URL or a server-supplied reason.
var ErrCopilotDiscovery = errors.New("GitHub Copilot model discovery failed; retry discovery or run angela login --force copilot")

// NOTE: Unlike a failed write, this error can resume from the saved grant.
type CopilotDiscoveryError struct {
	store *ConfigStore
}

func (e *CopilotDiscoveryError) Error() string {
	return "OAuth credential saved, but " + ErrCopilotDiscovery.Error()
}

func (e *CopilotDiscoveryError) Unwrap() error { return ErrCopilotDiscovery }

// NOTE: Recheck the store under the provider lock. A peer may have logged
// out or replaced the credential while the dialog waited for a retry.
func (e *CopilotDiscoveryError) Retry(ctx context.Context) error {
	s := e.store
	id := string(catwalk.InferenceProviderCopilot)
	return s.withRefreshLock(ctx, id, func() error {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		token, err := s.loadTokenFromDisk(ScopeGlobal, id)
		if err != nil {
			return err
		}
		p, ok := s.Config().Providers.Get(id)
		if !ok || token == nil || !reflect.DeepEqual(token, p.OAuthToken) {
			return errors.New("the Copilot credentials changed; reopen authentication")
		}
		if !p.loginOnly {
			return nil
		}
		if err := s.applyProviderOAuthLocked(ctx, id, token, false); err != nil {
			return err
		}
		s.SignalAuthComplete(id)
		return nil
	})
}

// NOTE: The provider lock is already held. Use the bound OAuth endpoint
// and resolved headers directly, without reloading or refreshing again.
func (s *ConfigStore) discoverCopilotLocked(ctx context.Context, cfg *Config, p ProviderConfig) error {
	if p.OAuthToken.IsExpired() {
		return &CopilotDiscoveryError{store: s}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	request := discover.Config{
		ID:           p.ID,
		BaseURL:      p.BaseURL,
		APIKey:       p.OAuthToken.AccessToken,
		ExtraHeaders: p.ExtraHeaders,
	}
	models, err := discoverProviderModels(ctx, request, p.Type)
	if err != nil || len(models) == 0 || ctx.Err() != nil {
		return &CopilotDiscoveryError{store: s}
	}
	ready := p
	ready.Models = wrapCatwalkModels(models, nil)
	modelPricesFor(s.knownProviders).apply(ready.Models)
	ready.loginOnly = false
	cfg.Providers.Set(p.ID, ready)
	resolved, err := resolveSelectedModels(cfg, s.knownProviders)
	if err != nil {
		cfg.Providers.Set(p.ID, p)
		return fmt.Errorf("%w: %w", &CopilotDiscoveryError{store: s}, err)
	}
	resolved.install(cfg)
	return nil
}

func (s *ConfigStore) loginProviderLocked(ctx context.Context, providerID string, token *oauth.Token) error {
	// NOTE: Keep publication and notification together across reloads.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.applyProviderOAuthLocked(ctx, providerID, token, true); err != nil {
		return err
	}
	s.SignalAuthComplete(providerID)
	return nil
}

// NOTE: Reload restores any independently configured static API key.
func (s *ConfigStore) DeleteProviderOAuth(providerID string) error {
	ctx := context.Background()
	return s.withRefreshLock(ctx, providerID, func() error {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if err := s.editOAuthStore(ctx, func(store *oauthStoreFile) bool {
			_, found := store.Providers[providerID]
			delete(store.Providers, providerID)
			return found
		}); err != nil {
			return err
		}
		var reloadErr error
		if s.workingDir != "" {
			reloadErr = s.reloadFromDiskLocked(context.Background())
			if reloadErr == nil {
				return nil
			}
		}
		// NOTE: Even if reload fails, do not keep using a deleted token.
		if cfg := s.Config(); cfg != nil && cfg.Providers != nil {
			if pc, ok := cfg.Providers.Get(providerID); ok && pc.OAuthToken != nil {
				next := cfg.cloneForWrite()
				next.Providers = csync.NewMapFrom(cfg.Providers.Copy())
				next.Providers.Del(providerID)
				s.setConfig(next)
			}
		}
		return reloadErr
	})
}
