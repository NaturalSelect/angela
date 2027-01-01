package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/lock"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/oauth/copilot"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

// NOTE: Reusing a rotating refresh token can revoke the whole token family.
func (s *ConfigStore) RefreshOAuthToken(ctx context.Context, _ Scope, providerID string) error {
	_, err, _ := s.refreshSF.Do(providerID, func() (any, error) {
		return nil, s.refreshOAuthTokenLocked(ctx, providerID)
	})
	return err
}

func (s *ConfigStore) refreshOAuthTokenLocked(ctx context.Context, providerID string) error {
	cfg := s.Config()
	if cfg == nil || cfg.Providers == nil {
		return fmt.Errorf("provider %s not found", providerID)
	}
	provider, exists := cfg.Providers.Get(providerID)
	if !exists {
		return fmt.Errorf("provider %s not found", providerID)
	}
	entry := provider.OAuthToken
	if entry == nil {
		return fmt.Errorf("provider %s does not have an OAuth token", providerID)
	}

	return s.refreshOAuthGrant(ctx, providerID, entry, true)
}

func (s *ConfigStore) refreshCopilotForDiscovery(ctx context.Context, candidate *Config, p ProviderConfig) error {
	entry := p.OAuthToken
	if entry == nil || !entry.IsExpired() {
		return nil
	}
	if entry.RefreshToken == "" {
		return errors.New("your Copilot credentials expired; sign in again")
	}

	// NOTE: Share disk locks without publishing to the store being reloaded.
	staged := ConfigStore{
		config:         candidate,
		execution:      s.execution,
		globalDataPath: s.globalDataPath,
		baseEnv:        s.baseEnv,
		exchangeToken:  s.exchangeToken,
	}
	// NOTE: Only initial Load can wait for a writer that may need writeMu.
	canWait := candidate == s.Config()
	if err := staged.refreshOAuthGrant(ctx, p.ID, entry, canWait); err != nil {
		return err
	}
	fresh, _ := staged.Config().Providers.Get(p.ID)
	if fresh.OAuthToken == nil || fresh.OAuthToken.IsExpired() {
		return errors.New("refreshing Copilot credentials did not return a usable access token")
	}
	candidate.Providers.Set(p.ID, fresh)
	return nil
}

func (s *ConfigStore) refreshOAuthGrant(ctx context.Context, providerID string, entry *oauth.Token, canWait bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var release func()
	var err error
	if canWait {
		lockCtx, cancel := context.WithTimeout(ctx, refreshLockDeadline)
		defer cancel()
		release, err = lock.File(lockCtx, s.refreshLockPath(providerID))
	} else {
		release, err = lock.TryFile(s.refreshLockPath(providerID))
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// NOTE: A peer may publish before releasing the lock. Serialize
		// read-only adoption with local logout.
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		disk, readErr := s.loadTokenFromDisk(ScopeGlobal, providerID)
		if readErr == nil && disk != nil && newerOAuthToken(providerID, disk, entry) && !disk.IsExpired() {
			return s.applyProviderOAuthLocked(ctx, providerID, disk, false)
		}
		return fmt.Errorf("acquire refresh lock for provider %s: %w", providerID, err)
	}
	defer release()

	// NOTE: Recheck after waiting or failing so a peer's logout always wins.
	var exchangeErr error
	for attempt := 0; attempt < 2; attempt++ {
		disk, err := s.loadTokenFromDisk(ScopeGlobal, providerID)
		if err != nil {
			return err
		}
		if disk == nil {
			return fmt.Errorf("provider %s no longer has a stored OAuth token", providerID)
		}
		if newerOAuthToken(providerID, disk, entry) {
			if !disk.IsExpired() {
				slog.Info("Adopting token refreshed by another session", "provider", providerID)
				return s.applyProviderOAuth(ctx, providerID, disk, false)
			}
			// NOTE: An expired peer token may hold the only valid refresh token.
			entry = disk
		} else if exchangeErr != nil {
			break
		}
		if err := s.EnsureOAuthProtection(); err != nil {
			return err
		}
		var token *oauth.Token
		token, exchangeErr = s.exchange(ctx, providerID, entry.RefreshToken)
		if exchangeErr == nil {
			return s.applyProviderOAuth(ctx, providerID, token, true)
		}
	}
	return fmt.Errorf("failed to refresh OAuth token for provider %s: %w", providerID, exchangeErr)
}

func newerOAuthToken(providerID string, disk, entry *oauth.Token) bool {
	if disk.AccessToken == entry.AccessToken && disk.RefreshToken == entry.RefreshToken {
		return false
	}
	if disk.RefreshToken == "" && entry.RefreshToken != "" {
		return false
	}
	// NOTE: A changed GitHub token means a new login regardless of expiry.
	if providerID == string(catwalk.InferenceProviderCopilot) && disk.RefreshToken != entry.RefreshToken {
		return true
	}
	return disk.ExpiresAt >= entry.ExpiresAt
}

// NOTE: Preserve errors.As without logging credentials from response bodies.
type oauthExchangeFailure struct{ cause error }

func (e oauthExchangeFailure) Error() string {
	var rejected *oauth.TokenExchangeError
	if errors.As(e.cause, &rejected) {
		return fmt.Sprintf("token exchange failed: HTTP %d", rejected.StatusCode)
	}
	return "token exchange failed"
}

