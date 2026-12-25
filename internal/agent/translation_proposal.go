package agent

import (
	"context"
	"time"

	"github.com/NaturalSelect/angela/internal/permission"
)

const proposalTranslationTimeout = 5 * time.Minute

type proposalTranslator struct {
	translator
	sessionID string
	document  string
}

func (c *coordinator) proposalTranslator(sessionID, document string) permission.PromptTranslator {
	tr, enabled := c.newTranslator()
	if !enabled {
		return nil
	}
	return proposalTranslator{translator: tr, sessionID: sessionID, document: document}
}

func (t proposalTranslator) TranslateDocument(ctx context.Context) (string, error) {
	docCtx, cancel := context.WithTimeout(ctx, proposalTranslationTimeout)
	defer cancel()
	req := translationRequest{sessionID: t.sessionID, direction: toCommunicationLanguage}
	translated, err := t.streamTranslation(docCtx, req, t.document)
	if err != nil {
		t.reportFailure(ctx, t.sessionID, "Proposal", err)
	}
	return translated, err
}

func (t proposalTranslator) TranslateReason(ctx context.Context, reason string) string {
	req := translationRequest{sessionID: t.sessionID, direction: toWorkingLanguage}
	translated, err := t.translateText(ctx, req, reason)
	if err != nil {
		t.reportFailure(ctx, t.sessionID, "Denial reason", err)
		return reason
	}
	return translated
}
