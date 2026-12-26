package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/lock"
	"github.com/NaturalSelect/angela/internal/oauth"
)

// NOTE: Simulate a peer rotating the credential in the global sidecar.
func writeTokenToDisk(t *testing.T, path string, token *oauth.Token) {
	t.Helper()
	data, err := json.Marshal(map[string]map[string]*oauth.Token{"providers": {"acme": token}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), ".oauth.json"), data, 0o600))
}

const acmeBaseURL = "https://acme.example.test/v1"

// NOTE: Independent stores share a file lock just like separate processes.
func newRefreshTestStore(t *testing.T, configPath string, exchange func(ctx context.Context, providerID, refreshToken string) (*oauth.Token, error)) *ConfigStore {
	t.Helper()

	expired := &oauth.Token{
		AccessToken:  "at0",
		RefreshToken: "rt0",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(-time.Hour).Unix(),
	}
	writeTokenToDisk(t, configPath, expired)

	providers := csync.NewMap[string, ProviderConfig]()
	providers.Set("acme", ProviderConfig{
		ID:         "acme",
		Name:       "Acme",
		BaseURL:    acmeBaseURL,
		Models:     []ProviderModel{{Model: catwalk.Model{ID: "acme-model", Name: "Acme Model"}}},
		APIKey:     expired.AccessToken,
		OAuthToken: expired,
	})

	return &ConfigStore{
		config:         &Config{Providers: providers},
		globalDataPath: configPath,
		workingDir:     filepath.Dir(configPath),
		exchangeToken:  exchange,
	}
}

// TestRefreshOAuthToken_InProcessSingleFlight verifies that a storm of
// concurrent refresh calls for the same provider collapses into a single
// token exchange.
func TestRefreshOAuthToken_InProcessSingleFlight(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "angela.json")

	var exchanges atomic.Int64
	store := newRefreshTestStore(t, configPath, func(ctx context.Context, providerID, refreshToken string) (*oauth.Token, error) {
		exchanges.Add(1)
		time.Sleep(50 * time.Millisecond) // hold the flight open so peers join
		return &oauth.Token{
			AccessToken:  "at1",
			RefreshToken: "rt1",
			ExpiresIn:    3600,
			ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		}, nil
	})

	const goroutines = 20
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, goroutines)
	for range goroutines {
		wg.Go(func() {
			<-start
			errs <- store.RefreshOAuthToken(context.Background(), ScopeGlobal, "acme")
		})
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int64(1), exchanges.Load(), "concurrent refreshes should collapse into one exchange")

	pc, ok := store.config.Providers.Get("acme")
	require.True(t, ok)
	require.Equal(t, "at1", pc.OAuthToken.AccessToken)
	require.Equal(t, "rt1", pc.OAuthToken.RefreshToken)
	disk, err := store.loadTokenFromDisk(ScopeGlobal, "acme")
	require.NoError(t, err)
	require.Equal(t, pc.OAuthToken, disk)
	require.NoFileExists(t, configPath)
}

// TestRefreshOAuthToken_CrossProcessAdopt verifies that when two instances
// share a credential, only one performs the token exchange and the other
// adopts the rotated token from disk rather than reusing the consumed
// refresh token. The fake exchange models a rotating provider: reusing a
// refresh token it has already rotated returns an error, so a second
// exchange would be observable as a failure.
func TestRefreshOAuthToken_CrossProcessAdopt(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "angela.json")

	var (
		mu          sync.Mutex
		current     = "rt0" // the only refresh token the server will accept
		exchanges   atomic.Int64
		reuseErrors atomic.Int64
	)
	exchange := func(ctx context.Context, providerID, refreshToken string) (*oauth.Token, error) {
		mu.Lock()
		defer mu.Unlock()
		if refreshToken != current {
			reuseErrors.Add(1)
			return nil, fmt.Errorf("refresh token revoked")
		}
		exchanges.Add(1)
		time.Sleep(50 * time.Millisecond) // hold the lock so the peer must wait
		current = "rt1"
		return &oauth.Token{
			AccessToken:  "at1",
			RefreshToken: "rt1",
			ExpiresIn:    3600,
			ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		}, nil
	}

	// Two stores sharing the same config file and refresh lock = two
	// "processes".
	a := newRefreshTestStore(t, configPath, exchange)
	b := newRefreshTestStore(t, configPath, exchange)

	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, s := range []*ConfigStore{a, b} {
		wg.Go(func() {
			<-start
			errs <- s.RefreshOAuthToken(context.Background(), ScopeGlobal, "acme")
		})
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	require.Equal(t, int64(1), exchanges.Load(), "only one instance should exchange")
	require.Equal(t, int64(0), reuseErrors.Load(), "no instance should reuse a rotated refresh token")

	// Both instances converge on the rotated token.
	for name, s := range map[string]*ConfigStore{"a": a, "b": b} {
		pc, ok := s.config.Providers.Get("acme")
		require.True(t, ok, name)
		require.Equal(t, "at1", pc.OAuthToken.AccessToken, name)
		require.Equal(t, "rt1", pc.OAuthToken.RefreshToken, name)
	}
}

