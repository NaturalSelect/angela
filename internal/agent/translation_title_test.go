package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/session"
)

func TestTitleTranslationUsesWorkingPromptAndGuidance(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, id := translationCoordinator(t)
	require.NoError(t, c.sessions.Rename(ctx, id, NewSessionTitle))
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
	require.Empty(t, s.TitleWorkingLanguage)
}

func TestManualTitleFallbackWarnsOutsideTheEditedSession(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	broker := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(broker.Shutdown)
	c.notify = broker
	events := broker.Subscribe(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTranslationCompletion(w, " ")
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	title := c.TranslateTitleInput(t.Context(), id, "登录问题")
	require.Equal(t, message.BilingualText{Working: "登录问题"}, title)
	event := recvNotification(t, events)
	require.Equal(t, notify.TypeTranslationFailed, event.Type)
	require.Empty(t, event.SessionID)
	require.Contains(t, event.Message, "Title translation failed")
}

func TestManualTranslationPreservedWhenWorkingTitleMatchesPlaceholder(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	ctx := WithInitialTitle(t.Context(), NewSessionTitle)
	title := message.BilingualText{Working: NewSessionTitle, WorkingLanguage: "English", Communication: "新会话"}
	require.NoError(t, c.sessions.RenameWithTranslation(ctx, id, title))
	for _, automatic := range []*sessionTitle{{text: message.BilingualText{Working: "Generated"}}, nil} {
		require.NoError(t, c.saveAutomaticTitle(ctx, id, automatic))
		s, err := c.sessions.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, title.Communication, s.DisplayTitle(true))
		require.Equal(t, title.Working, s.Title)
	}
}

type renameAfterStep struct{ session.Service }

func (s renameAfterStep) SaveStep(ctx context.Context, step session.Session) (session.Session, error) {
	snapshot, err := s.Service.SaveStep(ctx, step)
	if err != nil {
		return snapshot, err
	}
	return snapshot, s.RenameWithTranslation(ctx, step.ID, message.BilingualText{Working: "New", Communication: "新标题"})
}

func TestCompletionUsesRenameAfterFinalStep(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	ctx := t.Context()
	s, err := env.sessions.Create(ctx, "Old")
	require.NoError(t, err)
	require.NoError(t, env.sessions.RenameWithTranslation(ctx, s.ID, message.BilingualText{Working: "Old", Communication: "旧标题"}))
	env.sessions = renameAfterStep{env.sessions}
	a, events := newNotifyTestAgent(t, env)
	_, resolved := testSessionAgent(env, fastModel{}, nil, "system")
	_, err = a.Run(ctx, SessionAgentCall{SessionID: s.ID, Agent: resolved, Prompt: "Hello"})
	require.NoError(t, err)
	event := recvNotification(t, events)
	require.Equal(t, notify.TypeAgentFinished, event.Type)
	require.Equal(t, "New", event.SessionTitle)
	require.Equal(t, "新标题", event.SessionTitleTranslation)
}

func TestAbandonBranchDuringTitleTranslation(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"foreground", "background"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c := newBackgroundTestCoordinator(t)
			c.cfg.Config().Options.Translation = &config.TranslationOptions{
				Enabled: true, WorkingLanguage: "English", CommunicationLanguage: "Chinese",
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			parent, err := c.sessions.Create(ctx, NewSessionTitle)
			require.NoError(t, err)
			id := parent.ID
			step, err := c.messages.Create(ctx, id, message.CreateMessageParams{Role: message.Assistant})
			require.NoError(t, err)
			started := make(chan struct{})
			canceled := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(started)
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-ctx.Done():
				}
			}))
			defer server.Close()
			setMockProviderBaseURL(t, c, server.URL)
			seen := make(chan string, 1)
			a, resolved := idleBranchAgent(t, seen)
			resolved.Model.ModelCfg.Provider = "mock"
			params := branchParams(a, resolved, id, step.ID)
			done := make(chan tools.Result, 1)
			go func() {
				if mode == "background" {
					done <- c.launchBackgroundBranch(ctx, params, config.AgentPlan, params.SessionTitle)
				} else {
					done <- c.runBranchAgent(ctx, params)
				}
			}()
			awaitScheduling(t, started)
			children, err := c.SubSessions(ctx, id)
			require.NoError(t, err)
			require.Len(t, children, 1)
			child := children[0]
			require.Equal(t, tools.SubSessionRunning, child.Status)
			require.False(t, c.IsSessionBranch(child.ID))
			require.True(t, c.AbandonBranch(child.ID))
			awaitScheduling(t, canceled)
			response := awaitScheduling(t, done).Response()
			if mode == "background" {
				require.False(t, response.IsError, response.Content)
				launch := backgroundBranchLaunch{parentID: id}
				notice := launch.awaitNotice(t, c)
				require.Equal(t, tools.BackgroundAgentStopped, notice.Status)
				require.Equal(t, tools.AgentID(c.sessions, step.ID, params.ToolCallID), notice.AgentID)
			} else {
				require.True(t, response.StopTurn, response.Content)
				require.Equal(t, branchAbandonedMessage, response.Content)
			}
			require.Empty(t, seen, "an abandoned fork must not run its opening turn")
			require.False(t, c.AbandonBranch(child.ID))
			require.Equal(t, tools.SubSessionStopped, c.subSessions.childrenOf(id)[0].Status)
		})
	}
}