func (e oauthExchangeFailure) Unwrap() error { return e.cause }

func (s *ConfigStore) exchange(ctx context.Context, providerID, refreshToken string) (*oauth.Token, error) {
	var token *oauth.Token
	var err error
	switch {
	case s.exchangeToken != nil:
		token, err = s.exchangeToken(ctx, providerID, refreshToken)
	case providerID == string(catwalk.InferenceProviderCopilot):
		token, err = copilot.RefreshToken(ctx, refreshToken)
	default:
		return nil, fmt.Errorf("OAuth refresh not supported for provider %s", providerID)
	}
	if err != nil {
		return nil, oauthExchangeFailure{err}
	}
	return token, nil
}

// NOTE: Only the provider lock spans the network exchange.
func (s *ConfigStore) withRefreshLock(ctx context.Context, providerID string, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lockCtx, cancel := context.WithTimeout(ctx, credentialWriteLockDeadline)
	defer cancel()
	release, err := lock.File(lockCtx, s.refreshLockPath(providerID))
	if err != nil {
		return fmt.Errorf("acquire refresh lock for provider %s: %w", providerID, err)
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

func (s *ConfigStore) refreshLockPath(providerID string) string {
	dir := s.LockDir()
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, url.PathEscape(providerID)+".refresh.lock")
	if s.execution != nil && sandbox.CheckStatePath(path) != nil {
		return ""
	}
	return path
}

const lockDirName = "locks"

// LockDir returns the machine-wide directory for cross-process lock files,
// or "" when the store has no global config path. It sits beside the global
// config, not in the per-project data directory, so instances started from
// different projects contend on the same files.
func (s *ConfigStore) LockDir() string {
	if s.globalDataPath == "" {
		return ""
	}
	dir := filepath.Join(filepath.Dir(s.globalDataPath), lockDirName)
	if s.execution != nil {
		if err := sandbox.EnsureStateDir(dir); err != nil {
			return ""
		}
		return dir
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	return dir
}

// NewTestStore creates a ConfigStore for testing purposes.
func NewTestStore(cfg *Config, loadedPaths ...string) *ConfigStore {
	return &ConfigStore{
		config:          cfg,
		loadedPaths:     loadedPaths,
		resolver:        NewShellVariableResolver(env.New()),
		envOnlyResolver: NewEnvOnlyVariableResolver(env.New()),
	}
}

// NOTE: An unresolved key template can be absent from the provider table.
func (s *ConfigStore) hasCopilotKey() (bool, error) {
	if cfg := s.Config(); cfg != nil && cfg.Providers != nil {
		if p, ok := cfg.Providers.Get(string(catwalk.InferenceProviderCopilot)); ok && (p.OAuthToken != nil || p.APIKey != "") {
			return true, nil
		}
	}
	var layers configLayers
	for _, path := range newConfigStack(s.globalDataPath, "").global {
		data, err := readConfigFile(path)
		if err != nil {
			return false, err
		}
		if !json.Valid(data) {
			return false, fmt.Errorf("invalid JSON in config file %s", path)
		}
		data, err = layers.prepareLayer(path, data)
		if err != nil {
			return false, err
		}
		if gjson.GetBytes(data, configFieldPath(data, "providers.copilot.api_key")).Str != "" {
			return true, nil
		}
	}
	return false, nil
}

// NOTE: Missing or rejected editor credentials allow device login.
func (s *ConfigStore) ImportCopilot(ctx context.Context) (bool, error) {
	return s.importCopilot(ctx, false)
}

// NOTE: Only explicit login may replace existing credentials.
func (s *ConfigStore) LoginCopilotFromDisk(ctx context.Context) (bool, error) {
	return s.importCopilot(ctx, true)
}

func (s *ConfigStore) importCopilot(ctx context.Context, explicit bool) (bool, error) {
	id := string(catwalk.InferenceProviderCopilot)
	var imported bool
	err := s.withRefreshLock(ctx, id, func() error {
		if !explicit {
			configured, err := s.hasCopilotKey()
			if err != nil || configured {
				return err
			}
		}
		stored, err := s.loadTokenFromDisk(ScopeGlobal, id)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if stored != nil && !explicit {
			if err := s.applyProviderOAuth(ctx, id, stored, false); err != nil {
				return err
			}
			imported = true
			return nil
		}
		if err := s.EnsureOAuthProtection(); err != nil {
			return err
		}
		githubToken, found := copilot.RefreshTokenFromDisk()
		if !found || githubToken == "" {
			return nil
		}
		if err := s.EnsureOAuthProtection(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := s.exchange(ctx, id, githubToken)
		// NOTE: Dismissal can race a successful exchange.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			var rejected *oauth.TokenExchangeError
			if errors.Is(err, copilot.ErrNotAvailable) || (errors.As(err, &rejected) && rejected.IsRefreshTokenRevoked()) {
				return nil
			}
			return fmt.Errorf("import GitHub Copilot token: %w", err)
		}
		if err := s.loginProviderLocked(ctx, id, token); err != nil {
			return err
		}
		imported = true
		return nil
	})
	return imported, err
}
