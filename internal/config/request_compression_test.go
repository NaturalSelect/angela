package config

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestProviderRequestCompressionReplacesAcrossLayers pins that the
// highest-priority layer naming request_compression replaces it whole.
func TestProviderRequestCompressionReplacesAcrossLayers(t *testing.T) {
	t.Parallel()

	t.Run("a higher layer does not inherit the lower layer's level", func(t *testing.T) {
		t.Parallel()
		paths := writeLayers(
			t,
			`{"providers": {"gw": {"type": "anthropic", "request_compression": {"encoding": "br", "level": "11"}}}}`,
			`{"providers": {"gw": {"request_compression": {"encoding": "gzip"}}}}`,
		)

		cfg, _, _, err := loadFromConfigPaths(context.Background(), paths)
		require.NoError(t, err)

		gw, ok := cfg.Providers.Get("gw")
		require.True(t, ok)
		require.Equal(t, &RequestCompression{Encoding: RequestEncodingGzip}, gw.RequestCompression)
		require.EqualValues(t, "anthropic", gw.Type, "other provider fields still merge")
	})

	t.Run("a lower layer's setting survives when no higher layer names it", func(t *testing.T) {
		t.Parallel()
		paths := writeLayers(
			t,
			`{"providers": {"gw": {"request_compression": {"encoding": "br", "level": "6"}}}}`,
			`{"providers": {"gw": {"base_url": "https://example.test/v1"}}}`,
		)

		cfg, _, _, err := loadFromConfigPaths(context.Background(), paths)
		require.NoError(t, err)

		gw, ok := cfg.Providers.Get("gw")
		require.True(t, ok)
		require.Equal(t, &RequestCompression{Encoding: RequestEncodingBrotli, Level: "6"}, gw.RequestCompression)
		require.Equal(t, "https://example.test/v1", gw.BaseURL)
	})

	t.Run("a provider that never names it stays uncompressed", func(t *testing.T) {
		t.Parallel()
		paths := writeLayers(
			t,
			`{"providers": {"gw": {"request_compression": {"encoding": "br"}}, "other": {"base_url": "https://other.test"}}}`,
		)

		cfg, _, _, err := loadFromConfigPaths(context.Background(), paths)
		require.NoError(t, err)

		other, ok := cfg.Providers.Get("other")
		require.True(t, ok)
		require.Nil(t, other.RequestCompression)
	})

	t.Run("a malformed value is reported with the provider it belongs to", func(t *testing.T) {
		t.Parallel()
		paths := writeLayers(t, `{"providers": {"gw": {"request_compression": "br"}}}`)

		_, _, _, err := loadFromConfigPaths(context.Background(), paths)
		require.ErrorContains(t, err, `provider "gw": invalid request_compression`)
	})
}
