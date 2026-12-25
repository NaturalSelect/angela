package datamasking

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/NaturalSelect/angela/internal/db"
)

type Store struct{ conn *sql.DB }

func NewStore(conn *sql.DB) Store { return Store{conn: conn} }

// NOTE: Collect the whole request before replacing even unlabeled echoes.
func (s Store) Mask(ctx context.Context, sessionID string, visit func(*Masker)) (*Masker, error) {
	m := &Masker{tokens: make(map[string]mapping), spans: make(map[field][]span)}
	visit(m)
	if m.err != nil {
		return nil, m.err
	}
	if err := m.detect(ctx); err != nil {
		return nil, err
	}
	if sessionID != "" {
		if s.conn == nil {
			return nil, errors.New("missing session masking store")
		}
		// NOTE: Only context-dependent values can recur without a detection hit.
		originals, _ := json.Marshal(m.pending)
		rows, err := db.New(s.conn).RequestMaskings(ctx, db.RequestMaskingsParams{SessionID: sessionID, Originals: string(originals)})
		if err != nil {
			return nil, fmt.Errorf("read session maskings: %w", err)
		}
		for _, row := range rows {
			m.tokens[row.Original] = mapping{token: row.Placeholder, standalone: row.Standalone}
		}
		m.pending = slices.DeleteFunc(m.pending, func(v string) bool { return m.tokens[v].token != "" })
	}
	if err := m.includeEchoes(ctx); err != nil {
		return nil, err
	}
	for _, v := range m.pending {
		entry := m.tokens[v]
		entry.token = placeholder()
		m.tokens[v] = entry
	}
	if sessionID != "" && len(m.pending) > 0 {
		if err := s.persist(ctx, sessionID, m); err != nil {
			return nil, fmt.Errorf("save session maskings: %w", err)
		}
	}
	m.sent = make(map[string]string)
	visit(m)
	m.spans = nil
	m.tokens = nil
	m.pending = nil
	return m, nil
}

func (s Store) persist(ctx context.Context, sessionID string, m *Masker) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := db.New(tx)
	for _, v := range m.pending {
		entry := m.tokens[v]
		for {
			n, err := q.InsertSessionMasking(ctx, db.InsertSessionMaskingParams{
				SessionID: sessionID, Placeholder: entry.token, Original: v, Standalone: entry.standalone,
			})
			if err != nil {
				return err
			}
			if n == 0 {
				entry.token, err = q.GetSessionPlaceholder(ctx, db.GetSessionPlaceholderParams{SessionID: sessionID, Original: v})
				if errors.Is(err, sql.ErrNoRows) {
					entry.token = placeholder()
					continue
				}
				if err != nil {
					return err
				}
			}
			m.tokens[v] = entry
			break
		}
	}
	return tx.Commit()
}

const (
	prefix     = "[~M"
	encodedLen = 12
)

func placeholder() string {
	var buf [9]byte
	rand.Read(buf[:])
	return prefix + base64.RawURLEncoding.EncodeToString(buf[:]) + "]"
}
