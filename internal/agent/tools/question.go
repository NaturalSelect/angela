package tools

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

//go:embed question.md
var questionDescription string

// QuestionParams defines the parameters for the question tool.
type QuestionParams struct {
	Questions          []QuestionItem `json:"questions" description:"List of questions to present. Single item = no tabs, multiple = tabbed form."`
	ConfirmTitle       string         `json:"confirm_title,omitempty" description:"Title for the confirmation tab. Required for multi-question batches."`
	ConfirmDescription string         `json:"confirm_description,omitempty" description:"Description for the confirmation tab. Required for multi-question batches."`
}

// UnmarshalJSON handles models that double-serialize the questions field as a
// JSON string instead of a native array.
func (p *QuestionParams) UnmarshalJSON(data []byte) error {
	type Alias QuestionParams
	aux := &struct {
		Questions json.RawMessage `json:"questions"`
		*Alias
	}{
		Alias: (*Alias)(p),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if len(aux.Questions) == 0 {
		return nil
	}
	// Try array first.
	if err := json.Unmarshal(aux.Questions, &p.Questions); err != nil {
		// Fall back to string-encoded JSON array.
		var s string
		if err2 := json.Unmarshal(aux.Questions, &s); err2 != nil {
			return err
		}
		if err2 := json.Unmarshal([]byte(strings.TrimSpace(s)), &p.Questions); err2 != nil {
			return fmt.Errorf("questions must be an array: %w", err2)
		}
	}
	return nil
}

// QuestionItem is a single question from the tool input.
type QuestionItem struct {
	Label       string           `json:"label,omitempty" description:"Short tab header label (3 words max)."`
	Type        string           `json:"type" description:"The type of question: yes_no, single_choice, multi_choice, or free_text"`
	Question    string           `json:"question" description:"The question text"`
	Description string           `json:"description" description:"Required markdown description shown below the question"`
	Choices     []QuestionChoice `json:"choices,omitempty" description:"List of choices"`
	Options     []QuestionChoice `json:"options,omitempty"` // alias for Choices
}

// GetChoices returns choices, preferring the Choices field over Options.
func (q QuestionItem) GetChoices() []QuestionChoice {
	if len(q.Choices) > 0 {
		return q.Choices
	}
	return q.Options
}

// QuestionChoice represents a selectable option.
type QuestionChoice struct {
	ID          string `json:"id" description:"Unique identifier for this choice"`
	Label       string `json:"label" description:"Display text for this choice"`
	Description string `json:"description,omitempty" description:"Optional description for this choice"`
}

type QuestionTranslator interface {
	TranslateQuestions(context.Context, question.Request) (question.Request, bool)
	TranslateAnswers(context.Context, string, []question.Answer) ([]question.Answer, bool)
}

type QuestionResponseMetadata struct {
	Display string `json:"display"`
}

func NewQuestionTool(svc question.Service, newTranslator func() QuestionTranslator) fantasy.AgentTool {
	return NewTool(
		toolnames.Question,
		questionDescription,
		func(ctx context.Context, params QuestionParams, call fantasy.ToolCall) Result {
			sessionID := GetSessionFromContext(ctx)

			if len(params.Questions) == 0 {
				return Fail("at least one question is required")
			}
			if len(params.Questions) > question.MaxQuestions {
				return Failf("exceeds maximum of %d questions per batch (got %d). Split into multiple batches and tell the user there will be follow-up questions", question.MaxQuestions, len(params.Questions))
			}

			questions := make([]question.Question, len(params.Questions))
			for i, item := range params.Questions {
				qType := question.Type(item.Type)
				if qType != question.TypeYesNo && qType != question.TypeSingleChoice && qType != question.TypeMultiChoice && qType != question.TypeFreeText {
					label := item.Label
					if label == "" {
						label = item.Question
					}
					return Failf("question %d [%s]: invalid type %q (must be yes_no, single_choice, multi_choice, or free_text)", i+1, label, item.Type)
				}
				questions[i] = question.Question{
					Type:        qType,
					Label:       item.Label,
					Text:        item.Question,
					Description: item.Description,
					Choices:     convertChoices(item.GetChoices()),
				}
			}

			req := question.Request{
				SessionID:          sessionID,
				ToolCallID:         call.ID,
				Questions:          questions,
				ConfirmTitle:       params.ConfirmTitle,
				ConfirmDescription: params.ConfirmDescription,
			}

			if err := req.Validate(); err != nil {
				return Fail(err.Error())
			}
			var translator QuestionTranslator
			if newTranslator != nil {
				translator = newTranslator()
			}
			var translated bool
			if translator != nil {
				req, translated = translator.TranslateQuestions(ctx, req)
			}
			if ctx.Err() != nil {
				return Halt("User cancelled this question")
			}
			answers, err := svc.Ask(ctx, req)
			if err != nil {
				if errors.Is(err, question.ErrCancelled) {
					return Halt("User cancelled this question")
				}
				return Fail(err.Error())
			}

			original := answers
			if translator != nil {
				var changed bool
				answers, changed = translator.TranslateAnswers(ctx, sessionID, answers)
				translated = translated || changed
			}
			resp, _ := formatAnswers(answers, questions, false)
			if !translated {
				return FromResponse(resp)
			}
			display, _ := formatAnswers(original, req.Questions, true)
			return FromResponse(resp).WithMetadata(QuestionResponseMetadata{Display: display.Content})
		},
	)
}

func convertChoices(in []QuestionChoice) []question.Choice {
	out := make([]question.Choice, len(in))
	for i, c := range in {
		out[i] = question.Choice{ID: c.ID, Label: c.Label, Description: c.Description}
	}
	return out
}

func formatAnswers(answers []question.Answer, questions []question.Question, display bool) (fantasy.ToolResponse, error) {
	var b strings.Builder
	for i, answer := range answers {
		if i > 0 {
			b.WriteString("\n\n")
		}
		var choices []question.Choice
		if i < len(questions) {
			fmt.Fprintf(&b, "Q%d: %s\n", i+1, questions[i].Text)
			if display {
				choices = questions[i].Choices
			}
		}
		formatted, _ := formatAnswer(&answer, choices)
		b.WriteString(formatted.Content)
	}
	return fantasy.NewTextResponse(b.String()), nil
}

func choiceLabel(choices []question.Choice, id string) string {
	for _, choice := range choices {
		if choice.ID == id && choice.Label != "" {
			return choice.Label
		}
	}
	return id
}

func formatSelection(ids []string, choices []question.Choice) string {
	if len(choices) == 0 {
		data, _ := json.Marshal(ids)
		return string(data)
	}
	// NOTE: Chat strips the prefix but does not decode JSON escapes.
	labels := make([]string, len(ids))
	for i, id := range ids {
		labels[i] = choiceLabel(choices, id)
	}
	return strings.Join(labels, ", ")
}

func formatAnswer(answer *question.Answer, choices []question.Choice) (fantasy.ToolResponse, error) {
	var b strings.Builder

	switch {
	case answer.Yes != nil:
		if *answer.Yes {
			b.WriteString("User answered: yes")
		} else {
			b.WriteString("User answered: no")
		}
	case len(answer.SelectedIDs) > 0 || answer.FillInText != "":
		// Selections and free-text can coexist for multi-choice;
		// report both so the model sees the complete answer.
		var parts []string
		if len(answer.SelectedIDs) > 0 {
			parts = append(parts, "User selected: "+formatSelection(answer.SelectedIDs, choices))
		}
		if answer.FillInText != "" {
			parts = append(parts, fmt.Sprintf("User provided: %s", answer.FillInText))
		}
		b.WriteString(strings.Join(parts, "\n"))
	default:
		b.WriteString("User skipped this question")
	}

	if len(answer.Notes) > 0 {
		b.WriteString("\n\nNotes:")
		for key, note := range answer.Notes {
			if key == "_question" {
				fmt.Fprintf(&b, "\n- %s", note)
			} else {
				fmt.Fprintf(&b, "\n- [%s]: %s", choiceLabel(choices, key), note)
			}
		}
	}

	return fantasy.NewTextResponse(b.String()), nil
}
