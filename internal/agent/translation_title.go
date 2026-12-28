package agent

import (
	"context"
	"strings"

	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
)

func (tr translator) translateTitle(ctx context.Context, sessionID, text string, direction translationDirection) string {
	translated, err := tr.translateText(ctx, translationRequest{sessionID: sessionID, direction: direction}, text)
	if err != nil {
		tr.reportFailure(ctx, sessionID, "Title", err)
		return ""
	}
	return strings.Join(strings.Fields(translated), " ")
}

func (c *coordinator) TranslateTitleInput(ctx context.Context, sessionID, title string) message.BilingualText {
	if tr, enabled := c.newTranslator(); enabled {
		if working := tr.translateTitle(ctx, sessionID, title, toWorkingLanguage); working != "" {
			return message.BilingualText{Working: working, Communication: title}
		}
	}
	return message.BilingualText{Working: title}
}

func (tr translator) parentTitleForContext(ctx context.Context, parent session.Session) string {
	if !tr.policy.Enabled || parent.TitleTranslation != "" || parent.Title == "" || parent.Title == NewSessionTitle || parent.Title == DefaultSessionName {
		return parent.Title
	}
	// NOTE: A legacy or offline rename may have only user-language text.
	// The fork template can omit the title if translation fails.
	return tr.translateTitle(ctx, parent.ID, parent.Title, toWorkingLanguage)
}
