package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/typesafe"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/datamasking"
	"github.com/NaturalSelect/angela/internal/imagegen"
)

type maskingImageClient struct {
	imagegen.Client
	store datamasking.Store
}

func (c maskingImageClient) Generate(ctx context.Context, req imagegen.Request) (imagegen.Output, error) {
	return c.request(ctx, req, c.Client.Generate)
}

func (c maskingImageClient) Edit(ctx context.Context, req imagegen.Request) (imagegen.Output, error) {
	return c.request(ctx, req, c.Client.Edit)
}

func (c maskingImageClient) request(ctx context.Context, req imagegen.Request, send func(context.Context, imagegen.Request) (imagegen.Output, error)) (imagegen.Output, error) {
	m, err := c.store.Mask(ctx, tools.GetSessionFromContext(ctx), func(m *datamasking.Masker) { req.Prompt = m.Text(req.Prompt) })
	if err != nil {
		return imagegen.Output{}, err
	}
	out, err := send(ctx, req)
	out.RevisedPrompt = m.RestoreText(out.RevisedPrompt)
	return out, err
}

func maskDecision(ctx context.Context, store datamasking.Store, call *fantasy.DecisionCall) error {
	call.Input = slices.Clone(call.Input)
	call.Questions = maps.Clone(call.Questions)
	var renderErr error
	_, err := store.Mask(ctx, tools.GetSessionFromContext(ctx), func(m *datamasking.Masker) {
		maskParts(m, call.Input)
		transform := func(t fantasy.Text) fantasy.Text {
			if t == nil || renderErr != nil {
				return t
			}
			if structured, ok := t.(fantasy.StructuredText); ok {
				value, err := structured.DecisionValue()
				if err != nil {
					renderErr = err
					return t
				}
				return fantasy.JSONText(json.RawMessage(m.JSON(string(value))))
			}
			value, err := fantasy.RenderText(t)
			if err != nil {
				renderErr = err
				return t
			}
			return fantasy.String(m.Text(value))
		}
		for key, question := range call.Questions {
			switch q := question.(type) {
			case fantasy.NoulQuestion:
				q.Instructions = transform(q.Instructions)
				q.TrueDescription = transform(q.TrueDescription)
				q.FalseDescription = transform(q.FalseDescription)
				call.Questions[key] = q
			case fantasy.ChoiceQuestion:
				q.Instructions = transform(q.Instructions)
				q.Options = slices.Clone(q.Options)
				for i, o := range q.Options {
					q.Options[i].Description = transform(o.Description)
				}
				call.Questions[key] = q
			case fantasy.ScoreQuestion:
				q.Instructions = transform(q.Instructions)
				q.Levels = slices.Clone(q.Levels)
				for i, l := range q.Levels {
					q.Levels[i].Description = transform(l.Description)
				}
				call.Questions[key] = q
			case typesafe.BoxQuestion:
				q.Instructions = transform(q.Instructions)
				call.Questions[key] = q
			default:
				renderErr = fmt.Errorf("cannot mask decision question of type %T", q)
			}
		}
	})
	if err != nil {
		return err
	}
	return renderErr
}