// rotatingExchange models a provider that rotates refresh tokens and
// revokes the previous one: presenting anything other than the currently
// live refresh token fails the way a real reuse-detecting server would.
// Tokens are handed out as at<n>/rt<n> starting at next. The returned
// counters report successful exchanges and reuse attempts.
func rotatingExchange(live string, next int) (exchange func(ctx context.Context, providerID, refreshToken string) (*oauth.Token, error), exchanges, reuse *atomic.Int64) {
	var (
		mu        sync.Mutex
		exchanged atomic.Int64
		reused    atomic.Int64
	)
	return func(ctx context.Context, providerID, refreshToken string) (*oauth.Token, error) {
		mu.Lock()
		defer mu.Unlock()
		if refreshToken != live {
			reused.Add(1)
			return nil, &oauth.TokenExchangeError{StatusCode: 400, Body: `{"error":"invalid_grant"}`}
		}
		exchanged.Add(1)
		token := &oauth.Token{
			AccessToken:  fmt.Sprintf("at%d", next),
			RefreshToken: fmt.Sprintf("rt%d", next),
			ExpiresIn:    3600,
			ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		}
		live = token.RefreshToken
		next++
		return token, nil
	}, &exchanged, &reused
}

// TestRefreshOAuthToken_StalePeerBorrowsRotatedRefreshToken covers the
// instance that has been idle while a peer rotated the credential several
// times. Its own refresh token is long dead, and the token on disk has
// itself aged out, so there is nothing to adopt outright. The stale
// instance must still recover by exchanging with the refresh token from
// disk rather than presenting its own revoked one, which would revoke the
// whole token family and force the user to log in again.
func TestRefreshOAuthToken_StalePeerBorrowsRotatedRefreshToken(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "angela.json")
	exchange, exchanges, reuse := rotatingExchange("rt3", 4)
	store := newRefreshTestStore(t, configPath, exchange)

	// Disk holds the peer's third rotation, whose access token has also
	// expired. In memory we are still back on the original credential.
	writeTokenToDisk(t, configPath, &oauth.Token{
		AccessToken:  "at3",
		RefreshToken: "rt3",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(-time.Minute).Unix(),
	})

	require.NoError(t, store.RefreshOAuthToken(context.Background(), ScopeGlobal, "acme"))
	require.Equal(t, int64(1), exchanges.Load())
	require.Equal(t, int64(0), reuse.Load(), "must not present its own revoked refresh token")

	pc, ok := store.config.Providers.Get("acme")
	require.True(t, ok)
	require.Equal(t, "at4", pc.OAuthToken.AccessToken)
	require.Equal(t, "rt4", pc.OAuthToken.RefreshToken)
	require.Equal(t, "at4", pc.APIKey)
}

// TestRefreshOAuthToken_AdoptsFresherDiskToken verifies that an instance
// whose in-memory credential has aged out adopts a peer's still-valid
// token from disk without spending an exchange at all.
func TestRefreshOAuthToken_AdoptsFresherDiskToken(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "angela.json")
	exchange, exchanges, _ := rotatingExchange("rt9", 10)
	store := newRefreshTestStore(t, configPath, exchange)

	writeTokenToDisk(t, configPath, &oauth.Token{
		AccessToken:  "at9",
		RefreshToken: "rt9",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	})

	require.NoError(t, store.RefreshOAuthToken(context.Background(), ScopeGlobal, "acme"))
	require.Equal(t, int64(0), exchanges.Load(), "a usable peer token needs no exchange")

	pc, ok := store.config.Providers.Get("acme")
	require.True(t, ok)
	require.Equal(t, "at9", pc.OAuthToken.AccessToken)
	require.Equal(t, "at9", pc.APIKey)
}

