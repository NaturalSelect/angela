package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/tidwall/gjson"
)

type ProviderDestination struct {
	ID      string
	Type    catwalk.Type
	BaseURL string

	probe *keyFingerprint
}

type keyFingerprint struct {
	template, resolved [sha256.Size]byte
}

func fingerprintKey(template, resolved string) keyFingerprint {
	return keyFingerprint{sha256.Sum256([]byte(template)), sha256.Sum256([]byte(resolved))}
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
	if override != "" && !validProviderURL(endpoint) {
		return nil, fmt.Errorf("invalid base_url for %s; enter an HTTP or HTTPS URL", id)
	}
	return &ProviderDestination{ID: id, Type: provider.Type, BaseURL: endpoint}, nil
}

// NOTE: Save-anyway must use the credential from the failed attempt.
func (d *ProviderDestination) TestKey(key string, resolver VariableResolver) error {
	// NOTE: An invalid probe must not look like an endpoint-only update.
	d.probe = new(keyFingerprint)
	p := ProviderConfig{ID: d.ID, Type: d.Type}
	endpoint, err := p.adapterBaseURL(d.BaseURL)
	if err != nil {
		return err
	}
	resolved, err := resolver.ResolveValue(key)
	if err != nil || key != "" && resolved == "" {
		return fmt.Errorf("cannot resolve the submitted key for provider %s; %w", d.ID, ErrProviderVerificationRequired)
	}
	*d.probe = fingerprintKey(key, resolved)
	p.APIKey = resolved
	// NOTE: A request error may contain a credential in the URL.
	if err := p.testConnection(endpoint, IdentityResolver()); err != nil {
		return fmt.Errorf("could not verify the key for provider %s", d.ID)
	}
	return nil
}

var (
	ErrCustomProviderNeedsModel     = errors.New("could not discover models; enter a model ID")
	ErrProviderVerificationRequired = errors.New("verify the key again")
)

type CustomProviderUpdate struct {
	Name        string
	BaseURL     string
	Key         string
	ModelID     string
	Destination ProviderDestination
}

func (s *ConfigStore) CreateCustomProvider(u CustomProviderUpdate) (ProviderConfig, error) {
	id := u.Destination.ID
	if s.workingDir == "" || id == "" || u.BaseURL == "" || u.Destination.BaseURL == "" {
		return ProviderConfig{}, errors.New("a verified custom provider endpoint is required")
	}
	change := providerKeyChange{
		scope: ScopeGlobal, id: id, create: true,
		APIKeyUpdate: APIKeyUpdate{Key: u.Key, BaseURL: &u.BaseURL, Destination: &u.Destination},
	}
	prefix := "providers." + EscapePathKey(id) + "."
	fields := map[string]any{
		prefix + "name":     u.Name,
		prefix + "type":     catwalk.TypeOpenAICompat,
		prefix + "base_url": u.BaseURL,
	}
	if u.Key != "" {
		fields[prefix+"api_key"] = u.Key
	}
	if u.ModelID != "" {
		fields[prefix+"models"] = []ProviderModel{{Model: catwalk.Model{ID: u.ModelID, Name: u.ModelID}}}
	}
	return s.saveProviderKey(change, func(files scopeEdits) error { return files.set(fields) })
}

type providerKeyChange struct {
	scope   Scope
	id      string
	create  bool
	resolve func() (string, error)
	APIKeyUpdate
}

func (k providerKeyChange) checkSetup(c *Config) error {
	if k.scope != ScopeGlobal {
		return nil
	}
	setup := c.providerSetup[k.id]
	if err := setup.CheckGlobalKey(k.id); err != nil {
		return fmt.Errorf("%w; %w", err, ErrProviderVerificationRequired)
	}
	if k.BaseURL != nil && *k.BaseURL == "" && setup.systemURL != "" {
		return fmt.Errorf("cannot clear the system base_url for %s; enter the desired endpoint explicitly and %w", k.id, ErrProviderVerificationRequired)
	}
	return nil
}

func (k providerKeyChange) checkAvailable(loaded configLayers, catalog []catwalk.Provider) error {
	for _, p := range catalog {
		if string(p.ID) == k.id {
			return fmt.Errorf("%q is already a known provider; %w", k.id, ErrProviderVerificationRequired)
		}
	}
	for _, file := range loaded.edits {
		if providerNameReserved(file.original, k.id) {
			return fmt.Errorf("a provider named %q already exists; %w", k.id, ErrProviderVerificationRequired)
		}
	}
	return nil
}

