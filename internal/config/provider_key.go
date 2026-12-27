package config

import (
	"context"
	"fmt"

	"charm.land/catwalk/pkg/catwalk"
)

type ProviderDestination struct {
	ID      string
	Type    catwalk.Type
	BaseURL string
}

func (s ProviderSetup) CheckGlobalKey(id string) error {
	if s.LocalEndpoint || s.LocalKey {
		return fmt.Errorf("remove the project or workspace base_url or api_key for %s before saving a global key", id)
	}
	return nil
}

func (c *Config) GlobalProviderDestination(provider catwalk.Provider, override string) (*ProviderDestination, error) {
	id := string(provider.ID)
	setup := c.providerSetup[id]
	if err := setup.CheckGlobalKey(id); err != nil {
		return nil, err
	}
	if override == "" && provider.APIEndpoint == "" && setup.BaseURL != "" {
		return nil, fmt.Errorf("no catalog endpoint for %s; enter a base_url", id)
	}
	p := ProviderConfig{ID: id, Type: provider.Type, BaseURL: override, catalogURL: provider.APIEndpoint}
	endpoint, err := p.resolveBaseURL(c.globalEndpointResolver())
	if err != nil {
		return nil, err
	}
	return &ProviderDestination{ID: id, Type: provider.Type, BaseURL: endpoint}, nil
}

func (d ProviderDestination) TestKey(key string, resolver VariableResolver) error {
	p := ProviderConfig{ID: d.ID, Type: d.Type, APIKey: key}
	return p.testConnection(d.BaseURL, resolver)
}

type providerKeyChange struct {
	scope Scope
	id    string
	APIKeyUpdate
}

func (k providerKeyChange) checkSetup(c *Config) error {
	if k.scope != ScopeGlobal {
		return nil
	}
	setup := c.providerSetup[k.id]
	if err := setup.CheckGlobalKey(k.id); err != nil {
		return err
	}
	if k.BaseURL != nil && *k.BaseURL == "" && setup.systemURL != "" {
		return fmt.Errorf("cannot clear the system base_url for %s; enter the desired endpoint explicitly", k.id)
	}
	return nil
}

func (k providerKeyChange) checkProvider(p ProviderConfig) error {
	if p.Disable || p.OAuthToken != nil || p.APIKey != k.Key || k.Key == "" {
		return fmt.Errorf("the submitted key does not configure provider %s", k.id)
	}
	if d := k.Destination; d != nil && (d.ID != k.id || d.Type != p.Type || d.BaseURL != p.BaseURL) {
		return fmt.Errorf("the endpoint for %s changed; reopen the dialog and verify the key again", k.id)
	}
	return nil
}

func (k providerKeyChange) checkActive(c *Config) error {
	p, ok := c.Providers.Get(k.id)
	if !ok {
		return fmt.Errorf("provider %s is unavailable with the submitted key", k.id)
	}
	return k.checkProvider(p)
}

func (s *ConfigStore) saveProviderKey(scope Scope, id string, update APIKeyUpdate, edit func(scopeEdits) error) error {
	if s.workingDir == "" {
		return s.editScope(scope, edit)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// NOTE: Validate, persist and publish the same candidate, without a second
	// read that could pair the key with a newly created project endpoint.
	_, err := s.withScopeFilesLocked(scope, func(files scopeEdits) ([]string, error) {
		if err := edit(files); err != nil {
			return nil, err
		}
		return nil, s.reloadLocked(context.Background(), files, &providerKeyChange{scope, id, update})
	})
	if err != nil {
		return fmt.Errorf("failed to save API key: %w", err)
	}
	s.SignalAuthComplete(id)
	return nil
}