func TestFailedForkRemovesPreparingBranch(t *testing.T) {
	t.Parallel()
	c, id := translationCoordinator(t)
	c.subSessions = newSubSessionTree()
	a, resolved := idleBranchAgent(t, nil)
	params := branchParams(a, resolved, id, "missing")
	_, err := c.forkBranch(t.Context(), params, false)
	require.Error(t, err)
	children := c.subSessions.childrenOf(id)
	require.Len(t, children, 1)
	require.Equal(t, tools.SubSessionFailed, children[0].Status)
	require.False(t, c.AbandonBranch(children[0].ID))
}

func TestTitleTranslationForkAfterWorkingLanguageChange(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, id := translationCoordinator(t)
	parent, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	summary, err := c.messages.Create(ctx, id, message.CreateMessageParams{
		Role: message.Assistant, IsSummaryMessage: true,
		Parts: []message.ContentPart{message.TextContent{Text: "inherited summary marker"}},
	})
	require.NoError(t, err)
	parent.SummaryMessageID = summary.ID
	parent.Title, parent.TitleTranslation, parent.TitleWorkingLanguage = "Login issue", "登录问题", "English"
	_, err = c.sessions.Save(ctx, parent)
	require.NoError(t, err)
	c.cfg.Config().Options.Translation.WorkingLanguage = "Japanese"
	createUserPrompt(t, c, id, "question")
	step, err := c.messages.Create(ctx, id, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)
	a, resolved := idleBranchAgent(t, nil)
	params := branchParams(a, resolved, id, step.ID)
	childID := c.sessions.CreateAgentToolSessionID(step.ID, params.ToolCallID)
	var requests atomic.Int32
	bothStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		last := gjson.GetBytes(body, "messages|@reverse|0.content").String()
		// NOTE: Neither translation can finish until both have started.
		if requests.Add(1) == 2 {
			close(bothStarted)
		}
		select {
		case <-bothStarted:
		case <-ctx.Done():
			t.Error("fork translations did not overlap")
			return
		}
		if strings.Contains(last, "登录问题") {
			assert.Contains(t, last, `target="Japanese"`)
			writeTranslationCompletion(w, "ログインの問題")
			return
		}
		assert.Contains(t, last, "Pairing")
		assert.Contains(t, string(body), "inherited summary marker")
		child, err := c.sessions.Get(ctx, childID)
		assert.NoError(t, err)
		assert.NotEmpty(t, child.BaseMessageID)
		assert.NotEmpty(t, child.SummaryMessageID)
		assert.NotEqual(t, summary.ID, child.SummaryMessageID)
		assert.NoError(t, c.sessions.Rename(ctx, childID, "Chosen child"))
		writeTranslationCompletion(w, "配对")
	}))
	defer server.Close()
	setMockProviderBaseURL(t, c, server.URL)
	broker := pubsub.NewBroker[notify.Notification]()
	t.Cleanup(broker.Shutdown)
	c.notify = broker
	events := broker.Subscribe(ctx)
	fork, err := c.forkBranch(ctx, params, false)
	require.NoError(t, err)
	defer c.branches.Forget(childID)
	require.EqualValues(t, 2, requests.Load())
	require.Contains(t, fork.ForkPrompt, "ログインの問題")
	require.NotContains(t, fork.ForkPrompt, parent.Title)
	stored, err := c.sessions.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, parent.Title, stored.Title)
	require.Equal(t, parent.TitleTranslation, stored.TitleTranslation)
	require.Equal(t, parent.TitleWorkingLanguage, stored.TitleWorkingLanguage)
	child, err := c.sessions.Get(ctx, childID)
	require.NoError(t, err)
	require.Equal(t, "Chosen child", child.Title)
	require.Empty(t, child.TitleTranslation)
	require.Empty(t, child.TitleWorkingLanguage)
	require.Equal(t, child.Title, fork.Session.Title)
	event := recvNotification(t, events)
	require.Equal(t, notify.TypeBranchForked, event.Type)
	require.Equal(t, child.Title, event.SessionTitle)
	require.Empty(t, event.SessionTitleTranslation)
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
	require.Equal(t, message.BilingualText{Working: "Login issue", WorkingLanguage: "English", Communication: "登录问题"}, title)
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
	require.Equal(t, "English", s.TitleWorkingLanguage)
	require.Equal(t, "English", fork.Session.TitleWorkingLanguage)
	s.Title, s.TitleTranslation, s.TitleWorkingLanguage = "登录问题", "", ""
	tr, _ := c.newTranslator()
	require.Equal(t, "Login issue", tr.parentTitleForContext(ctx, s))
	s.Title = "未翻译"
	require.NoError(t, c.cfg.SetTranslationEnabled(false))
	require.Empty(t, tr.parentTitleForContext(ctx, s))
	disabled, _ := c.newTranslator()
	require.Equal(t, s.Title, disabled.parentTitleForContext(ctx, s))
}
