package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/datamasking"
	"github.com/NaturalSelect/angela/internal/db"
)

func TestMaskingToolLoop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	coord, env := newModelPrefTestCoordinatorEnv(t, nil)
	coord.maskings = datamasking.NewStore(env.conn)
	sess, err := env.sessions.Create(ctx, "session")
	require.NoError(t, err)
	const original = "192.0.2.37"
	token := original
	_, err = coord.maskings.Mask(ctx, sess.ID, func(m *datamasking.Masker) { token = m.Text(token) })
	require.NoError(t, err)
	server := newFakeResponsesServer(t, responsesToolCallEvents("resp_1", "call_1", "lookup", `{"address":"`+token+`"}`), responsesTextEvents("resp_2", token), responsesTextEvents("resp_3", "done"))
	cfg := coord.cfg.Config()
	provider, _ := cfg.Providers.Get("mock")
	provider.Type = openai.Name
	provider.BaseURL = server.server.URL
	provider.UseResponses = new(true)
	provider.Continuation = config.ContinuationHTTP
	provider.DataMasking = new(true)
	cfg.Providers.Set("mock", provider)
	active, err := coord.activeAgentFor(ctx, sess.ID)
	require.NoError(t, err)
	factory := coord.models()
	model, err := factory.buildModel(ctx, active, false)
	require.NoError(t, err)
	require.True(t, model.dataMasking)
	coord.cfg.SetDataMaskingMode(config.MaskingOff)
	rebuilt, err := factory.buildModel(ctx, active, false)
	require.NoError(t, err)
	require.True(t, rebuilt.dataMasking)
	type args struct {
		Address string `json:"address"`
	}
	var address string
	lookup := tools.NewTool("lookup", "Test lookup", func(_ context.Context, in args, _ fantasy.ToolCall) tools.Result {
		address = in.Address
		return tools.Ok("found " + in.Address)
	})
	a, resolved := testSessionAgent(env, model.Model, nil, "server "+original, lookup)
	call := SessionAgentCall{SessionID: sess.ID, Agent: resolved, Prompt: original}
	result, err := a.Run(ctx, call)
	require.NoError(t, err)
	require.Equal(t, original, address)
	require.Equal(t, original, result.Response.Content.Text())
	unmasked, err := coord.models().buildModel(ctx, active, false)
	require.NoError(t, err)
	require.False(t, unmasked.dataMasking)
	call.Agent.Model.Model = unmasked.Model
	call.Prompt = "again"
	_, err = a.Run(ctx, call)
	require.NoError(t, err)
	bodies := server.recordedBodies()
	require.Len(t, bodies, 3)
	for _, body := range bodies[:2] {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		require.NotContains(t, string(b), original)
		require.Contains(t, string(b), token)
	}
	require.NotContains(t, bodies[2], "previous_response_id")
	b, err := json.Marshal(bodies[2])
	require.NoError(t, err)
	require.Contains(t, string(b), original)
}

func TestMaskingStreamFragments(t *testing.T) {
	t.Parallel()
	const value = "example\"value\n"
	s := `{"password":"example\"value\n"}`
	m, err := datamasking.Store{}.Mask(t.Context(), "", func(m *datamasking.Masker) { s = m.JSON(s) })
	require.NoError(t, err)
	var arg map[string]string
	require.NoError(t, json.Unmarshal([]byte(s), &arg))
	token := arg["password"]
	stream := func(yield func(fantasy.StreamPart) bool) {
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningStart, ID: "r", Delta: token[:2]})
		for i := range token {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "r", Delta: token[i : i+1]})
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningDelta, ID: "r", Delta: token[2:]})
		for i := range s {
			for _, id := range []string{"1", "2"} {
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta, ID: id, Delta: s[i : i+1]})
			}
		}
		for _, id := range []string{"1", "2"} {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputEnd, ID: id})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: id, ToolCallInput: s})
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "r", Delta: "["})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish})
	}
	var text, reasoning string
	var previews, calls int
	for p := range restoreStream(m, stream) {
		switch p.Type {
		case fantasy.StreamPartTypeTextDelta:
			text += p.Delta
		case fantasy.StreamPartTypeReasoningDelta, fantasy.StreamPartTypeReasoningStart:
			reasoning += p.Delta
		case fantasy.StreamPartTypeToolInputDelta:
			previews++
			require.JSONEq(t, m.RestoreJSON(s), p.Delta)
		case fantasy.StreamPartTypeToolCall:
			calls++
			require.JSONEq(t, m.RestoreJSON(s), p.ToolCallInput)
		}
	}
	require.Equal(t, value+"[", text)
	require.Equal(t, value, reasoning)
	require.Equal(t, 2, calls)
	require.Equal(t, 2, previews)
}

func TestMaskingPromptAndStorageFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := testEnv(t)
	l := maskingLanguageModel{LanguageModel: NewMockLanguageModel(gomock.NewController(t)), store: datamasking.NewStore(env.conn)}
	const addr = "192.0.2.37"
	meta := &openai.ResponsesReasoningMetadata{Summary: []string{addr}}
	prompt := fantasy.Prompt{{Content: []fantasy.MessagePart{
		fantasy.ReasoningPart{Text: addr, ProviderOptions: fantasy.ProviderOptions{openai.Name: meta}},
		fantasy.FilePart{MediaType: "text/plain", Data: []byte(addr)},
		fantasy.ToolResultPart{Output: fantasy.ToolResultOutputContentError{Error: errors.New(addr)}},
		fantasy.ToolResultPart{Output: fantasy.ToolResultOutputContentMedia{Text: addr, Data: "opaque"}},
	}}}
	original := prompt
	m, err := l.maskPrompt(ctx, &prompt)
	require.NoError(t, err)
	require.Equal(t, addr, meta.Summary[0])
	require.Equal(t, addr, original[0].Content[0].(fantasy.ReasoningPart).Text)
	token := prompt[0].Content[0].(fantasy.ReasoningPart).Text
	require.NotEqual(t, addr, token)
	b, err := json.Marshal(prompt)
	require.NoError(t, err)
	require.NotContains(t, string(b), addr)
	require.Contains(t, string(b), "opaque")
	require.Equal(t, map[string]any{"nested": []any{addr}}, restoreObject(m, map[string]any{"nested": []any{token}}))
	_, err = l.Stream(withModelSession(ctx, "absent"), fantasy.Call{Prompt: original})
	require.Error(t, err)
	rows, err := db.New(env.conn).ListSessionMaskings(ctx, "absent")
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestMaskingToolCredentials(t *testing.T) {
	t.Parallel()
	const key = "rk_test_" + "t7Rf3Km5Pw9Qs4Vz6Jx2"
	const args = `{"headers":{"Authorization":"Basic dTpw"},"signature":"abc","requestId":9007199254740993}`
	const result = `{"access_key":["abc"],"items":[{"text":"result ` + key + `"}],"token":"keep"}`
	meta := &openai.ResponsesReasoningMetadata{EncryptedContent: new("signature=unchanged")}
	prompt := fantasy.Prompt{{Content: []fantasy.MessagePart{
		fantasy.ReasoningPart{Text: "ok", ProviderOptions: fantasy.ProviderOptions{openai.Name: meta}},
		fantasy.ToolCallPart{Input: args},
		fantasy.ToolResultPart{Output: fantasy.ToolResultOutputContentText{Text: result}},
	}}}
	m, err := (maskingLanguageModel{}).maskPrompt(t.Context(), &prompt)
	require.NoError(t, err)
	parts := prompt[0].Content
	require.Equal(t, meta, parts[0].(fantasy.ReasoningPart).ProviderOptions[openai.Name])
	input := parts[1].(fantasy.ToolCallPart).Input
	output := parts[2].(fantasy.ToolResultPart).Output.(fantasy.ToolResultOutputContentText).Text
	require.NotContains(t, input, "dTpw")
	require.NotContains(t, input, `"abc"`)
	require.Contains(t, input, "9007199254740993")
	require.NotContains(t, output, `"abc"`)
	require.NotContains(t, output, key)
	require.Contains(t, output, `"token":"keep"`)
	require.Equal(t, args, restoreContent(m, fantasy.ToolCallContent{Input: input}).(fantasy.ToolCallContent).Input)
	require.Equal(t, result, m.RestoreJSON(output))
}

