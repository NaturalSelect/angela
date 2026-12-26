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
	"slices"

	"charm.land/catwalk/pkg/catwalk"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/oauth"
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
	return filepath.Join(filepath.Dir(s.globalDataPath), ".oauth.json"), nil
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
func (s *ConfigStore) editOAuthStore(edit func(*oauthStoreFile) bool) error {
	path, err := s.oauthStorePath()
	if err != nil {
		return err
	}
	unlock, err := s.lockPath(path)
	if err != nil {
		return err
	}
	defer unlock()

	store, err := readOAuthStore(path)
	if err != nil {
		return err
	}
	if !edit(store) {
		return nil
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return errors.New("cannot encode OAuth credentials")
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
	if token == nil || token.AccessToken == "" {
		return errors.New("missing MCP access token")
	}
	if err := s.EnsureOAuthProtection(); err != nil {
		return err
	}
	return s.editOAuthStore(func(store *oauthStoreFile) bool {
		records := store.MCP[name]
		for i := range records {
			if records[i].Binding == binding {
				records[i].Token = token
				return true
			}
		}
		store.MCP[name] = append(records, mcpOAuthRecord{Binding: binding, Token: token})
		return true
	})
}

func (s *ConfigStore) DeleteMCPOAuth(name string, binding oauth.MCPBinding) error {
	return s.editOAuthStore(func(store *oauthStoreFile) bool {
		records := store.MCP[name]
		for i, record := range records {
			if record.Binding != binding {
				continue
			}
			if len(records) == 1 {
				delete(store.MCP, name)
			} else {
				store.MCP[name] = slices.Delete(records, i, i+1)
			}
			return true
		}
		return false
	})
}

// NOTE: cloneForWrite shares Providers, so copy the latest table under writeMu.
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
	if provider, ok := cfg.Providers.Get(id); ok {
		return cfg, provider, nil
	}
	for _, p := range s.knownProviders {
		if string(p.ID) == id {
			return cfg, ProviderConfig{
				ID:           id,
				Name:         p.Name,
				BaseURL:      p.APIEndpoint,
				Type:         p.Type,
				ExtraHeaders: maps.Clone(p.DefaultHeaders),
				ExtraParams:  make(map[string]string),
				Models:       wrapCatwalkModels(p.Models, nil),
			}, nil
		}
	}
	return nil, ProviderConfig{}, fmt.Errorf("provider with ID %s not found in known providers", id)
}

// NOTE: Adopting a peer's saved token needs neither a write nor a Git guard.
func (s *ConfigStore) applyProviderOAuth(id string, token *oauth.Token, persist bool) error {
	if token == nil || token.AccessToken == "" {
		return errors.New("missing provider access token")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	cfg, provider, err := s.providerForWriteLocked(id)
	if err != nil {
		return err
	}
	provider.APIKeyTemplate = ""
	provider.OAuthToken = clonePtr(token)
	provider.OAuthToken.Client = clonePtr(token.Client)
	provider.APIKey = token.AccessToken
	if id == string(catwalk.InferenceProviderCopilot) {
		provider.ExtraHeaders = maps.Clone(provider.ExtraHeaders)
		if provider.ExtraHeaders == nil {
			provider.ExtraHeaders = make(map[string]string)
		}
		provider.SetupGitHubCopilot()
	}
	if persist {
		if err := s.EnsureOAuthProtection(); err != nil {
			return err
		}
		if err := s.editOAuthStore(func(store *oauthStoreFile) bool {
			store.Providers[id] = provider.OAuthToken
			return true
		}); err != nil {
			return fmt.Errorf("save provider OAuth token: %w", err)
		}
	}
	cfg.Providers.Set(id, provider)
	s.setConfig(cfg)
	return nil
}

func (s *ConfigStore) loginProviderLocked(providerID string, token *oauth.Token) error {
	if err := s.applyProviderOAuth(providerID, token, true); err != nil {
		return err
	}
	s.SignalAuthComplete(providerID)
	return nil
}

// NOTE: Reload restores any independently configured static API key.
func (s *ConfigStore) DeleteProviderOAuth(providerID string) error {
	return s.withRefreshLock(providerID, func() error {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if err := s.editOAuthStore(func(store *oauthStoreFile) bool {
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
