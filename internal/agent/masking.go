package agent

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/datamasking"
)

func withModelSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, tools.SessionIDContextKey, id)
}

type maskingLanguageModel struct {
	fantasy.LanguageModel
	store datamasking.Store
}

func (l maskingLanguageModel) maskPrompt(ctx context.Context, prompt *fantasy.Prompt) (*datamasking.Masker, error) {
	*prompt = cloneFantasyMessages(*prompt)
	return l.store.Mask(ctx, tools.GetSessionFromContext(ctx), func(m *datamasking.Masker) {
		for _, msg := range *prompt {
			maskParts(m, msg.Content)
		}
	})
}

func maskParts(m *datamasking.Masker, parts []fantasy.MessagePart) {
	for i, p := range parts {
		switch v := p.(type) {
		case *fantasy.TextPart:
			p = *v
		case *fantasy.ReasoningPart:
			p = *v
		case *fantasy.ToolCallPart:
			p = *v
		case *fantasy.ToolResultPart:
			p = *v
		case *fantasy.FilePart:
			p = *v
		}
		switch v := p.(type) {
		case fantasy.TextPart:
			v.Text = m.Text(v.Text)
			parts[i] = v
		case fantasy.ReasoningPart:
			v.Text = m.Text(v.Text)
			v.ProviderOptions = transformSummary(v.ProviderOptions, m.Text)
			parts[i] = v
		case fantasy.ToolCallPart:
			v.Input = m.JSON(v.Input)
			parts[i] = v
		case fantasy.ToolResultPart:
			v.Output = transformOutput(v.Output, m.Text)
			v.ClientMetadata = m.Text(v.ClientMetadata)
			parts[i] = v
		case fantasy.FilePart:
			v.Filename = m.Text(v.Filename)
			if strings.HasPrefix(v.MediaType, "text/") || v.MediaType == "application/json" || strings.HasSuffix(v.MediaType, "+json") {
				v.Data = []byte(m.Text(string(v.Data)))
			}
			parts[i] = v
		}
	}
}

func transformSummary[T ~map[string]fantasy.ProviderOptionsData](opts T, transform func(string) string) T {
	meta, ok := opts[openai.Name].(*openai.ResponsesReasoningMetadata)
	if !ok || len(meta.Summary) == 0 {
		return opts
	}
	copyMeta := *meta
	copyMeta.Summary = slices.Clone(meta.Summary)
	for i, s := range meta.Summary {
		copyMeta.Summary[i] = transform(s)
	}
	opts = maps.Clone(opts)
	opts[openai.Name] = &copyMeta
	return opts
}

func transformOutput(output fantasy.ToolResultOutputContent, transform func(string) string) fantasy.ToolResultOutputContent {
	switch v := output.(type) {
	case *fantasy.ToolResultOutputContentText:
		return transformOutput(*v, transform)
	case *fantasy.ToolResultOutputContentError:
		return transformOutput(*v, transform)
	case *fantasy.ToolResultOutputContentMedia:
		return transformOutput(*v, transform)
	case fantasy.ToolResultOutputContentText:
		v.Text = transform(v.Text)
		return v
	case fantasy.ToolResultOutputContentMedia:
		v.Text = transform(v.Text)
		return v
	case fantasy.ToolResultOutputContentError:
		if v.Error != nil {
			if s := transform(v.Error.Error()); s != v.Error.Error() {
				v.Error = errors.New(s)
			}
		}
		return v
	}
	return output
}

func (l maskingLanguageModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	m, err := l.maskPrompt(ctx, &call.Prompt)
	if err != nil {
		return nil, err
	}
	resp, err := l.LanguageModel.Generate(ctx, call)
	if err != nil {
		return nil, err
	}
	for i, part := range resp.Content {
		resp.Content[i] = restoreContent(m, part)
	}
	return resp, nil
}

func restoreContent(m *datamasking.Masker, part fantasy.Content) fantasy.Content {
	switch v := part.(type) {
	case *fantasy.TextContent:
		return restoreContent(m, *v)
	case *fantasy.ReasoningContent:
		return restoreContent(m, *v)
	case *fantasy.ToolCallContent:
		return restoreContent(m, *v)
	case *fantasy.ToolResultContent:
		return restoreContent(m, *v)
	case fantasy.TextContent:
		v.Text = m.RestoreText(v.Text)
		return v
	case fantasy.ReasoningContent:
		v.Text = m.RestoreText(v.Text)
		v.ProviderMetadata = transformSummary(v.ProviderMetadata, m.RestoreText)
		return v
	case fantasy.ToolCallContent:
		v.Input = m.RestoreJSON(v.Input)
		return v
	case fantasy.ToolResultContent:
		v.Result = transformOutput(v.Result, m.RestoreText)
		return v
	}
	return part
}

func restoreObject(m *datamasking.Masker, obj any) any {
	switch v := obj.(type) {
	case string:
		return m.RestoreText(v)
	case map[string]any:
		out := maps.Clone(v)
		for k, x := range v {
			out[k] = restoreObject(m, x)
		}
		return out
	case []any:
		out := slices.Clone(v)
		for i, x := range v {
			out[i] = restoreObject(m, x)
		}
		return out
	}
	return obj
}

func (l maskingLanguageModel) GenerateObject(ctx context.Context, call fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	m, err := l.maskPrompt(ctx, &call.Prompt)
	if err != nil {
		return nil, err
	}
	resp, err := l.LanguageModel.GenerateObject(ctx, call)
	if err != nil {
		return nil, err
	}
	resp.Object = restoreObject(m, resp.Object)
	resp.RawText = m.RestoreJSON(resp.RawText)
	return resp, nil
}
