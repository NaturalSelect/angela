package agent

import (
	"sync"

	"charm.land/fantasy"
)

// providerCache keeps the provider built for each model whose Responses
// continuation state has to outlive a turn. A provider holds its
// continuation chains and WebSocket connections itself, so building a new
// one every turn would throw them away. The zero value is ready to use.
type providerCache struct {
	mu      sync.Mutex
	entries map[providerCacheKey]cachedProvider
}

type providerCacheKey struct {
	providerID string
	modelID    string
	isSubAgent bool
}

type cachedProvider struct {
	fingerprint string
	provider    fantasy.Provider
}

// getOrBuild returns the provider kept for key while its fingerprint still
// matches. A changed fingerprint replaces the entry, so the cache never
// holds more than one provider per key. Building happens under the lock
// because it does no I/O and this keeps concurrent turns from building twice.
func (c *providerCache) getOrBuild(key providerCacheKey, fingerprint string, build func() (fantasy.Provider, error)) (fantasy.Provider, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if cached, ok := c.entries[key]; ok && cached.fingerprint == fingerprint {
		return cached.provider, nil
	}

	provider, err := build()
	if err != nil {
		return nil, err
	}
	if c.entries == nil {
		c.entries = make(map[providerCacheKey]cachedProvider)
	}
	c.entries[key] = cachedProvider{fingerprint: fingerprint, provider: provider}
	return provider, nil
}
