package agent

import (
	"context"

	"github.com/NaturalSelect/angela/internal/session"
)

func (c *coordinator) translateTodos(ctx context.Context, sessionID string, previous, todos []session.Todo) {
	tr, enabled := c.newTranslator()
	// NOTE: Each update replaces the list, even when translations are hidden.
	type todoText struct{ content, activeForm string }
	translations := make(map[todoText]session.TodoTranslation)
	for _, old := range previous {
		if old.Translation.WorkingLanguage == tr.policy.WorkingLanguage &&
			old.Translation.CommunicationLanguage == tr.policy.CommunicationLanguage {
			translations[todoText{old.Content, old.ActiveForm}] = old.Translation
		}
	}

	var fields translationFields
	for i := range todos {
		todo := &todos[i]
		if translation, ok := translations[todoText{todo.Content, todo.ActiveForm}]; ok {
			todo.Translation = translation
			continue
		}
		if !enabled {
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
