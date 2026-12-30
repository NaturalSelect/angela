package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func recordingAgent(model fantasy.LanguageModel) resolvedAgent {
	r := largeWindowAgent(model)
	r.Model.AttachmentFormats = AttachmentFormatsFor(google.Name, config.ProviderConfig{}, config.ProviderModel{Model: catwalk.Model{ID: "gemini-2.5-flash"}})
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
	call.Agent.Model.AttachmentFormats = AttachmentFormats{modelID: "text-only"}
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
				pending.Agent.Model.AttachmentFormats = AttachmentFormats{modelID: "text-only"}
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

func TestPDFOnlyAndReplay(t *testing.T) {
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
	pdf := message.Attachment{FileName: "report.pdf", FilePath: "private/report.pdf", MimeType: message.MIMEPDF, Content: []byte("%PDF-1.7")}
	images := largeWindowAgent(model)
	images.Model.CatwalkCfg.SupportsImages = true
	images.Model.AttachmentFormats = AttachmentFormats{modelID: "image-only"}
	call := SessionAgentCall{SessionID: sess.ID, Agent: images, Attachments: []message.Attachment{pdf}}
	_, err = sa.Run(t.Context(), call)
	require.ErrorContains(t, err, "report.pdf")
	stored, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Empty(t, stored)

	pdfOnly := largeWindowAgent(model)
	pdfOnly.Model.AttachmentFormats = AttachmentFormats{SupportsPDF: true}
	call.Agent = pdfOnly
	_, err = sa.Run(t.Context(), call)
	require.NoError(t, err)
	want := []fantasy.FilePart{{Filename: pdf.FileName, MediaType: message.MIMEPDF, Data: pdf.Content}}
	require.Equal(t, want, userFiles(sent[0]))
	require.Contains(t, userTexts(sent[0]), attachmentOnlyPrompt)

	call.Agent, call.Prompt, call.Attachments = images, "next", nil
	_, err = sa.Run(t.Context(), call)
	require.NoError(t, err)
	require.Empty(t, userFiles(sent[1]))
	require.Contains(t, userTexts(sent[1]), "[PDF omitted: report.pdf]")
	call.Agent = pdfOnly
	_, err = sa.Run(t.Context(), call)
	require.NoError(t, err)
	require.Equal(t, want, userFiles(sent[2]))
}

func readResultTexts(t *testing.T, prompt fantasy.Prompt) []string {
	t.Helper()
	var texts []string
	for _, msg := range prompt {
		if msg.Role != fantasy.MessageRoleTool {
			continue
		}
		for _, part := range msg.Content {
			result := part.(fantasy.ToolResultPart)
			text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Output)
			require.True(t, ok, "expected a text result for %s", result.ToolCallID)
			texts = append(texts, text.Text)
		}
	}
	return texts
}

func TestReadPDFOnWireAndReplay(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	data := []byte("%PDF-1.7\n\xff\x00\n%%EOF")
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "report.pdf"), data, 0o600))
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	read := tools.NewReadTool(nil, *env.filetracker, nil, env.workingDir, config.ToolRead{})
	sa, agent := testSessionAgent(env, model, nil, "", read)
	agent.Model.ModelCfg.Provider = "anthropic"
	agent.Model.AttachmentFormats.SupportsPDF = true
	var prompts []fantasy.Prompt
	call := &singleToolCallModel{toolName: toolnames.Read, toolInput: `{"file_path":"report.pdf"}`}
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, c fantasy.Call) (fantasy.StreamResponse, error) {
		prompts = append(prompts, c.Prompt)
		return call.Stream(ctx, c)
	}).Times(4)
	_, err = sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "read the report"})
	require.NoError(t, err)
	want := []fantasy.FilePart{{Filename: "tool-result-1.pdf", MediaType: message.MIMEPDF, Data: data}}
	require.Equal(t, want, userFiles(prompts[1]))

	agent.Model.AttachmentFormats.SupportsPDF = false
	agent.Model.CatwalkCfg.SupportsImages = true
	_, err = sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "next"})
	require.NoError(t, err)
	require.Empty(t, userFiles(prompts[2]))
	require.Equal(t, []string{"[PDF not supported by this model]"}, readResultTexts(t, prompts[2]))

	agent.Model.ModelCfg.Provider = "openai"
	agent.Model.AttachmentFormats.SupportsPDF = true
	_, err = sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "again"})
	require.NoError(t, err)
	require.Equal(t, want, userFiles(prompts[3]))
}

