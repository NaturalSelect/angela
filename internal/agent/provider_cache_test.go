package agent

import (
	"errors"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

type stubProvider struct {
	fantasy.Provider
}

func countingBuild(builds *int) func() (fantasy.Provider, error) {
	return func() (fantasy.Provider, error) {
		*builds++
		return &stubProvider{}, nil
	}
}

func TestProviderCacheReturnsTheSameProviderForTheSameFingerprint(t *testing.T) {
	t.Parallel()

	var cache providerCache
	var builds int
	key := providerCacheKey{providerID: "p", modelID: "m"}

	first, err := cache.getOrBuild(key, "a", countingBuild(&builds))
	require.NoError(t, err)
	second, err := cache.getOrBuild(key, "a", countingBuild(&builds))
	require.NoError(t, err)

	require.Same(t, first, second)
	require.Equal(t, 1, builds)
}

func TestProviderCacheReplacesTheEntryWhenTheFingerprintChanges(t *testing.T) {
	t.Parallel()

	var cache providerCache
	var builds int
	key := providerCacheKey{providerID: "p", modelID: "m"}

	first, err := cache.getOrBuild(key, "a", countingBuild(&builds))
	require.NoError(t, err)
	second, err := cache.getOrBuild(key, "b", countingBuild(&builds))
	require.NoError(t, err)
	third, err := cache.getOrBuild(key, "b", countingBuild(&builds))
	require.NoError(t, err)

	require.NotSame(t, first, second)
	require.Same(t, second, third)
	require.Equal(t, 2, builds)
	require.Len(t, cache.entries, 1)
}

func TestProviderCacheDoesNotKeepAFailedBuild(t *testing.T) {
	t.Parallel()

	var cache providerCache
	key := providerCacheKey{providerID: "p", modelID: "m"}

	_, err := cache.getOrBuild(key, "a", func() (fantasy.Provider, error) { return nil, errors.New("boom") })
	require.ErrorContains(t, err, "boom")
	require.Empty(t, cache.entries)

	var builds int
	_, err = cache.getOrBuild(key, "a", countingBuild(&builds))
	require.NoError(t, err)
	require.Equal(t, 1, builds)
}

func TestProviderCacheKeepsSubAgentsAndModelsApart(t *testing.T) {
	t.Parallel()

	var cache providerCache
	var builds int
	keys := []providerCacheKey{
		{providerID: "p", modelID: "m"},
		{providerID: "p", modelID: "m", isSubAgent: true},
		{providerID: "p", modelID: "other"},
	}

	providers := make([]fantasy.Provider, len(keys))
	for i, key := range keys {
		var err error
		providers[i], err = cache.getOrBuild(key, "a", countingBuild(&builds))
		require.NoError(t, err)
	}

	require.Equal(t, len(keys), builds)
	require.NotSame(t, providers[0], providers[1])
	require.NotSame(t, providers[0], providers[2])
}

func TestProviderCacheBuildsOnceUnderConcurrentTurns(t *testing.T) {
	t.Parallel()

	var cache providerCache
	var builds int
	key := providerCacheKey{providerID: "p", modelID: "m"}

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_, err := cache.getOrBuild(key, "a", countingBuild(&builds))
			require.NoError(t, err)
		})
	}
	wg.Wait()

	require.Equal(t, 1, builds)
}
