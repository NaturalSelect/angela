package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

// refreshTokenIfExpired proactively refreshes the OAuth token if it has expired.
func (c *coordinator) refreshTokenIfExpired(ctx context.Context, providerCfg config.ProviderConfig) error {
	if providerCfg.OAuthToken == nil || !providerCfg.OAuthToken.IsExpired() {
		return nil
	}
	slog.Debug("Token needs to be refreshed", "provider", providerCfg.ID)
	return c.refreshOAuth2Token(ctx, providerCfg)
}

// retryAfterUnauthorized attempts to refresh credentials after an auth error
// and returns nil if the request should be retried. For OAuth providers whose
// refresh token is revoked, and for Bedrock providers whose AWS SSO session
// has expired, it triggers interactive re-authentication and blocks until the
// user completes it (or the context is cancelled).
func (c *coordinator) retryAfterUnauthorized(ctx context.Context, providerCfg config.ProviderConfig) error {
	switch {
	case providerCfg.OAuthToken != nil:
		slog.Debug("Received 401. Refreshing token and retrying", "provider", providerCfg.ID)
		if err := c.refreshOAuth2Token(ctx, providerCfg); err != nil {
			// If the refresh token was revoked, trigger interactive
			// re-auth and wait for the user to complete it.
			var exchangeErr *oauth.TokenExchangeError
			if c.notify != nil && errors.As(err, &exchangeErr) && exchangeErr.IsRefreshTokenRevoked() {
				slog.Info("Refresh token revoked, waiting for re-authentication", "provider", providerCfg.ID)
				// Read the generation before publishing: the user can
				// finish authenticating before the wait starts, and
				// that completion must still count.
				since := c.cfg.AuthGeneration(providerCfg.ID)
				c.notify.Publish(pubsub.CreatedEvent, notify.Notification{
					Type:       notify.TypeReAuthenticate,
					ProviderID: providerCfg.ID,
				})
				return c.waitForInteractiveReauth(ctx, providerCfg.ID, since)
			}
			return err
		}
		return nil
	case providerCfg.AWSAuthRefresh != "":
		return c.refreshAWSCredentials(ctx, providerCfg)
	case strings.Contains(providerCfg.APIKeyTemplate, "$"):
		slog.Debug("Received 401. Refreshing API Key template and retrying", "provider", providerCfg.ID)
		return c.refreshApiKeyTemplate(ctx, providerCfg)
	default:
		return nil
	}
}

// errNoInteractiveAuth is returned by an OnAuthRefresh callback when a
// provider needs interactive re-authentication but no notifier is available
// to drive it (e.g. headless runs). Returning it surfaces the original auth
// error rather than retrying.
var errNoInteractiveAuth = errors.New("interactive authentication unavailable")

type requestBoundAuthKey struct{}

func interactiveAuthContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// NOTE: Browser login may outlive a turn, but not a translation job.
	if ctx.Value(requestBoundAuthKey{}) == nil {
		ctx = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(ctx, 5*time.Minute)
}

// waitForInteractiveReauth blocks until interactive re-authentication for the
// provider completes (signalled via SignalAuthComplete) or the context is
// cancelled, then rebuilds models so the next attempt picks up fresh
// credentials. Returns nil when the caller should retry.
func (c *coordinator) waitForInteractiveReauth(ctx context.Context, providerID string, since uint64) error {
	waitCtx, waitCancel := interactiveAuthContext(ctx)
	defer waitCancel()
	slog.Info("Blocking on WaitForTokenChangeSince", "provider", providerID)
	if waitErr := c.cfg.WaitForTokenChangeSince(waitCtx, providerID, since); waitErr != nil {
		slog.Info("WaitForTokenChangeSince returned error", "provider", providerID, "error", waitErr)
		return waitErr
	}
	// If the original context was cancelled during the wait, fantasy's retry
	// would fail immediately, so surface the cancellation instead.
	if ctx.Err() != nil {
		slog.Warn("Original context cancelled during auth wait, cannot retry",
			"provider", providerID, "ctx_err", ctx.Err())
		return ctx.Err()
	}
	// Reconcile the dispatch table; the in-flight turn picks up the new
	// credentials through its own model rebuild on retry.
	if updateErr := c.UpdateModels(waitCtx); updateErr != nil {
		slog.Error("Failed to update models after re-authentication", "error", updateErr)
		return updateErr
	}
	slog.Info("Reconciled after re-authentication, returning nil to retry", "provider", providerID)
	return nil
}

// isUnauthorized reports whether err is an HTTP 401 from a provider.
func isUnauthorized(err error) bool {
	var providerErr *fantasy.ProviderError
	return errors.As(err, &providerErr) && providerErr.StatusCode == http.StatusUnauthorized
}

