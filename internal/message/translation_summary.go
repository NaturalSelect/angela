package message

import (
	"cmp"
	"context"
	"database/sql"
	"errors"

	"github.com/NaturalSelect/angela/internal/db"
)

type TranslationLanguages struct {
	Working, Communication string
}

// NOTE: Copied prompts and forked steps carry the original text part.
func (m *Message) SetTranslationLanguages(languages TranslationLanguages) {
	for i, part := range m.Parts {
		if text, ok := part.(TextContent); ok {
			text.Languages = languages
			m.Parts[i] = text
			return
		}
	}
}

type translationLanguagesKey struct{}

// NOTE: A queued translation can outlive the current language policy.
func WithTranslationLanguages(ctx context.Context, languages TranslationLanguages) context.Context {
	return context.WithValue(ctx, translationLanguagesKey{}, languages)
}

func TranslationLanguagesFromContext(ctx context.Context) TranslationLanguages {
	languages, _ := ctx.Value(translationLanguagesKey{}).(TranslationLanguages)
	return languages
}

type TranslationBoundary struct {
	SessionID, OwnerSummaryID              string
	WorkingLanguage, CommunicationLanguage string
	ContextWindow                          int64
}

type TranslationSummary struct {
	TranslationBoundary
	ThroughID     string
	Text          string
	previousID    string
	lastMessageID string
	revision      int64
}

func (s TranslationSummary) StartID() string {
	return cmp.Or(s.ThroughID, s.OwnerSummaryID)
}

// NOTE: Only an uncontested tail write preserves the history estimate.
func (s TranslationSummary) FollowsWrite(previous TranslationSummary, messageID string) bool {
	return s.lastMessageID == messageID && s.revision == previous.revision+1 &&
		s.TranslationBoundary == previous.TranslationBoundary &&
		s.ThroughID == previous.ThroughID && s.Text == previous.Text
}

func (s *service) GetTranslationSummary(ctx context.Context, boundary TranslationBoundary) (TranslationSummary, error) {
	result := TranslationSummary{TranslationBoundary: boundary}
	row, err := s.q.GetTranslationSummary(ctx, db.GetTranslationSummaryParams{
		SessionID: boundary.SessionID, OwnerSummaryID: boundary.OwnerSummaryID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return TranslationSummary{}, err
	}
	result.previousID = row.ThroughID.String
	result.revision, result.lastMessageID = row.Revision, row.LastMessageID
	if row.ContextWindow.Int64 == boundary.ContextWindow && row.WorkingLanguage.String == boundary.WorkingLanguage &&
		row.CommunicationLanguage.String == boundary.CommunicationLanguage {
		result.ThroughID, result.Text = row.ThroughID.String, row.Summary.String
	}
	return result, nil
}

func (s *service) AdvanceTranslationSummary(ctx context.Context, previous TranslationSummary, throughID, text string, pairCount int) (bool, error) {
	// NOTE: A late translation can change the prefix during the model call.
	n, err := s.q.AdvanceTranslationSummary(ctx, db.AdvanceTranslationSummaryParams{
		SessionID: previous.SessionID, OwnerSummaryID: previous.OwnerSummaryID,
		WorkingLanguage: previous.WorkingLanguage, CommunicationLanguage: previous.CommunicationLanguage,
		ContextWindow: previous.ContextWindow, PreviousID: previous.previousID, Revision: previous.revision,
		AfterID: previous.StartID(), PairCount: int64(pairCount), ThroughID: throughID, Summary: text,
	})
	return n != 0, err
}
