package agent

import (
	"context"
	"encoding/json"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
)

func recordingAgent(model fantasy.LanguageModel) resolvedAgent {
	r := largeWindowAgent(model)
	r.Model.RecordingFormats = RecordingFormatsFor(google.Name, config.ProviderConfig{}, config.ProviderModel{Model: catwalk.Model{ID: "gemini-2.5-flash"}})
	r.MaxRecordingBytes = 100
	return r
}

func recordingFixture() message.Attachment {
	return message.Attachment{FileName: "memo.m4a", FilePath: "private/memo.m4a", MimeType: "audio/mp4", Content: []byte("....ftypM4A ")}
}

func userFiles(prompt fantasy.Prompt) []fantasy.FilePart {
	var files []fantasy.FilePart
	for _, msg := range prompt {
		if msg.Role != fantasy.MessageRoleUser {
			continue
		}
		for _, part := range msg.Content {
			if file, ok := fantasy.AsMessagePart[fantasy.FilePart](part); ok {
				files = append(files, file)
			}
		}
	}
	return files
}

func TestRecordingRejectedBeforeStorage(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	call := SessionAgentCall{SessionID: sess.ID, Agent: recordingAgent(model), Prompt: "listen", Attachments: []message.Attachment{recordingFixture()}}
	call.Agent.MaxRecordingBytes = 1
	_, err = sa.Run(t.Context(), call)
	require.ErrorContains(t, err, "recording limit")
	call.Agent.Model.RecordingFormats = RecordingFormats{modelID: "text-only"}
	_, err = sa.Run(t.Context(), call)
	require.ErrorContains(t, err, "text-only")
	require.ErrorContains(t, err, "memo.m4a")
	require.ErrorContains(t, err, "switch models")
	stored, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Empty(t, stored)
	require.False(t, sa.IsSessionBusy(sess.ID))
}

func TestRecordingOnlyFoldAndReplay(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	var sent []fantasy.Prompt
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c fantasy.Call) (fantasy.StreamResponse, error) {
		sent = append(sent, c.Prompt)
		return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
	}).Times(3)
	agent := recordingAgent(model)
	recording := recordingFixture()
	agent.MaxRecordingBytes = int64(len(recording.Content))
	clip := message.Attachment{FileName: "clip.mp4", FilePath: "secret/clip.mp4", MimeType: "video/mp4", Content: []byte("....ftypisom")}
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "also watch", Attachments: []message.Attachment{clip}})
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: agent, Attachments: []message.Attachment{recording}})
	require.NoError(t, err)
	require.Len(t, sent, 1)
	require.Contains(t, userTexts(sent[0]), attachmentOnlyPrompt)
	require.Contains(t, userTexts(sent[0]), "also watch")
	want := []fantasy.FilePart{{Filename: "memo.m4a", MediaType: "audio/m4a", Data: recording.Content}, {Filename: "clip.mp4", MediaType: "video/mp4", Data: clip.Content}}
	require.Equal(t, want, userFiles(sent[0]))

	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: largeWindowAgent(model), Prompt: "next"})
	require.NoError(t, err)
	require.Empty(t, userFiles(sent[1]))
	require.Contains(t, userTexts(sent[1]), "[recording omitted: memo.m4a]")
	require.Contains(t, userTexts(sent[1]), "[recording omitted: clip.mp4]")

	agent.MaxRecordingBytes = 1
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: agent, Prompt: "again"})
	require.NoError(t, err)
	require.Equal(t, want, userFiles(sent[2]))
	stored, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	history, _ := sa.preparePrompt(stored, false)
	files := userFiles(history)
	require.Len(t, files, 2)
	require.Equal(t, recording.MimeType, files[0].MediaType)
	require.Equal(t, recording.FilePath, files[0].Filename)
}

func TestRecordingDeferredInOrder(t *testing.T) {
	t.Parallel()
	sa, env := summarizeGomockEnv(t)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	var sent []fantasy.Prompt
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c fantasy.Call) (fantasy.StreamResponse, error) {
		sent = append(sent, c.Prompt)
		return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
	}).Times(2)
	for _, call := range []SessionAgentCall{
		{Prompt: "before"}, {Prompt: "listen", Attachments: []message.Attachment{recordingFixture()}}, {Prompt: "after"},
	} {
		call.SessionID = sess.ID
		call.Agent = recordingAgent(model)
		sa.enqueueCall(call)
	}
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: largeWindowAgent(model), Prompt: "start"})
	require.NoError(t, err)
	require.Len(t, sent, 2)
	require.Contains(t, userTexts(sent[0]), "before")
	require.NotContains(t, userTexts(sent[0]), "listen")
	require.NotContains(t, userTexts(sent[0]), "after")
	require.Empty(t, userFiles(sent[0]))
	require.Contains(t, userTexts(sent[1]), "listen")
	require.Contains(t, userTexts(sent[1]), "after")
	require.Len(t, userFiles(sent[1]), 1)
	require.Empty(t, sa.QueuedPromptsList(sess.ID))
}