// makeAuthRefreshCallback returns an OnAuthRefresh callback for fantasy that
// delegates to the coordinator's existing credential refresh logic. Returns
// nil if no refresh mechanism is configured for the provider.
func (c *coordinator) makeAuthRefreshCallback(providerCfg config.ProviderConfig) func(context.Context, *fantasy.ProviderError) error {
	if providerCfg.OAuthToken == nil &&
		!strings.Contains(providerCfg.APIKeyTemplate, "$") &&
		providerCfg.AWSAuthRefresh == "" {
		return nil
	}
	if providerCfg.OAuthToken == nil && providerCfg.AWSAuthRefresh == "" {
		var pending atomic.Pointer[apiKeyRefresh]
		pending.Store(c.pendingKeyRefresh(providerCfg))
		return func(ctx context.Context, _ *fantasy.ProviderError) error {
			refresh := pending.Load()
			err := c.refreshProviderKey(ctx, refresh)
			// NOTE: Delayed peers keep their generation.
			if !errors.Is(err, errProviderChanged) {
				pending.CompareAndSwap(refresh, refresh.next)
			}
			return err
		}
	}
	return func(ctx context.Context, _ *fantasy.ProviderError) error {
		return c.retryAfterUnauthorized(ctx, providerCfg)
	}
}

func (c *coordinator) refreshOAuth2Token(ctx context.Context, providerCfg config.ProviderConfig) error {
	if err := c.cfg.RefreshOAuthToken(ctx, config.ScopeGlobal, providerCfg.ID); err != nil {
		slog.Error("Failed to refresh OAuth token after 401 error", "provider", providerCfg.ID, "error", err)
		return err
	}
	if err := c.UpdateModels(ctx); err != nil {
		return err
	}
	return nil
}

var errProviderChanged = errors.New("provider configuration changed during credential resolution")

// NOTE: Resolver lookup waits for reload to publish the environment and
// provider map. Command expansion can outlast another reload.
func providerKeyResolver(store *config.ConfigStore, snapshot *config.Config, id string) config.VariableResolver {
	resolver := store.ProviderFieldResolver(id, "api_key")
	if store.Config().Providers != snapshot.Providers {
		return nil
	}
	return resolver
}

func resolveProviderKey(store *config.ConfigStore, snapshot *config.Config, provider config.ProviderConfig) (string, error) {
	resolver := providerKeyResolver(store, snapshot, provider.ID)
	if resolver == nil {
		return "", errProviderChanged
	}
	key, err := provider.ResolveAPIKey(resolver)
	if providerKeyResolver(store, snapshot, provider.ID) == nil {
		return "", errProviderChanged
	}
	return key, err
}

func (c *coordinator) refreshApiKeyTemplate(ctx context.Context, previous config.ProviderConfig) error {
	return c.refreshProviderKey(ctx, c.pendingKeyRefresh(previous))
}

type apiKeyRetryContext struct{}

type apiKeyRetry struct {
	refresh *apiKeyRefresh
}

type apiKeyRefresh struct {
	snapshot *config.Config
	provider config.ProviderConfig
	once     sync.Once
	next     *apiKeyRefresh
	key      string
	err      error
}

func (r *apiKeyRefresh) matches(snapshot *config.Config, provider config.ProviderConfig) bool {
	return r.snapshot.Providers == snapshot.Providers && reflect.DeepEqual(r.provider, provider)
}

func (r *apiKeyRefresh) current(store *config.ConfigStore) bool {
	snapshot := store.Config()
	provider, ok := snapshot.Providers.Get(r.provider.ID)
	return ok && !provider.Disable && provider.OAuthToken == nil && provider.AWSAuthRefresh == "" && r.matches(snapshot, provider)
}

// NOTE: Join at dispatch, not on the 401. A second session may see its
// rejection after the first session has already finished refreshing.
func (c *coordinator) pendingKeyRefresh(provider config.ProviderConfig) *apiKeyRefresh {
	c.keyRefreshMu.Lock()
	defer c.keyRefreshMu.Unlock()
	snapshot := c.cfg.Config()
	if pending := c.keyRefreshes[provider.ID]; pending != nil && pending.matches(snapshot, provider) {
		return pending
	}
	if c.keyRefreshes == nil {
		c.keyRefreshes = make(map[string]*apiKeyRefresh)
	}
	pending := &apiKeyRefresh{snapshot: snapshot, provider: provider}
	c.keyRefreshes[provider.ID] = pending
	return pending
}

func (c *coordinator) refreshProviderKey(ctx context.Context, refresh *apiKeyRefresh) error {
	if !refresh.current(c.cfg) {
		return errProviderChanged
	}
	refresh.once.Do(func() {
		// NOTE: Rejected peers share the next refresh too.
		refresh.next = &apiKeyRefresh{snapshot: refresh.snapshot, provider: refresh.provider}
		provider := refresh.provider
		provider.APIKey = provider.APIKeyTemplate
		refresh.key, refresh.err = resolveProviderKey(c.cfg, refresh.snapshot, provider)

		// NOTE: New turns must not reuse this retry's credential.
		c.keyRefreshMu.Lock()
		if c.keyRefreshes[provider.ID] == refresh {
			delete(c.keyRefreshes, provider.ID)
		}
		c.keyRefreshMu.Unlock()
	})
	if !refresh.current(c.cfg) {
		return errProviderChanged
	}
	if refresh.err != nil {
		return refresh.err
	}
	if retry, ok := ctx.Value(apiKeyRetryContext{}).(*apiKeyRetry); ok {
		retry.refresh = refresh
	}
	return nil
}
