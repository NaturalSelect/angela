package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

func TestRunNonInteractiveTranslation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(data, "messages|@reverse|0.content").String()
		text := "title"
		switch {
		case strings.Contains(last, `target="English"`):
			assert.Contains(t, last, "请解释")
			assert.NotContains(t, string(data), "raw-file")
			text = "<translation>Explain</translation>"
		case strings.Contains(last, `target="Chinese"`):
			assert.Contains(t, last, "working answer")
			assert.NotContains(t, string(data), "raw-file")
			text = "Speaker: assistant\n<translation>交流译文</translation>"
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

func TestRunNonInteractiveTranslationAcrossReload(t *testing.T) {
	fx := newReloadFixture(t)
	stubUpdateDefault(t)
	var translations atomic.Int32
	var active atomic.Pointer[App]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(data, "messages|@reverse|0")
		w.Header().Set("Content-Type", "text/event-stream")
		text := "title"
		switch {
		case strings.Contains(last.Get("content").String(), `target="English"`):
			translations.Add(1)
			text = "<translation>Reload</translation>"
		case strings.Contains(last.Get("content").String(), `target="Chinese"`):
			translations.Add(1)
			text = "<translation>答案</translation>"
		case last.Get("role").String() == "tool":
			assert.Contains(t, last.String(), "nothing is attached to this session to approve it")
			// NOTE: Only the host can reload during an unattended turn.
			_, err := active.Load().Reload(r.Context())
			assert.NoError(t, err)
			text = "Answer"
		case gjson.GetBytes(data, "tools.#").Int() > 0:
			fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_reload","type":"function","function":{"name":"AngelaReload","arguments":"{}"}}]}}]}`+"\n\n")
			fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		fmt.Fprintf(w, `data: {"id":"c2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":%q}}]}`+"\n\n", text)
		fmt.Fprint(w, `data: {"id":"c2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	writeConfig := func(enabled bool) {
		body := fmt.Sprintf(`{
			"options":{"disable_default_providers":true,"translation":{"enabled":%t,"communication_language":"Chinese"}},
			"providers":{"mock":{"id":"mock","name":"Mock","type":"openai","base_url":%q,"api_key":"offline","models":[{"id":"chat","name":"Chat","context_window":128000,"max_tokens":256}]}},
			"slots":{"main":{"provider":"mock","model":"chat"},"chore":{"provider":"mock","model":"chat"}}
		}`, enabled, server.URL+"/v1")
		require.NoError(t, os.WriteFile(filepath.Join(fx.workDir, "angela.json"), []byte(body), 0o600))
	}
	writeConfig(true)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	require.NoError(t, fx.store.ReloadFromDisk(ctx))
	app, err := New(ctx, mustConnectTestDB(t, t.TempDir()), fx.store, fx.app.Skills)
	require.NoError(t, err)
	defer app.Shutdown()
	app.Permissions.SetMode(permission.ModeYolo)
	active.Store(app)
	for _, tc := range []struct {
		enabled bool
		want    string
		calls   int32
	}{{true, "答案", 2}, {false, "Answer", 0}} {
		writeConfig(!tc.enabled)
		var stdout bytes.Buffer
		sess, err := app.Sessions.Create(ctx, "reload")
		require.NoError(t, err)
		final, err := app.RunNonInteractive(ctx, &stdout, "重载", "", "", nil, sess.ID, false)
		require.NoError(t, err)
		require.NoError(t, app.AgentCoordinator.WaitForTranslations(ctx, sess.ID))
		require.Equal(t, !tc.enabled, app.config.TranslationPolicy().Enabled)
		require.Equal(t, tc.want, final)
		require.Equal(t, tc.want+"\n", stdout.String())
		require.Equal(t, tc.calls, translations.Swap(0))
	}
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
		// NOTE: The second send waits for the first flush.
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
	result := completedReply("\nans")
	result.Result.Response.Content = append(result.Result.Response.Content, fantasy.TextContent{Text: "wer"})
	result.Result.Steps = []fantasy.StepResult{{Response: result.Result.Response}, {}}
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