func TestQueuedRecordingModelSwitch(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"submitted", "editor", "withdrawn"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			sa, env := summarizeGomockEnv(t)
			sess, err := env.sessions.Create(t.Context(), "session")
			require.NoError(t, err)
			model := newMockLanguageModel(t)
			owner := sa.registerTurn(t.Context(), sess.ID)
			defer owner.cancel()
			call := SessionAgentCall{SessionID: sess.ID, Agent: recordingAgent(model), Prompt: "listen", Attachments: []message.Attachment{recordingFixture()}}
			call.Resolve = func(_ context.Context, pending SessionAgentCall) (SessionAgentCall, error) {
				pending.Agent = largeWindowAgent(model)
				pending.Agent.Model.RecordingFormats = RecordingFormats{modelID: "text-only"}
				return pending, nil
			}
			var completed []RunResult
			if mode == "submitted" {
				call.RunID = "pending"
				call.onComplete = func(result RunResult) { completed = append(completed, result) }
			}
			_, err = sa.Run(t.Context(), call)
			require.NoError(t, err)
			var order DispatchOrder
			slot := order.Reserve(sess.ID)
			defer slot.Release()
			ctx := slot.Wait(t.Context())
			want := []message.QueuedPrompt{{Prompt: call.Prompt, Attachments: call.Attachments}}
			if mode == "withdrawn" {
				textOnly := largeWindowAgent(model)
				fold, _ := sa.drainQueueForStep(sess.ID, &textOnly)
				require.Empty(t, fold)
				require.Equal(t, want, sa.TakeQueuedPrompts(sess.ID))
				require.Nil(t, sa.dequeueNext(ctx, SessionAgentCall{SessionID: sess.ID}, owner, false))
				return
			}
			handoff := sa.dequeueNext(ctx, SessionAgentCall{SessionID: sess.ID}, owner, false)
			require.NotNil(t, handoff)
			_, err = sa.runDequeued(ctx, handoff)
			require.ErrorContains(t, err, "text-only")
			if mode == "submitted" {
				require.Len(t, completed, 1)
				require.Equal(t, call.RunID, completed[0].RunID)
				require.ErrorIs(t, completed[0].Err, err)
			} else {
				require.Equal(t, want, slot.UnsavedPrompts())
			}
			require.False(t, sa.IsSessionBusy(sess.ID))
			stored, err := env.messages.List(t.Context(), sess.ID)
			require.NoError(t, err)
			require.Empty(t, stored)
		})
	}
}

func TestRecordingAdapters(t *testing.T) {
	t.Parallel()
	factory := newModelPrefTestCoordinator(t, nil).models()
	basic := []string{".wav", ".mp3"}
	audio := []string{".wav", ".mp3", ".m4a"}
	video := []string{".mp4", ".webm"}
	all := []string{".wav", ".mp3", ".m4a", ".mp4", ".webm"}
	const gemini = "gemini-2.5-pro"
	for _, tc := range []struct {
		name        string
		typ         catwalk.Type
		id          string
		attachments string
		responses   *bool
		want        []string
	}{
		{"vertex gemini", catwalk.TypeVertexAI, gemini, "", nil, all},
		{"vertex claude", catwalk.TypeVertexAI, "claude-test", `["video","audio"]`, nil, nil},
		{"google alias", google.Name, "gemini-other", "", nil, nil},
		{"google opt in", google.Name, "other", `["image","video","audio"]`, nil, all},
		{"google images only", google.Name, gemini, `true`, nil, nil},
		{"google disabled", google.Name, gemini, `false`, nil, nil},
		{"google empty list", google.Name, gemini, `[]`, nil, nil},
		{"google image and video", google.Name, gemini, `["image","video"]`, nil, video},
		{"google audio only", google.Name, gemini, `["audio"]`, nil, audio},
		{"openai image only", openai.Name, "gpt-5.2", `true`, nil, nil},
		{"openai responses", openai.Name, "gpt-5.2", `["video","audio"]`, nil, audio},
		{"compatible defaults", openaicompat.Name, gemini, "", nil, nil},
		{"compatible forced", openaicompat.Name, gemini, `["video","audio"]`, new(true), audio},
		{"compatible chat", openaicompat.Name, "gpt-5.2", `["video","audio"]`, nil, basic},
		{"azure ignores forced on", azure.Name, "alias", `["video","audio"]`, new(true), basic},
		{"azure ignores forced off", azure.Name, "gpt-5.2", `["audio"]`, new(false), audio},
		{"openrouter", openrouter.Name, gemini, `["video","audio"]`, nil, basic},
		{"vercel", vercel.Name, gemini, `["video","audio"]`, nil, basic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.ProviderConfig{ID: "gateway", Type: tc.typ, APIKey: "test", UseResponses: tc.responses}
			if tc.typ == catwalk.TypeVertexAI {
				cfg.ExtraParams = map[string]string{"project": "test", "location": "us-central1"}
			} else if tc.typ != openrouter.Name {
				cfg.BaseURL = "https://relay.invalid"
			}
			model := config.ProviderModel{Model: catwalk.Model{ID: tc.id, SupportsImages: true}}
			if tc.attachments != "" {
				require.NoError(t, json.Unmarshal([]byte(`{"supports_attachments":`+tc.attachments+`}`), &model))
			}
			provider, err := factory.buildProvider(cfg, model, false, false)
			require.NoError(t, err)
			formats := RecordingFormatsFor(provider.Name(), cfg, model)
			require.ElementsMatch(t, tc.want, formats.Extensions())
		})
	}
}