// NOTE: A predeclared api_key routes the secret to the private file.
func providerNameReserved(layer []byte, id string) bool {
	path := "providers." + EscapePathKey(id)
	entry := gjson.GetBytes(layer, configFieldPath(layer, path))
	for field := range jsonObjectFields(entry) {
		if !strings.EqualFold(field, "api_key") {
			return true
		}
	}
	return false
}

// NOTE: A key command may rotate its result between validation and discovery.
func (k *providerKeyChange) bindKeyResolver(trust *dataFieldTrust, shell, envOnly VariableResolver) {
	if k == nil || k.Destination == nil || k.Destination.probe == nil {
		return
	}
	resolver := providerFieldResolver(trust, shell, envOnly, k.id, "api_key")
	template := k.Key
	k.resolve = sync.OnceValues(func() (string, error) { return resolver.ResolveValue(template) })
}

func (k *providerKeyChange) resolveAPIKey(p *ProviderConfig, fallback VariableResolver) (string, error) {
	if k != nil && k.resolve != nil && p.ID == k.id && p.APIKey == k.Key && p.OAuthToken == nil {
		return k.resolve()
	}
	return p.ResolveAPIKey(fallback)
}

func (k providerKeyChange) checkProvider(p ProviderConfig) error {
	if p.Disable || p.OAuthToken != nil || p.APIKey != k.Key || !k.create && k.Key == "" {
		return fmt.Errorf("the submitted key does not configure provider %s; %w", k.id, ErrProviderVerificationRequired)
	}
	d := k.Destination
	if d == nil {
		return nil
	}
	if d.ID != k.id || d.Type != p.Type || d.BaseURL != p.BaseURL {
		return fmt.Errorf("the endpoint for %s changed; %w", k.id, ErrProviderVerificationRequired)
	}
	if d.probe != nil {
		resolved, err := k.resolve()
		if err != nil || fingerprintKey(p.APIKey, resolved) != *d.probe {
			return fmt.Errorf("the submitted key for provider %s changed; %w", k.id, ErrProviderVerificationRequired)
		}
	}
	return nil
}

func (k providerKeyChange) checkActive(c *Config) error {
	p, ok := c.Providers.Get(k.id)
	if !ok {
		return fmt.Errorf("provider %s is unavailable with the submitted key; %w", k.id, ErrProviderVerificationRequired)
	}
	return k.checkProvider(p)
}

func (s *ConfigStore) checkProviderSources(ctx context.Context, loaded configLayers) error {
	var latest configLayers
	if s.execution != nil {
		if _, err := latest.discoverProtected(ctx, s.execution, s.globalDataPath, loaded.stack.workspace); err != nil {
			return err
		}
	} else {
		latest.configPaths = discoverConfigStack(s.workingDir, s.globalDataPath).paths()
	}
	if !slices.Equal(latest.configPaths, loaded.configPaths) {
		return fmt.Errorf("configuration layers changed during verification; %w", ErrProviderVerificationRequired)
	}
	for _, file := range loaded.edits {
		current := latest.sources[file.path]
		if s.execution == nil || latest.stack.trustedConfigLayer(file.path) {
			var err error
			current, err = readConfigSource(file.path)
			if err != nil {
				return err
			}
		}
		if (current == nil) != (file.original == nil) || !bytes.Equal(current, file.original) {
			return fmt.Errorf("configuration changed during verification in %s; %w", file.path, ErrProviderVerificationRequired)
		}
	}
	return nil
}

func (s *ConfigStore) saveProviderKey(change providerKeyChange, edit func(scopeEdits) error) (ProviderConfig, error) {
	if s.workingDir == "" {
		return ProviderConfig{}, s.editScope(change.scope, edit)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var edits scopeEdits
	_, err := s.withScopeFilesLocked(change.scope, func(files scopeEdits) ([]string, error) {
		edits = files
		return nil, edit(files)
	})
	// NOTE: Discovery and shell expansion can outlast the file lock deadline.
	if err == nil {
		err = s.reloadLocked(context.Background(), edits, &change)
	}
	if err != nil {
		return ProviderConfig{}, err
	}
	if change.Key != "" {
		s.SignalAuthComplete(change.id)
	}
	provider, _ := s.Config().Providers.Get(change.id)
	return provider, nil
}
