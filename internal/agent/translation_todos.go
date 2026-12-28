package agent

import (
	"context"

	"github.com/NaturalSelect/angela/internal/session"
)

func (c *coordinator) translateTodos(ctx context.Context, sessionID string, previous map[string]session.Todo, todos []session.Todo) {
	tr, enabled := c.newTranslator()
	if !enabled {
		return
	}
	// NOTE: Each update resends the entire list, often changing only status.
	var fields translationFields
	for i := range todos {
		todo := &todos[i]
		if old, ok := previous[todo.Content]; ok && old.ActiveForm == todo.ActiveForm &&
			old.Translation.WorkingLanguage == tr.policy.WorkingLanguage &&
			old.Translation.CommunicationLanguage == tr.policy.CommunicationLanguage {
			todo.Translation = old.Translation
			continue
		}
		fields.add(todo.Content, func(text string) {
			todo.Translation.Content = text
			todo.Translation.WorkingLanguage = tr.policy.WorkingLanguage
			todo.Translation.CommunicationLanguage = tr.policy.CommunicationLanguage
		})
		fields.add(todo.ActiveForm, func(text string) { todo.Translation.ActiveForm = text })
	}
	if len(fields.texts) == 0 {
		return
	}
	if err := tr.translateFields(ctx, sessionID, toCommunicationLanguage, fields); err != nil {
		tr.reportFailure(ctx, sessionID, "Todo", err)
	}
}
