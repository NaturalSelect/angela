package agent

import (
	"context"
	"time"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/permission"
)

const proposalTranslationTimeout = 5 * time.Minute

type proposalTranslator struct {
	coord     *coordinator
	policy    config.TranslationPolicy
	sessionID string
	document  string
}

func (c *coordinator) proposalTranslator(sessionID, document string) permission.PromptTranslator {
	policy := c.cfg.TranslationPolicy()
	if !policy.Enabled {
		return nil
	}
	return proposalTranslator{coord: c, policy: policy, sessionID: sessionID, document: document}
}

func (t proposalTranslator) TranslateDocument(ctx context.Context) (string, error) {
	docCtx, cancel := context.WithTimeout(ctx, proposalTranslationTimeout)
	defer cancel()
	req := translationRequest{sessionID: t.sessionID, policy: t.policy, direction: toCommunicationLanguage}
	translated, err := t.coord.streamTranslation(docCtx, req, t.document)
	if err != nil && ctx.Err() == nil {
		notifyTranslationFailed(t.coord.notify, t.sessionID, "Proposal", err)
	}
	return translated, err
}

func (t proposalTranslator) TranslateReason(ctx context.Context, reason string) string {
	req := translationRequest{sessionID: t.sessionID, policy: t.policy, direction: toWorkingLanguage}
	translated, err := t.coord.translateText(ctx, req, reason)
	if err != nil {
		if ctx.Err() == nil {
			notifyTranslationFailed(t.coord.notify, t.sessionID, "Denial reason", err)
		}
		return reason
	}
	return translated
}
