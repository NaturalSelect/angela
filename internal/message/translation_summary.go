package message

import (
	"cmp"
	"context"
	"database/sql"
	"errors"

	"github.com/NaturalSelect/angela/internal/db"
)

type TranslationBoundary struct {
	SessionID, OwnerSummaryID              string
	WorkingLanguage, CommunicationLanguage string
	ContextWindow                          int64
}

type TranslationSummary struct {
	TranslationBoundary
	ThroughID  string
	Text       string
	previousID string
}

func (s TranslationSummary) StartID() string {
	return cmp.Or(s.ThroughID, s.OwnerSummaryID)
}

func (s *service) GetTranslationSummary(ctx context.Context, boundary TranslationBoundary) (TranslationSummary, error) {
	result := TranslationSummary{TranslationBoundary: boundary}
	row, err := s.q.GetTranslationSummary(ctx, boundary.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return TranslationSummary{}, err
	}
	result.previousID = row.ThroughID
	if row.OwnerSummaryID == boundary.OwnerSummaryID && row.ContextWindow == boundary.ContextWindow &&
		row.WorkingLanguage == boundary.WorkingLanguage && row.CommunicationLanguage == boundary.CommunicationLanguage {
		result.ThroughID, result.Text = row.ThroughID, row.Summary
	}
	return result, nil
}

func (s *service) AdvanceTranslationSummary(ctx context.Context, previous TranslationSummary, throughID, text string, pairCount int) (bool, error) {
	// NOTE: A late translation can change the prefix during the model call.
	n, err := s.q.AdvanceTranslationSummary(ctx, db.AdvanceTranslationSummaryParams{
		SessionID: previous.SessionID, OwnerSummaryID: previous.OwnerSummaryID,
		WorkingLanguage: previous.WorkingLanguage, CommunicationLanguage: previous.CommunicationLanguage,
		ContextWindow: previous.ContextWindow, PreviousID: previous.previousID,
		AfterID: previous.StartID(), PairCount: int64(pairCount), ThroughID: throughID, Summary: text,
	})
	return n != 0, err
}
