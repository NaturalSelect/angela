package agent

import (
	"context"
	"strings"
	"sync"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
)

func (tr translator) translateTitle(ctx context.Context, sessionID, text string, direction translationDirection) string {
	translated, err := tr.requestTitleTranslation(ctx, sessionID, text, direction)
	if err != nil {
		tr.reportFailure(ctx, sessionID, "Title", err)
	}
	return translated
}

func (tr translator) requestTitleTranslation(ctx context.Context, sessionID, text string, direction translationDirection) (string, error) {
	translated, err := tr.translateText(ctx, translationRequest{sessionID: sessionID, direction: direction}, text)
	return strings.Join(strings.Fields(translated), " "), err
}

func (c *coordinator) TranslateTitleInput(ctx context.Context, sessionID, title string) message.BilingualText {
	original := message.BilingualText{Working: title}
	tr, enabled := c.newTranslator()
	if !enabled {
		return original
	}
	ctx, finish := c.translations.trackTitle(ctx, sessionID)
	if finish == nil {
		return original
	}
	defer finish()
	working, err := tr.requestTitleTranslation(ctx, sessionID, title, toWorkingLanguage)
	if err != nil {
		// NOTE: The picker can edit a different session or no active session.
		tr.reportFailure(ctx, "", "Title", err)
		return original
	}
	return message.BilingualText{Working: working, WorkingLanguage: tr.policy.WorkingLanguage, Communication: title}
}

func (tr translator) branchTitles(ctx context.Context, parent, child session.Session) (string, message.BilingualText) {
	var wg sync.WaitGroup
	var title message.BilingualText
	if tr.policy.Enabled && child.Title != "" && child.Title != defaultAgentSessionTitle {
		wg.Go(func() {
			title = message.BilingualText{
				Working: child.Title, WorkingLanguage: tr.policy.WorkingLanguage,
				Communication: tr.translateTitle(ctx, child.ID, child.Title, toCommunicationLanguage),
			}
		})
	}
	parentTitle := tr.parentTitleForContext(ctx, parent)
	wg.Wait()
	return parentTitle, title
}

func (tr translator) parentTitleForContext(ctx context.Context, parent session.Session) string {
	if !tr.policy.Enabled || parent.Title == "" || parent.TitleWorkingLanguage == tr.policy.WorkingLanguage {
		return parent.Title
	}
	if parent.TitleTranslation == "" && (parent.Title == NewSessionTitle || parent.Title == DefaultSessionName) {
		return parent.Title
	}
	// NOTE: A legacy or offline rename may have only user-language text.
	// The fork template can omit the title if translation fails.
	return tr.translateTitle(ctx, parent.ID, parent.DisplayTitle(true), toWorkingLanguage)
}
