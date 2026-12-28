package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

func TestTitleTranslationUsesWorkingPromptAndGuidance(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, id := translationCoordinator(t)
	require.NoError(t, c.sessions.Rename(ctx, id, NewSessionTitle))
	finished := make(chan struct{})
	sa := c.rootExecutor.(*sessionAgent)
	generate := sa.generateTitle
	sa.generateTitle = func(ctx context.Context, sessionID, prompt string) {
		defer close(finished)
		generate(ctx, sessionID, prompt)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
		switch {
		case strings.Contains(last, `target="English"`):
			if strings.Contains(last, "突出登录") {
				writeTranslationCompletion(w, "Focus on login")
			} else {
				assert.Contains(t, last, "修复表单")
				writeTranslationCompletion(w, "Fix the form")
			}
		case strings.Contains(last, `target="Chinese"`):
			switch {
			case strings.Contains(last, "Login form"):
				writeTranslationCompletion(w, "登录表单")
			case strings.Contains(last, "Form bug"):
				writeTranslationCompletion(w, "表单问题")
			default:
				writeTranslationCompletion(w, "完成")
			}
		default:
			assert.NotContains(t, string(body), "修复表单")
			assert.NotContains(t, string(body), "突出登录")
			assert.Contains(t, string(body), "Fix the form")
			switch {
			case strings.Contains(last, "Title guidance"):
				assert.Contains(t, last, "Focus on login")
				writeTitleCompletion(w, "Login form", 1, 1)
			case strings.Contains(last, "Generate a concise title"):
				writeTitleCompletion(w, "Form bug", 1, 1)
			default:
				writeTitleCompletion(w, "Done", 1, 1)
			}
		}
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	_, err := c.Run(ctx, id, message.QueuedPrompt{Prompt: "修复表单"})
	require.NoError(t, err)
	require.NoError(t, c.WaitForTranslations(ctx, id))
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	s, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "Form bug", s.DisplayTitle(false))
	require.Equal(t, "表单问题", s.DisplayTitle(true))
	require.NoError(t, c.RegenerateTitle(ctx, id, "突出登录"))
	s, err = c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "Login form", s.Title)
	require.Equal(t, "登录表单", s.DisplayTitle(true))
	require.NoError(t, c.sessions.Rename(ctx, id, "Replacement"))
	s, err = c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "Replacement", s.DisplayTitle(true))
}

func TestTitleTranslationBranchContext(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, id := translationCoordinator(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
		switch {
		case strings.Contains(last, "登录问题"):
			assert.Contains(t, last, `speaker="user"`)
			assert.Contains(t, last, `target="English"`)
			writeTranslationCompletion(w, "Login issue")
		case strings.Contains(last, "Pairing"):
			assert.Contains(t, last, `target="Chinese"`)
			writeTranslationCompletion(w, "配对")
		default:
			writeTranslationCompletion(w, " ")
		}
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	title := c.TranslateTitleInput(ctx, id, "登录问题")
	require.Equal(t, message.BilingualText{Working: "Login issue", Communication: "登录问题"}, title)
	require.NoError(t, c.sessions.RenameWithTranslation(ctx, id, title))
	createUserPrompt(t, c, id, "question")
	step, err := c.messages.Create(ctx, id, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)
	broker := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(broker.Shutdown)
	c.notify = broker
	events := broker.Subscribe(ctx)
	a, resolved := idleBranchAgent(t, nil)
	fork, err := c.forkBranch(ctx, branchParams(a, resolved, id, step.ID), false)
	require.NoError(t, err)
	defer c.branches.Forget(fork.Session.ID)
	require.Contains(t, fork.ForkPrompt, `"Login issue"`)
	require.NotContains(t, fork.ForkPrompt, "登录问题")
	require.Equal(t, "Pairing", fork.Session.Title)
	require.Equal(t, "配对", fork.Session.DisplayTitle(true))
	event := recvNotification(t, events)
	require.Equal(t, notify.TypeBranchForked, event.Type)
	require.Equal(t, "Pairing", event.SessionTitle)
	require.Equal(t, "配对", event.SessionTitleTranslation)
	s, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	s.Title, s.TitleTranslation = "登录问题", ""
	tr, _ := c.newTranslator()
	require.Equal(t, "Login issue", tr.parentTitleForContext(ctx, s))
	s.Title = "未翻译"
	require.NoError(t, c.cfg.SetTranslationEnabled(false))
	require.Empty(t, tr.parentTitleForContext(ctx, s))
	disabled, _ := c.newTranslator()
	require.Equal(t, s.Title, disabled.parentTitleForContext(ctx, s))
}
