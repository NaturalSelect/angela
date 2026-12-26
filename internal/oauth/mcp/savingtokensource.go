package mcpoauth

import (
	"context"
	"errors"
	"reflect"
	"time"

	"golang.org/x/oauth2"

	"github.com/NaturalSelect/angela/internal/oauth"
)

var (
	ErrProtection    = errors.New("MCP OAuth credential protection unavailable")
	ErrSave          = errors.New("failed to save MCP OAuth credentials")
	ErrTokenReplaced = errors.New("MCP OAuth credentials replaced")
)

// NOTE: Keep the SDK recovery code without exposing the response body.
func RejectedGrant(err error) *oauth2.RetrieveError {
	var retrieve *oauth2.RetrieveError
	if errors.As(err, &retrieve) && (retrieve.ErrorCode == "invalid_grant" || retrieve.ErrorCode == "invalid_client") {
		return &oauth2.RetrieveError{ErrorCode: retrieve.ErrorCode}
	}
	return nil
}

func ensureProtected(ensure func() error) error {
	if ensure != nil && ensure() != nil {
		return ErrProtection
	}
	return nil
}

func (h *Handler) restore(record *oauth.Token) (*oauth2.Config, *oauth2.Token) {
	tok := &oauth2.Token{
		AccessToken:  record.AccessToken,
		RefreshToken: record.RefreshToken,
		Expiry:       time.Unix(record.ExpiresAt, 0),
	}
	cfg := &oauth2.Config{}
	if c := record.Client; c != nil {
		cfg.ClientID = c.ClientID
		cfg.ClientSecret = c.ClientSecret
		cfg.Endpoint = oauth2.Endpoint{
			AuthURL:   c.AuthURL,
			TokenURL:  c.TokenURL,
			AuthStyle: oauth2.AuthStyle(c.AuthStyle),
		}
	}
	if c := h.preregistered; c != nil && c.ClientID != "" {
		cfg.ClientSecret = c.ClientSecret
	}
	return cfg, tok
}

func (h *Handler) remember(record *oauth.Token, tok *oauth2.Token) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cached := *tok
	h.record, h.cachedToken = record, &cached
	h.revision++
}

func (h *Handler) persist(ctx context.Context, previous, next *oauth.Token) (*oauth.Token, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.persistence.Update == nil {
		return next, nil
	}
	current, err := h.persistence.Update(ctx, previous, next)
	if err != nil {
		return nil, ErrSave
	}
	return current, nil
}

func (h *Handler) tokenSource(record *oauth.Token, cfg *oauth2.Config, tok *oauth2.Token) oauth2.TokenSource {
	h.remember(record, tok)
	// NOTE: Cache only after persistence succeeds.
	return oauth2.ReuseTokenSource(tok, &savingTokenSource{
		handler: h, record: record, config: cfg, token: tok,
	})
}

type savingTokenSource struct {
	handler *Handler
	record  *oauth.Token
	config  *oauth2.Config
	token   *oauth2.Token
	// NOTE: Retry a failed save without reusing a rotated grant.
	pending *oauth2.Token
}

func (s *savingTokenSource) adopt(record *oauth.Token) error {
	if !s.handler.canRestore(record) {
		return ErrInteractiveAuthRequired
	}
	s.record, s.pending = record, nil
	s.config, s.token = s.handler.restore(record)
	s.handler.remember(record, s.token)
	return nil
}

func (s *savingTokenSource) Token() (*oauth2.Token, error) {
	// NOTE: Access-only tokens stay valid in the early refresh window.
	if !hasRefreshableToken(s.record) && time.Now().Before(s.token.Expiry) {
		return s.token, nil
	}
	h := s.handler
	// NOTE: Bound each exchange even after the session is established.
	ctx, cancel := context.WithTimeout(h.ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.persistence.LockRefresh != nil {
		unlock, err := h.persistence.LockRefresh(ctx)
		if err != nil {
			return nil, errors.New("failed to lock MCP OAuth credentials")
		}
		defer unlock()
		// NOTE: A peer may already have rotated this refresh token.
		current, err := h.persistence.Load()
		if err != nil {
			return nil, errors.New("failed to reload MCP OAuth credentials")
		}
		if !reflect.DeepEqual(current, s.record) {
			if err := s.adopt(current); err != nil {
				return nil, err
			}
			if s.token.Valid() || !hasRefreshableToken(s.record) {
				return s.token, nil
			}
		}
	}
	if !hasRefreshableToken(s.record) {
		return nil, h.rejected(s.record, ErrInteractiveAuthRequired)
	}
	if err := ensureProtected(h.persistence.EnsureProtection); err != nil {
		return nil, err
	}
	if s.pending == nil {
		tok, err := s.config.TokenSource(ctx, s.token).Token()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if rejected := RejectedGrant(err); rejected != nil {
				return nil, h.rejected(s.record, rejected)
			}
			return nil, errors.New("MCP OAuth token refresh failed")
		}
		s.pending = tok
	}
	next := storedToken(s.config, s.pending)
	current, err := h.persist(ctx, s.record, next)
	if err != nil {
		return nil, err
	}
	// NOTE: A login during the exchange wins over a successful refresh.
	if !reflect.DeepEqual(current, next) {
		if err := s.adopt(current); err != nil {
			return nil, err
		}
		if !s.token.Valid() && hasRefreshableToken(current) {
			return nil, ErrTokenReplaced
		}
		return s.token, nil
	}
	s.record, s.token, s.pending = next, s.pending, nil
	h.remember(next, s.token)
	return s.token, nil
}
