package agent

import (
	"context"

	"github.com/NaturalSelect/angela/internal/session"
)

func (c *coordinator) translateTodos(ctx context.Context, sessionID string, previous, todos []session.Todo) {
	tr, enabled := c.newTranslator()
	// NOTE: Each update replaces the list, even when translations are hidden.
	translations := make(map[session.TodoKey]session.TodoTranslation)
	for _, old := range previous {
		if old.Translation.WorkingLanguage == tr.policy.WorkingLanguage &&
			old.Translation.CommunicationLanguage == tr.policy.CommunicationLanguage {
			translations[old.Key()] = old.Translation
		}
	}

	var fields translationFields
	for i := range todos {
		todo := &todos[i]
		if translation, ok := translations[todo.Key()]; ok {
			todo.Translation = translation
			continue
		}
		if !enabled {
			continue
		}
		add := func(source string, target *string) {
			fields.add(source, func(text string) {
				*target = text
				todo.Translation.WorkingLanguage = tr.policy.WorkingLanguage
				todo.Translation.CommunicationLanguage = tr.policy.CommunicationLanguage
			})
		}
		add(todo.Content, &todo.Translation.Content)
		add(todo.ActiveForm, &todo.Translation.ActiveForm)
	}
	if len(fields.texts) == 0 {
		return
	}
	if err := tr.translateFields(ctx, sessionID, toCommunicationLanguage, fields); err != nil {
		tr.reportFailure(ctx, sessionID, "Todo", err)
	}
}
