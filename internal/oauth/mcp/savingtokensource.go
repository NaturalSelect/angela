package mcpoauth

import (
	"errors"

	"golang.org/x/oauth2"
)

var (
	ErrProtection = errors.New("MCP OAuth credential protection unavailable")
	ErrSave       = errors.New("failed to save MCP OAuth credentials")
)

func ensureProtected(ensure func() error) error {
	if ensure != nil && ensure() != nil {
		return ErrProtection
	}
	return nil
}

// NOTE: Cache outside the saver so a failed write never publishes a token.
func NewSavingTokenSource(
	wrapped oauth2.TokenSource,
	config *oauth2.Config,
	initialToken *oauth2.Token,
	ensure func() error,
	saver func(*oauth2.Config, *oauth2.Token) error,
) oauth2.TokenSource {
	if wrapped == nil || (ensure == nil && saver == nil) {
		return wrapped
	}
	return oauth2.ReuseTokenSource(initialToken, &savingTokenSource{
		src:    wrapped,
		config: config,
		ensure: ensure,
		saver:  saver,
	})
}

type savingTokenSource struct {
	src    oauth2.TokenSource
	config *oauth2.Config
	ensure func() error
	saver  func(*oauth2.Config, *oauth2.Token) error
}

func (s *savingTokenSource) Token() (*oauth2.Token, error) {
	if err := ensureProtected(s.ensure); err != nil {
		return nil, err
	}
	tok, err := s.src.Token()
	if err != nil {
		// NOTE: Preserve SDK recovery codes but never expose response bodies.
		var retrieve *oauth2.RetrieveError
		if errors.As(err, &retrieve) && (retrieve.ErrorCode == "invalid_grant" || retrieve.ErrorCode == "invalid_client") {
			return nil, &oauth2.RetrieveError{ErrorCode: retrieve.ErrorCode}
		}
		return nil, errors.New("MCP OAuth token refresh failed")
	}
	if s.saver != nil && s.saver(s.config, tok) != nil {
		return nil, ErrSave
	}
	return tok, nil
}