func TestMaskingStructuredGeneration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := newMockLanguageModel(t)
	model := maskingLanguageModel{LanguageModel: base}
	const original = "192.0.2.37"
	prompt := fantasy.Prompt{fantasy.NewUserMessage(original)}
	readToken := func(p fantasy.Prompt) string {
		s := p[0].Content[0].(fantasy.TextPart).Text
		require.NotContains(t, s, original)
		return s
	}
	base.EXPECT().Generate(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (*fantasy.Response, error) {
		token := readToken(call.Prompt)
		return &fantasy.Response{Content: fantasy.ResponseContent{fantasy.TextContent{Text: token}, fantasy.ToolCallContent{Input: `{"address":"` + token + `"}`}}}, nil
	})
	resp, err := model.Generate(ctx, fantasy.Call{Prompt: prompt})
	require.NoError(t, err)
	require.Equal(t, original, resp.Content.Text())
	want := `{"address":"` + original + `"}`
	require.JSONEq(t, want, resp.Content.ToolCalls()[0].Input)
	base.EXPECT().GenerateObject(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
		token := readToken(call.Prompt)
		return &fantasy.ObjectResponse{Object: map[string]any{"address": token}, RawText: `{"address":"` + token + `"}`}, nil
	})
	obj, err := model.GenerateObject(ctx, fantasy.ObjectCall{Prompt: prompt})
	require.NoError(t, err)
	require.JSONEq(t, want, obj.RawText)
	require.Equal(t, map[string]any{"address": original}, obj.Object)
	base.EXPECT().StreamObject(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
		token := readToken(call.Prompt)
		return func(yield func(fantasy.ObjectStreamPart) bool) {
			for _, s := range []string{`{"address":"` + token[:4], token[4:] + `"}`} {
				if !yield(fantasy.ObjectStreamPart{Type: fantasy.ObjectStreamPartTypeTextDelta, Delta: s}) {
					return
				}
			}
			yield(fantasy.ObjectStreamPart{Type: fantasy.ObjectStreamPartTypeObject, Object: map[string]any{"address": token}})
		}, nil
	})
	stream, err := model.StreamObject(ctx, fantasy.ObjectCall{Prompt: prompt})
	require.NoError(t, err)
	var raw string
	for part := range stream {
		if raw == "" {
			require.Equal(t, `{"address":"`, part.Delta)
		}
		raw += part.Delta
		if part.Object != nil {
			require.Equal(t, obj.Object, part.Object)
		}
	}
	require.JSONEq(t, want, raw)
}

func TestMaskingDecision(t *testing.T) {
	t.Parallel()
	const addr = "192.0.2.37"
	options := []fantasy.ChoiceOption{{Name: "one", Description: fantasy.String(addr)}, {Name: "two"}}
	call := fantasy.DecisionCall{
		Input: fantasy.NewUserMessage(`{"a":"` + addr + `"}`).Content,
		Questions: map[string]fantasy.Question{
			"test": fantasy.ChoiceQuestion{Instructions: fantasy.JSONText(map[string]string{"ip": addr}), Options: options},
		},
	}
	require.NoError(t, maskDecision(t.Context(), datamasking.Store{}, &call))
	encoded, err := json.Marshal(call)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), addr)
	require.Equal(t, fantasy.String(addr), options[0].Description)
}