func TestRefreshOAuthToken_PeerStillHoldsLock(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"published", "expired", "missing refresh", "logged out", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "angela.json")
				store := newRefreshTestStore(t, path, func(context.Context, string, string) (*oauth.Token, error) {
					t.Error("must not exchange without the refresh lock")
					return nil, errors.New("unexpected exchange")
				})
				before := store.Config()
				release, err := lock.File(t.Context(), store.refreshLockPath("acme"))
				require.NoError(t, err)
				defer release()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- store.RefreshOAuthToken(ctx, ScopeGlobal, "acme") }()
				synctest.Wait()

				peer := &oauth.Token{AccessToken: "at1", RefreshToken: "rt1", ExpiresAt: time.Now().Add(time.Hour).Unix()}
				switch mode {
				case "expired":
					peer.ExpiresAt = time.Now().Add(-time.Minute).Unix()
				case "missing refresh":
					peer.RefreshToken = ""
				case "logged out":
					peer = nil
				}
				if peer == nil {
					require.NoError(t, os.Remove(filepath.Join(dir, ".oauth.json")))
				} else {
					writeTokenToDisk(t, path, peer)
				}
				if mode == "canceled" {
					cancel()
				}
				err = <-done
				if mode == "published" {
					require.NoError(t, err)
					pc, ok := store.Config().Providers.Get("acme")
					require.True(t, ok)
					require.Equal(t, peer, pc.OAuthToken)
					require.Equal(t, peer.AccessToken, pc.APIKey)
				} else {
					require.Error(t, err)
					if mode == "canceled" {
						require.ErrorIs(t, err, context.Canceled)
					}
					require.Same(t, before, store.Config())
				}
				disk, err := store.loadTokenFromDisk(ScopeGlobal, "acme")
				require.NoError(t, err)
				require.Equal(t, peer, disk)
				require.NoFileExists(t, filepath.Join(dir, ".gitignore"))
			})
		})
	}
}

// TestRefreshOAuthToken_IgnoresOlderDiskToken guards against walking
// backwards: a config file holding an older credential than the one we
// already have must not be adopted or borrowed from.
func TestRefreshOAuthToken_IgnoresOlderDiskToken(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "angela.json")
	exchange, exchanges, reuse := rotatingExchange("rt0", 1)
	store := newRefreshTestStore(t, configPath, exchange)

	writeTokenToDisk(t, configPath, &oauth.Token{
		AccessToken:  "ancient",
		RefreshToken: "ancient-rt",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(-24 * time.Hour).Unix(),
	})

	require.NoError(t, store.RefreshOAuthToken(context.Background(), ScopeGlobal, "acme"))
	require.Equal(t, int64(1), exchanges.Load())
	require.Equal(t, int64(0), reuse.Load())

	pc, ok := store.config.Providers.Get("acme")
	require.True(t, ok)
	require.Equal(t, "rt1", pc.OAuthToken.RefreshToken)
}

func TestRefreshOAuthToken_RedactsExchangeFailure(t *testing.T) {
	t.Parallel()

	rejected := &oauth.TokenExchangeError{StatusCode: 400, Body: `{"error":"invalid_grant","detail":"sensitive"}`}
	store := newRefreshTestStore(t, filepath.Join(t.TempDir(), "angela.json"), func(context.Context, string, string) (*oauth.Token, error) {
		return nil, rejected
	})
	err := store.RefreshOAuthToken(t.Context(), ScopeGlobal, "acme")
	require.ErrorIs(t, err, rejected)
	require.NotContains(t, err.Error(), "sensitive")
	var exchangeErr *oauth.TokenExchangeError
	require.ErrorAs(t, err, &exchangeErr)
	require.True(t, exchangeErr.IsRefreshTokenRevoked())
}