func TestReadRecordingsOnWireAndReplay(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	audio := recordingFixture()
	video := []byte("....ftypisom")
	ogg := []byte("OggS\x00voice")
	weba := []byte("\x1a\x45\xdf\xa3voice")
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, audio.FileName), audio.Content, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "clip.mp4"), video, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "note.ogg"), ogg, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "voice.weba"), weba, 0o600))
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	read := tools.NewReadTool(nil, *env.filetracker, nil, env.workingDir, config.ToolRead{})
	sa, agent := testSessionAgent(env, model, nil, "", read)
	agent.Model.ModelCfg.Provider = google.Name
	agent.Model.AttachmentFormats = recordingAgent(model).Model.AttachmentFormats
	agent.MaxRecordingBytes = int64(len(audio.Content))
	batch := skillToolBatch(
		fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "a", ToolCallName: toolnames.Read, ToolCallInput: `{"file_path":"memo.m4a"}`},
		fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "v", ToolCallName: toolnames.Read, ToolCallInput: `{"file_path":"clip.mp4"}`},
		fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "o", ToolCallName: toolnames.Read, ToolCallInput: `{"file_path":"note.ogg"}`},
		fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "w", ToolCallName: toolnames.Read, ToolCallInput: `{"file_path":"voice.weba"}`},
	)
	var sent fantasy.Prompt
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).Return(batch, nil)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c fantasy.Call) (fantasy.StreamResponse, error) {
		sent = c.Prompt
		return streamOf([]string{"done"}, fantasy.FinishReasonStop), nil
	}).Times(3)
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: agent, Prompt: "compare the recordings"})
	require.NoError(t, err)
	require.Equal(t, []fantasy.FilePart{
		{Filename: "tool-result-a.m4a", MediaType: "audio/m4a", Data: audio.Content},
		{Filename: "tool-result-v.mp4", MediaType: message.MIMEMP4, Data: video},
		{Filename: "tool-result-o.ogg", MediaType: "audio/ogg", Data: ogg},
		{Filename: "tool-result-w.weba", MediaType: "audio/webm", Data: weba},
	}, userFiles(sent))
	const loaded = "[Recording loaded - see attached file]"
	require.Equal(t, []string{loaded, loaded, loaded, loaded}, readResultTexts(t, sent))
	require.Equal(t, fantasy.MessageRoleUser, sent[len(sent)-1].Role)
	require.Len(t, sent[len(sent)-1].Content, 5)

	agent.Model.ModelCfg.Provider = "anthropic"
	agent.Model.CatwalkCfg.SupportsImages = true
	agent.Model.AttachmentFormats = AttachmentFormats{SupportsPDF: true}
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: agent, Prompt: "next"})
	require.NoError(t, err)
	require.Empty(t, userFiles(sent))
	const omitted = "[Recording not supported by this model]"
	require.Equal(t, []string{omitted, omitted, omitted, omitted}, readResultTexts(t, sent))

	agent.Model.ModelCfg.Provider = openai.Name
	agent.Model.AttachmentFormats = AttachmentFormatsFor(openai.Name, config.ProviderConfig{UseResponses: new(true)}, config.ProviderModel{
		Attachments: config.AttachmentTypes{"audio"},
	})
	agent.MaxRecordingBytes = 1
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Agent: agent, Prompt: "listen again"})
	require.NoError(t, err)
	require.Equal(t, []string{loaded, omitted, loaded, loaded}, readResultTexts(t, sent))
	require.Equal(t, []fantasy.FilePart{
		{Filename: "tool-result-a.m4a", MediaType: message.MIMEM4A, Data: audio.Content},
		{Filename: "tool-result-o.ogg", MediaType: "audio/ogg", Data: ogg},
		{Filename: "tool-result-w.weba", MediaType: "audio/webm", Data: weba},
	}, userFiles(sent))
}

func TestAttachmentAdapters(t *testing.T) {
	t.Parallel()
	factory := newModelPrefTestCoordinator(t, nil).models()
	basic := []string{".wav", ".mp3"}
	audio := []string{".wav", ".mp3", ".m4a", ".ogg", ".weba"}
	video := []string{".mp4", ".webm"}
	all := append(audio, video...)
	const gemini = "gemini-2.5-pro"
	for _, tc := range []struct {
		name        string
		typ         catwalk.Type
		id          string
		attachments string
		responses   *bool
		want        []string
	}{
		{"vertex gemini", catwalk.TypeVertexAI, gemini, "", nil, append(all, ".pdf")},
		{"vertex claude", catwalk.TypeVertexAI, "claude-test", `["video","audio"]`, nil, nil},
		{"google alias", google.Name, "gemini-other", "", nil, nil},
		{"google opt in", google.Name, "other", `["image","video","audio"]`, nil, all},
		{"google images only", google.Name, gemini, `true`, nil, nil},
		{"google disabled", google.Name, gemini, `false`, nil, nil},
		{"google empty list", google.Name, gemini, `[]`, nil, nil},
		{"google image and video", google.Name, gemini, `["image","video"]`, nil, video},
		{"google audio only", google.Name, gemini, `["audio"]`, nil, audio},
		{"openai default", openai.Name, "gpt-5.2", "", nil, []string{".pdf"}},
		{"anthropic default", "anthropic", "claude-sonnet-4-5", "", nil, []string{".pdf"}},
		{"anthropic PDF only", "anthropic", "alias", `["pdf"]`, nil, []string{".pdf"}},
		{"google PDF only", google.Name, gemini, `["pdf"]`, nil, []string{".pdf"}},
		{"compatible PDF", openaicompat.Name, "alias", `["pdf"]`, nil, []string{".pdf"}},
		{"openrouter PDF", openrouter.Name, "alias", `["image","pdf"]`, nil, []string{".pdf"}},
		{"openai image only", openai.Name, "gpt-5.2", `true`, nil, nil},
		{"openai responses", openai.Name, "gpt-5.2", `["video","audio"]`, nil, audio},
		{"openai chat", openai.Name, "gpt-5.2", `["audio"]`, new(false), basic},
		{"openai responses without audio", openai.Name, "gpt-5.2", `["video"]`, new(true), nil},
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
			formats := AttachmentFormatsFor(provider.Name(), cfg, model)
			require.ElementsMatch(t, tc.want, formats.Extensions())
		})
	}
}
