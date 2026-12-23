package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

func TestRunNonInteractiveTranslation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(data, "messages|@reverse|0.content").String()
		text := "title"
		switch {
		case strings.Contains(last, "Target language: English"):
			assert.Contains(t, last, "请解释")
			assert.NotContains(t, string(data), "raw-file")
			text = "Explain"
		case strings.Contains(last, "Target language: Chinese"):
			assert.Contains(t, last, "working answer")
			assert.NotContains(t, string(data), "raw-file")
			text = "交流译文"
		case strings.Contains(last, "raw-file"):
			assert.Contains(t, last, "Explain")
			assert.NotContains(t, last, "请解释")
			text = "working answer"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q}}]}\n\n", text)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	app := newRunApp(t, server.URL+"/v1")
	app.config.Config().Options.Translation = &config.TranslationOptions{Enabled: true, CommunicationLanguage: "Chinese"}
	sess, err := app.Sessions.Create(t.Context(), "continuation")
	require.NoError(t, err)
	_, err = app.Messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "old reply"}}, Translation: "旧内容"})
	require.NoError(t, err)
	var stdout bytes.Buffer
	final, err := app.RunNonInteractive(t.Context(), &stdout, "请解释", "", "", nil, sess.ID, false, message.Attachment{FileName: "stdin", MimeType: "text/plain", Content: []byte("raw-file")})
	require.NoError(t, err)
	require.Equal(t, "交流译文", final)
	require.Equal(t, "交流译文\n", stdout.String())
}

func TestTranslatedRunOutputRecoversMissedEventsInOrder(t *testing.T) {
	app := newRunApp(t, newModelServer(t, "unused", nil).URL+"/v1")
	sess, err := app.Sessions.Create(t.Context(), "run")
	require.NoError(t, err)
	add := func(role message.MessageRole, text, translation string) message.Message {
		m, err := app.Messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: role, Parts: []message.ContentPart{message.TextContent{Text: text}}, Translation: translation})
		require.NoError(t, err)
		return m
	}
	old := add(message.Assistant, "old", "旧译文")
	add(message.User, "<loaded_skill>skip", "")
	add(message.User, "原文", "")
	add(message.Assistant, "first", "")
	add(message.Tool, "tool", "")
	middle := add(message.Assistant, "middle", "中间")
	last := add(message.Assistant, "last", "末尾")
	add(message.Assistant, "later", "下一轮")
	var stdout, warnings bytes.Buffer
	out := translatedRunOutput{output: &stdout, warnings: &warnings, sessionID: sess.ID, messages: app.Messages, after: old.ID}
	require.NoError(t, out.flush(t.Context(), middle.ID, false))
	require.Equal(t, "first\n中间", stdout.String())
	out.endID = last.ID
	require.NoError(t, out.flush(t.Context(), old.ID, false))
	require.Equal(t, "first\n中间", stdout.String())
	coord := NewMockCoordinator(gomock.NewController(t))
	coord.EXPECT().WaitForTranslations(gomock.Any(), sess.ID).Return(nil)
	done := make(chan agent.RunResult, 1)
	result := completedReply("last")
	result.MessageID = last.ID
	done <- result
	final, err := out.stream(t.Context(), coord, nil, done, func() {}, false)
	require.NoError(t, err)
	require.Equal(t, "末尾", final)
	require.Equal(t, "first\n中间\n末尾\n", stdout.String())
	require.Equal(t, 1, strings.Count(warnings.String(), "Input translation failed"))
	require.Equal(t, 1, strings.Count(warnings.String(), "Reply translation failed"))
}

func TestTranslatedRunStreamsWhileWaitingAndReusesLastText(t *testing.T) {
	app := newRunApp(t, newModelServer(t, "unused", nil).URL+"/v1")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sess, err := app.Sessions.Create(ctx, "run")
	require.NoError(t, err)
	reply, err := app.Messages.Create(ctx, sess.ID, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "answer"}}, Translation: "答案"})
	require.NoError(t, err)
	last, err := app.Messages.Create(ctx, sess.ID, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.ToolCall{ID: "tool", Name: "Read"}}})
	require.NoError(t, err)
	var stdout, warnings bytes.Buffer
	out := translatedRunOutput{output: &stdout, warnings: &warnings, sessionID: sess.ID, messages: app.Messages}
	events := make(chan pubsub.Event[message.Message])
	coord := NewMockCoordinator(gomock.NewController(t))
	coord.EXPECT().WaitForTranslations(gomock.Any(), sess.ID).DoAndReturn(func(ctx context.Context, _ string) error {
		// NOTE: An unbuffered second send completes only after the first flush.
		for range 2 {
			select {
			case events <- pubsub.Event[message.Message]{Type: message.TranslationEvent, Payload: reply}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		assert.Equal(t, "答案", stdout.String())
		return nil
	})
	done := make(chan agent.RunResult, 1)
	result := completedReply("answer")
	result.MessageID, result.Text = last.ID, ""
	done <- result
	close(done)
	final, err := out.stream(ctx, coord, events, done, func() {}, false)
	require.NoError(t, err)
	require.Equal(t, "答案", final)
	require.Equal(t, "答案\n", stdout.String())
	require.Empty(t, warnings.String())
}

func TestTranslatedRunWithoutTranscriptUsesModelResponse(t *testing.T) {
	app := newRunApp(t, newModelServer(t, "unused", nil).URL+"/v1")
	sess, err := app.Sessions.Create(t.Context(), "run")
	require.NoError(t, err)
	var stdout bytes.Buffer
	out := translatedRunOutput{output: &stdout, warnings: io.Discard, sessionID: sess.ID, messages: app.Messages}
	coord := NewMockCoordinator(gomock.NewController(t))
	coord.EXPECT().WaitForTranslations(gomock.Any(), sess.ID).Return(nil)
	done := make(chan agent.RunResult, 1)
	done <- completedReply("answer")
	final, err := out.stream(t.Context(), coord, nil, done, func() {}, false)
	require.NoError(t, err)
	require.Equal(t, "answer", final)
	require.Equal(t, "answer\n", stdout.String())
}

func TestTranslatedRunOutputCancelDoesNotWaitOrWarn(t *testing.T) {
	app := newRunApp(t, newModelServer(t, "unused", nil).URL+"/v1")
	sess, err := app.Sessions.Create(t.Context(), "run")
	require.NoError(t, err)
	partial, err := app.Messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)
	partial.AppendContent("partial")
	require.NoError(t, app.Messages.Update(t.Context(), partial))
	var stdout, warnings bytes.Buffer
	out := translatedRunOutput{output: &stdout, warnings: &warnings, sessionID: sess.ID, messages: app.Messages}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	events := make(chan pubsub.Event[message.Message])
	final, err := out.stream(ctx, NewMockCoordinator(gomock.NewController(t)), events, nil, func() {}, false)
	require.ErrorIs(t, err, agent.ErrRequestCancelled)
	require.Empty(t, final)
	require.Equal(t, "partial\n", stdout.String())
	require.Empty(t, warnings.String())
}
