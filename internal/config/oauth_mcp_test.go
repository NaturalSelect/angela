package config

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/oauth"
)

func TestUpdateMCPOAuthComparesEntireRecord(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, second := oauthTestStore(dir), oauthTestStore(dir)
	binding := oauth.MCPBinding{ServerURL: "https://server.test"}
	saved := &oauth.Token{
		AccessToken: "same", RefreshToken: "grant", ExpiresAt: 100,
		Client: &oauth.OAuthClient{ClientID: "dynamic", TokenURL: "https://issuer.test/token"},
	}
	for _, change := range []func(*oauth.Token){
		func(t *oauth.Token) { t.RefreshToken = "rotated" },
		func(t *oauth.Token) { t.ExpiresAt++ },
		func(t *oauth.Token) { t.Client.ClientID = "new registration" },
	} {
		require.NoError(t, first.SaveMCPOAuth("shared", binding, saved))
		newer, err := second.LoadMCPOAuth("shared", binding)
		require.NoError(t, err)
		change(newer)
		require.NoError(t, second.SaveMCPOAuth("shared", binding, newer))
		for _, next := range []*oauth.Token{nil, {AccessToken: "stale refresh"}} {
			got, err := first.UpdateMCPOAuth(t.Context(), "shared", binding, saved, next)
			require.NoError(t, err)
			require.Equal(t, newer, got)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = first.UpdateMCPOAuth(ctx, "shared", binding, newer, saved)
		require.ErrorIs(t, err, context.Canceled)
		got, err := first.LoadMCPOAuth("shared", binding)
		require.NoError(t, err)
		require.Equal(t, newer, got)
		got, err = first.UpdateMCPOAuth(t.Context(), "shared", binding, newer, nil)
		require.NoError(t, err)
		require.Nil(t, got)
		got, err = second.UpdateMCPOAuth(t.Context(), "shared", binding, newer, saved)
		require.NoError(t, err)
		require.Nil(t, got, "an in-flight refresh must not resurrect deleted credentials")
	}
}
