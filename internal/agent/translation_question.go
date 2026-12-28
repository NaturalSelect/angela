package agent

import (
	"context"
	"maps"
	"slices"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/question"
)

type questionTranslator struct {
	translator
}

func (c *coordinator) questionTranslator() tools.QuestionTranslator {
	tr, enabled := c.newTranslator()
	if !enabled {
		return nil
	}
	return questionTranslator{tr}
}

type translationFields struct {
	texts  []string
	assign []func(string)
}

func (f *translationFields) add(text string, assign func(string)) {
	if text != "" {
		f.texts = append(f.texts, text)
		f.assign = append(f.assign, assign)
	}
}

func (f *translationFields) include(fields ...*string) {
	for _, field := range fields {
		f.add(*field, func(text string) { *field = text })
	}
}

func (t translator) translateFields(ctx context.Context, sessionID string, direction translationDirection, fields translationFields) error {
	req := translationRequest{sessionID: sessionID, direction: direction}
	translations, err := t.translateTexts(ctx, req, fields.texts)
	if err != nil {
		return err
	}
	for i, value := range translations {
		fields.assign[i](value)
	}
	return nil
}

func (t questionTranslator) TranslateQuestions(ctx context.Context, original question.Request) (question.Request, bool) {
	display := original.WithDefaults()
	display.Questions = slices.Clone(original.Questions)
	var fields translationFields
	for i := range display.Questions {
		q := &display.Questions[i]
		fields.include(&q.Label, &q.Text, &q.Description)
		q.Choices = slices.Clone(q.Choices)
		for j := range q.Choices {
			choice := &q.Choices[j]
			fields.include(&choice.Label, &choice.Description)
		}
	}
	fields.include(&display.ConfirmTitle, &display.ConfirmDescription)
	err := t.translateFields(ctx, original.SessionID, toCommunicationLanguage, fields)
	if err == nil {
		err = display.Validate()
	}
	if err != nil {
		t.reportFailure(ctx, original.SessionID, "Question", err)
		return original, false
	}
	return display, true
}

func (t questionTranslator) TranslateAnswers(ctx context.Context, sessionID string, original []question.Answer) ([]question.Answer, bool) {
	answers := slices.Clone(original)
	var fields translationFields
	for i := range answers {
		a := &answers[i]
		fields.include(&a.FillInText)
		a.Notes = maps.Clone(a.Notes)
		for _, key := range slices.Sorted(maps.Keys(a.Notes)) {
			fields.add(a.Notes[key], func(text string) { a.Notes[key] = text })
		}
	}
	if len(fields.texts) == 0 {
		return original, false
	}
	if err := t.translateFields(ctx, sessionID, toWorkingLanguage, fields); err != nil {
		t.reportFailure(ctx, sessionID, "Answer", err)
		return original, false
	}
	return answers, true
}
