package config

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/catwalk/pkg/embedded"
	"github.com/charmbracelet/x/etag"

	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

type syncer[T any] interface {
	Get(context.Context) (T, error)
}

var (
	providerOnce sync.Once
	providerList []catwalk.Provider
	providerErr  error
)

// file to cache provider data
func cachePathFor(name string) string {
	if angelaCache := os.Getenv("ANGELA_CACHE_DIR"); angelaCache != "" {
		return filepath.Join(angelaCache, name+".json")
	}

	// NOTE: PSEC allows atomic renames in private temp but can deny them
	// in redirected LocalAppData. Keep explicit cache and data overrides.
	if runtime.GOOS == "windows" && sandbox.Enforced() && os.Getenv("XDG_DATA_HOME") == "" {
		return filepath.Join(os.TempDir(), appName, name+".json")
	}
	return filepath.Join(GlobalDataDir(), name+".json")
}

func GlobalDataDir() string {
	xdgDataHome := os.Getenv("XDG_DATA_HOME")
	if xdgDataHome != "" {
		return filepath.Join(xdgDataHome, appName)
	}

	// return the path to the main data directory
	// for windows, it should be in `%LOCALAPPDATA%/angela/`
	// for linux and macOS, it should be in `$HOME/.local/share/angela/`
	if runtime.GOOS == "windows" {
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" {
			localAppData = filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local")
		}
		return filepath.Join(localAppData, appName)
	}

	// NOTE: Trusted config can override HOME after home.Dir was cached.
	return filepath.Join(cmp.Or(os.Getenv("HOME"), home.Dir()), ".local", "share", appName)
}

// UpdateProviders updates the Catwalk providers list from a specified source.
func UpdateProviders(pathOrURL string) error {
	var providers []catwalk.Provider
	pathOrURL = cmp.Or(pathOrURL, os.Getenv("CATWALK_URL"), defaultCatwalkURL)

	switch {
	case pathOrURL == "embedded":
		providers = embedded.GetAll()
	case strings.HasPrefix(pathOrURL, "http://") || strings.HasPrefix(pathOrURL, "https://"):
		var err error
		providers, err = catwalk.NewWithURL(pathOrURL).GetProviders(context.Background(), "")
		if err != nil {
			return fmt.Errorf("failed to fetch providers from Catwalk: %w", err)
		}
	default:
		content, err := os.ReadFile(pathOrURL)
		if err != nil {
			return fmt.Errorf("failed to read file: %w", err)
		}
		if err := json.Unmarshal(content, &providers); err != nil {
			return fmt.Errorf("failed to unmarshal provider data: %w", err)
		}
		if len(providers) == 0 {
			return fmt.Errorf("no providers found in the provided source")
		}
	}

	if err := newCache[[]catwalk.Provider](cachePathFor("providers")).Store(providers); err != nil {
		return fmt.Errorf("failed to save providers to cache: %w", err)
	}

	slog.Info("Providers updated successfully", "count", len(providers), "from", pathOrURL, "to", cachePathFor)
	return nil
}

var catwalkSyncer = &catwalkSync{}

// Providers returns the list of providers, taking into account cached results
// and whether or not auto update is enabled.
//
// It will:
// 1. if auto update is disabled, it'll return the embedded providers at the
// time of release.
// 2. load the cached providers
// 3. try to get the fresh list of providers, and return either this new list,
// the cached list, or the embedded list if all others fail.
//
// A returned error is advisory: it reports that the catalog could not be
// cached, or that an upstream returned nothing usable. It never means that no
// providers are available, so callers should surface it as a warning and keep
// using the returned list. A refresh that simply could not reach the network
// is not an error at all: the cached or embedded catalog is a sound answer, so
// those are logged and the fallback is returned.
func Providers(cfg *Config) ([]catwalk.Provider, error) {
	if cfg.Options.DisableDefaultProviders {
		return nil, nil
	}

	providerOnce.Do(func() {
		// The first call that needs the catalog decides whether to
		// refresh it.
		autoupdate := !cfg.Options.DisableProviderAutoUpdate

		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()

		catwalkURL := cmp.Or(os.Getenv("CATWALK_URL"), defaultCatwalkURL)
		client := catwalk.NewWithURL(catwalkURL)
		path := cachePathFor("providers")
		catwalkSyncer.Init(client, path, autoupdate)

		// A failure to refresh or cache the catalog is worth
		// reporting, but the syncer still hands back the cached or
		// embedded list. Dropping that would leave the user with no
		// providers at all over a transient disk or network problem.
		items, err := catwalkSyncer.Get(ctx)
		if err != nil {
			catwalkURL := fmt.Sprintf("%s/v2/providers", cmp.Or(os.Getenv("CATWALK_URL"), defaultCatwalkURL))
			providerErr = fmt.Errorf("Angela was unable to fetch an updated list of providers from %s. Consider setting ANGELA_DISABLE_PROVIDER_AUTO_UPDATE=1 to use the embedded providers bundled at the time of this Angela release. You can also update providers manually. For more info see angela update-providers --help.\n\nCause: %w", catwalkURL, err) //nolint:staticcheck
		}
		providerList = items
	})
	return providerList, providerErr
}

type cache[T any] struct {
	path string
}

func newCache[T any](path string) cache[T] {
	return cache[T]{path: path}
}

func (c cache[T]) Get() (T, string, error) {
	var v T
	data, err := os.ReadFile(c.path)
	if err != nil {
		return v, "", fmt.Errorf("failed to read provider cache file: %w", err)
	}

	if err := json.Unmarshal(data, &v); err != nil {
		return v, "", fmt.Errorf("failed to unmarshal provider data from cache: %w", err)
	}

	return v, etag.Of(data), nil
}

func (c cache[T]) Store(v T) error {
	slog.Info("Saving provider data to disk", "path", c.path)
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return fmt.Errorf("failed to create directory for provider cache: %w", err)
	}

	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("failed to marshal provider data: %w", err)
	}

	// Written through a temporary file and renamed into place. Several Angela
	// instances start independently and race to refresh this cache, and a
	// truncating write would let one of them read a half-written catalog and
	// silently fall back to the bundled copy.
	if err := fsext.WriteFileAtomic(c.path, data, 0o644); err != nil {
		return fmt.Errorf("failed to write provider data to cache: %w", err)
	}
	return nil
}