func TestRefreshOAuthToken_RechecksPeerAfterFailure(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"adopt", "retry", "blocked retry"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "angela.json")
			expires := time.Now().Add(-time.Minute)
			if mode == "adopt" {
				expires = time.Now().Add(time.Hour)
			}
			peer := &oauth.Token{AccessToken: "peer", RefreshToken: "rt2", ExpiresAt: expires.Unix()}
			var calls []string
			store := newRefreshTestStore(t, path, func(_ context.Context, _, refresh string) (*oauth.Token, error) {
				calls = append(calls, refresh)
				if len(calls) == 1 {
					writeTokenToDisk(t, path, peer)
					if mode == "blocked retry" {
						blockOAuthProtection(t, dir)
					}
					return nil, errors.New("exchange failed")
				}
				return &oauth.Token{AccessToken: "retry", RefreshToken: "rt3"}, nil
			})
			before := store.Config()
			err := store.RefreshOAuthToken(t.Context(), ScopeGlobal, "acme")
			if mode == "blocked retry" {
				require.Error(t, err)
				require.Same(t, before, store.Config())
				require.Equal(t, []string{"rt0"}, calls)
				return
			}
			require.NoError(t, err)
			pc, ok := store.Config().Providers.Get("acme")
			require.True(t, ok)
			if mode == "adopt" {
				require.Equal(t, []string{"rt0"}, calls)
				require.Equal(t, peer, pc.OAuthToken)
			} else {
				require.Equal(t, []string{"rt0", "rt2"}, calls)
				require.Equal(t, "retry", pc.APIKey)
			}
		})
	}
}

func TestRefreshOAuthToken_NoFallbackOrPartialPublication(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"logged out", "corrupt", "unprotected", "protection lost", "save failed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, ".oauth.json")
			calls := 0
			store := newRefreshTestStore(t, filepath.Join(dir, "angela.json"), func(context.Context, string, string) (*oauth.Token, error) {
				calls++
				switch mode {
				case "protection lost":
					blockOAuthProtection(t, dir)
				case "save failed":
					require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
				}
				return &oauth.Token{AccessToken: "not-published"}, nil
			})
			before := store.Config()
			wantCalls := 0
			switch mode {
			case "logged out":
				require.NoError(t, os.Remove(path))
			case "corrupt":
				require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
			case "unprotected":
				blockOAuthProtection(t, dir)
			default:
				wantCalls = 1
			}
			require.Error(t, store.RefreshOAuthToken(t.Context(), ScopeGlobal, "acme"))
			require.Equal(t, wantCalls, calls)
			require.Same(t, before, store.Config())
			pc, _ := before.Providers.Get("acme")
			require.Equal(t, "at0", pc.APIKey)
			require.NoFileExists(t, store.globalDataPath)
			if mode == "logged out" {
				require.NoFileExists(t, path)
			}
		})
	}
}

func TestRefreshOAuthToken_MergesLatestSnapshotAfterExchange(t *testing.T) {
	t.Parallel()

	var store *ConfigStore
	path := filepath.Join(t.TempDir(), "angela.json")
	store = newRefreshTestStore(t, path, func(context.Context, string, string) (*oauth.Token, error) {
		// NOTE: Simulate a reload and an unrelated sidecar edit during I/O.
		require.True(t, store.writeMu.TryLock())
		cfg, pc, err := store.providerForWriteLocked("acme")
		require.NoError(t, err)
		pc.Name = "updated"
		cfg.Providers.Set("acme", pc)
		cfg.Providers.Set("other", ProviderConfig{ID: "other"})
		store.setConfig(cfg)
		store.writeMu.Unlock()
		require.True(t, store.mu.TryLock())
		store.mu.Unlock()
		require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "other", &oauth.Token{AccessToken: "other"}))
		return &oauth.Token{AccessToken: "rotated"}, nil
	})
	before := store.Config()
	require.NoError(t, store.RefreshOAuthToken(t.Context(), ScopeGlobal, "acme"))
	original, _ := before.Providers.Get("acme")
	require.Equal(t, "Acme", original.Name)
	require.Equal(t, "at0", original.APIKey)
	pc, _ := store.Config().Providers.Get("acme")
	require.Equal(t, "updated", pc.Name)
	require.Equal(t, "rotated", pc.APIKey)
	other, ok := store.Config().Providers.Get("other")
	require.True(t, ok)
	disk, err := store.loadTokenFromDisk(ScopeGlobal, "other")
	require.NoError(t, err)
	require.Equal(t, other.OAuthToken, disk)
}
