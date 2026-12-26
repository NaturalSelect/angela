package copilot

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/oauth"
)

type tokenTransport int

func (status tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		Request:    req,
		StatusCode: int(status),
		Body:       io.NopCloser(strings.NewReader(`{"message":"Bad credentials: sensitive"}`)),
	}, nil
}

func TestRefreshTokenRejection(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusBadGateway} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			http.DefaultTransport = tokenTransport(status)
			token, err := RefreshToken(t.Context(), "editor-credential")
			require.Nil(t, token)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "sensitive")
			var rejected *oauth.TokenExchangeError
			if status == http.StatusUnauthorized {
				require.ErrorAs(t, err, &rejected)
				require.Equal(t, status, rejected.StatusCode)
				require.True(t, rejected.IsRefreshTokenRevoked())
				require.NotContains(t, rejected.Body, "sensitive")
			} else {
				require.NotErrorAs(t, err, &rejected)
				if status == http.StatusForbidden {
					require.ErrorIs(t, err, ErrNotAvailable)
				}
			}
		})
	}
}
