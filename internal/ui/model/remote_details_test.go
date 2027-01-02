package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/remote/wire"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/version"
	"github.com/NaturalSelect/angela/internal/workspace"
)

func TestRemoteSessionDeltas(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.state = uiChat
	m.session = &session.Session{
		ID: "s1", Title: "\x1b[31mFirst\x1b[0m\nsteps", TitleTranslation: "Primeros pasos",
		PromptTokens: 120, CompletionTokens: 30, Cost: 0.005,
		Todos: []session.Todo{
			{
				Content: "Test", ActiveForm: "Testing", Status: session.TodoStatusInProgress,
				Translation: session.TodoTranslation{ActiveForm: "Probando"},
			},
			{Content: "Plan", Status: session.TodoStatusCompleted},
		},
	}
	warmCaches(m, false)
	m.updateLayoutAndSize()
	r := startControl(t, m)
	snap := r.attach()
	require.Equal(t, new("First steps"), snap.SessionTitle)
	require.Equal(t, &remote.TurnStatus{Usage: "150", Cost: "$<0.01", TodosDone: 1, TodosTotal: 2}, snap.Turn)
	require.Equal(t, &remote.SessionDetails{}, snap.Details)
	m.Update(plainMsg{})
	require.Equal(t, r.seq, m.control.seq)

	renamed := *m.session
	renamed.Title = "Renamed"
	m.Update(pubsub.Event[session.Session]{Type: pubsub.UpdatedEvent, Payload: renamed})
	require.Equal(t, remote.Changes{SessionTitle: new("Renamed")}, r.receive("session"))
	policy := m.translation
	policy.Enabled = true
	ws.EXPECT().TranslationPolicy().Return(policy)
	m.Update(translationToggledMsg{})
	require.Equal(t, remote.Changes{SessionTitle: new("Primeros pasos")}, r.receive("result"))

	toggle := remote.Input{Kind: "key", Payload: remote.Controls{Ctrl: true, Key: "d"}}
	r.apply(toggle)
	opened := r.receive("key")
	require.Nil(t, opened.Screen)
	require.Nil(t, opened.Panel)
	require.Nil(t, opened.Turn)
	require.Nil(t, opened.SessionTitle)
	require.True(t, opened.Details.Open)
	require.Equal(t, "work", opened.Details.Project)
	require.Equal(t, version.Version, opened.Details.Version)
	require.Equal(t, []remote.Todo{{Text: "Plan", Status: "completed"}, {Text: "Probando", Status: "in_progress"}}, opened.Details.Todos)
	m.Update(plainMsg{})
	require.Equal(t, r.seq, m.control.seq)

	m.session.Todos[0].Translation.ActiveForm = "Verificando"
	m.Update(plainMsg{})
	changed := r.receive("result")
	require.Equal(t, remote.Changes{Details: changed.Details}, changed)
	require.Equal(t, "Verificando", changed.Details.Todos[1].Text)
	m.session.Cost = 1.25
	m.session.EstimatedUsage = true
	m.agentActive.CatwalkCfg.ContextWindow = 100
	m.Update(plainMsg{})
	metrics := r.receive("result")
	require.Equal(t, remote.Changes{Turn: metrics.Turn}, metrics)
	require.Equal(t, "$1.25", metrics.Turn.Cost)
	require.Contains(t, metrics.Turn.Usage, "~100%")
	require.Contains(t, metrics.Turn.Usage, "150/100")

	// NOTE: A new session needs explicit sections even when values match.
	m.session.ID = "s2"
	warmCaches(m, false)
	m.Update(plainMsg{})
	switched := r.receive("result")
	require.Equal(t, new("Primeros pasos"), switched.SessionTitle)
	require.Equal(t, metrics.Turn, switched.Turn)
	require.Equal(t, changed.Details, switched.Details)
	m.openDialog(dialog.RemoteID)
	m.Update(plainMsg{})
	require.True(t, r.receive("pause").Paused)
	m.dialog.CloseDialog(dialog.RemoteID)
	m.Update(plainMsg{})
	resumed := r.receive("snapshot")
	require.Equal(t, switched.SessionTitle, resumed.SessionTitle)
	require.Equal(t, switched.Turn, resumed.Turn)
	require.Equal(t, switched.Details, resumed.Details)

	r.apply(toggle)
	require.Equal(t, &remote.SessionDetails{}, r.receive("key").Details)
	m.state, m.session, m.detailsOpen = uiLanding, nil, true
	m.Update(plainMsg{})
	cleared := r.receive("result")
	require.Equal(t, new(""), cleared.SessionTitle)
	require.Equal(t, &remote.TurnStatus{}, cleared.Turn)
	require.Equal(t, &remote.SessionDetails{}, cleared.Details)
}

func TestRemoteDetailsCachedInventory(t *testing.T) {
	t.Parallel()
	ws := NewMockWorkspace(gomock.NewController(t))
	cwd := filepath.Join(t.TempDir(), "SECRET", "project")
	ws.EXPECT().WorkingDir().Return(cwd).AnyTimes()
	ws.EXPECT().Config().Return(&config.Config{
		Options: &config.Options{DisabledSkills: []string{"angela-config", "SECRET-disabled"}},
		MCP:     config.MCPs{"docs": {}, "other": {}, "private": {}},
	}).AnyTimes()
	m := newBusyUIWithWorkspace(ws)
	m.detailsOpen = true
	m.sessionFiles = []SessionFile{
		{FirstVersion: history.File{Path: filepath.Join(cwd, "src", "main.go"), Content: "SECRET"}, Additions: 3, Deletions: 2},
		{FirstVersion: history.File{Path: "SECRET-unchanged"}},
		{FirstVersion: history.File{Path: filepath.Join(cwd, "..", "elsewhere", "index.html")}, Deletions: 2},
		{FirstVersion: history.File{Path: "../SECRET/file.txt"}, Additions: 1},
		{FirstVersion: history.File{Path: `D:\SECRET\other.txt`}, Additions: 2},
		{FirstVersion: history.File{Path: "../SECRET/" + strings.Repeat("a/", 300) + "long.txt"}, Additions: 1},
	}
	secret := errors.New("SECRET error https://private.example")
	m.lspStates = map[string]workspace.LSPClientInfo{
		"z": {Name: "z", State: lsp.StateError, Error: secret},
		"a": {Name: "a", State: lsp.StateReady},
	}
	m.lspDiagnostics = map[string]lsp.DiagnosticCounts{"a": {Error: 4, Warning: 3}}
	m.mcpStates = map[string]mcp.ClientInfo{
		"other":          {Name: "other", State: mcp.StateError, Error: secret},
		"private":        {Name: "private", State: mcp.StateNeedsAuth, Config: config.MCPConfig{URL: "https://SECRET"}},
		"SECRET-removed": {Name: "SECRET-removed", State: mcp.StateConnected},
		"docs": {
			Name: "docs", State: mcp.StateConnected, Counts: mcp.Counts{Tools: 5, Prompts: 2, Resources: 1},
			Config: config.MCPConfig{URL: "https://SECRET"}, PendingConfig: &config.MCPConfig{Command: "SECRET"},
		},
	}
	m.skillStates = []*skills.SkillState{
		{Name: "custom", Path: "/z/SECRET/SKILL.md"},
		{Name: "custom", Path: "/a/SECRET/SKILL.md", State: skills.StateError, Err: secret},
		{Name: "SECRET-disabled"},
		{Path: "/SECRET/local/SKILL.md"},
	}
	d := m.remoteSessionDetails()
	require.Equal(t, "project", d.Project)
	require.Equal(t, 5, d.FilesTotal)
	require.Equal(t, []remote.ChangedFile{
		{Path: "src/main.go", Added: 3, Removed: 2},
		{Path: "index.html", Removed: 2},
		{Path: "file.txt", Added: 1},
		{Path: "other.txt", Added: 2},
		{Path: "long.txt", Added: 1},
	}, d.Files)
	require.Equal(t, []remote.LanguageServer{{Name: "a", State: "ready", Errors: 4, Warnings: 3}, {Name: "z", State: "error"}}, d.LSP)
	require.Equal(t, 3, d.MCPTotal)
	require.Equal(t, []remote.MCPServer{
		{Name: "docs", State: "connected", Tools: 5, Prompts: 2, Resources: 1},
		{Name: "other", State: "error"},
		{Name: "private", State: "Needs authentication on host"},
	}, d.MCP)
	require.Contains(t, d.Skills, remote.Skill{Name: "custom", State: "error"})
	require.Contains(t, d.Skills, remote.Skill{Name: "local", State: "loaded"})
	require.NotContains(t, d.Skills, remote.Skill{Name: "angela-config", State: "loaded"})
	require.Greater(t, d.SkillsTotal, 2, "builtins must be included")
	items := m.skillStatusItems()
	require.Len(t, items, d.SkillsTotal)
	for i, skill := range d.Skills {
		require.Equal(t, items[i].name, skill.Name)
	}
	require.Equal(t, d, m.remoteSessionDetails())
	encoded, err := json.Marshal(d)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "SECRET")
	require.NotContains(t, string(encoded), "https://")
	require.Equal(t, "/z/SECRET/SKILL.md", m.skillStates[0].Path)
}

func remoteFullDetails(t *testing.T, label string) *UI {
	t.Helper()
	m, _ := remoteUI(t)
	cfg := m.com.Config()
	cfg.MCP = make(config.MCPs)
	m.state, m.detailsOpen = uiChat, true
	m.session = &session.Session{ID: "s1", Title: label}
	m.lspStates = make(map[string]workspace.LSPClientInfo)
	m.mcpStates = make(map[string]mcp.ClientInfo)
	for i := range 35 {
		name := fmt.Sprintf("%02d%s", i, label)
		m.session.Todos = append(m.session.Todos, session.Todo{Content: name, Status: session.TodoStatusPending})
		m.sessionFiles = append(m.sessionFiles, SessionFile{FirstVersion: history.File{Path: name}, Additions: 1})
		m.lspStates[name] = workspace.LSPClientInfo{Name: name}
		cfg.MCP[name] = config.MCPConfig{}
		m.mcpStates[name] = mcp.ClientInfo{Name: name, State: mcp.StateNeedsAuth}
		m.skillStates = append(m.skillStates, &skills.SkillState{Name: name})
	}
	return m
}

func TestRemoteDetailsBounds(t *testing.T) {
	t.Parallel()
	m := remoteFullDetails(t, "\x1b[32m"+strings.Repeat("界", 300)+"SECRET")
	snap := m.projectRemote(true, remote.Panel{}, "")
	d := snap.Details
	require.Equal(t, 35, d.TodosTotal)
	require.Equal(t, 35, d.FilesTotal)
	require.Equal(t, 35, d.LSPTotal)
	require.Equal(t, 35, d.MCPTotal)
	require.Equal(t, 35+len(cachedBuiltinSkills()), d.SkillsTotal)
	require.Len(t, d.Todos, 32)
	require.Len(t, d.Files, 32)
	require.Len(t, d.LSP, 32)
	require.Len(t, d.MCP, 32)
	require.Len(t, d.Skills, 32)
	for _, text := range []string{*snap.SessionTitle, d.Todos[0].Text, d.Files[0].Path, d.LSP[0].Name, d.MCP[0].Name, d.Skills[0].Name} {
		require.NotEmpty(t, text)
		require.True(t, utf8.ValidString(text))
		require.LessOrEqual(t, len(text), 512)
		require.NotContains(t, text, "SECRET")
		require.NotContains(t, text, "\x1b")
	}
	require.Empty(t, m.projectRemote(false, remote.Panel{}, ""))
}

func TestRemoteDetailsEventBudget(t *testing.T) {
	t.Parallel()
	// NOTE: JSON expands each '<' to six bytes, unlike queue accounting.
	m := remoteFullDetails(t, strings.Repeat("<", 512))
	field := strings.Repeat("<", 4096)
	panel := remote.Panel{
		ID: dialog.ArgumentsID, Selected: -1, Input: field,
		Fields: []remote.Field{{Label: "Prompt", Value: field, Focused: true}},
	}
	delta := m.projectRemote(true, panel, strings.Repeat("<", remoteDraftLimit))
	delta.Notice = &remote.Notice{Level: "info", Pending: true, Text: "Generating session title"}
	for range 32 {
		delta.Editor.Attachments = append(delta.Editor.Attachments, strings.Repeat("<", 256))
	}
	delta.Editor.AttachmentCount = len(delta.Editor.Attachments)
	delta.History = &remote.History{Mode: "tail", Cursor: "cursor"}
	for i := range remoteHistoryBudget / remoteHistoryItemBudget {
		item := remote.ChatItem{ID: fmt.Sprintf("item-%d", i), Role: "assistant", Text: strings.Repeat("<", remoteHistoryItemBudget)}
		delta.Viewport.IDs = append(delta.Viewport.IDs, item.ID)
		delta.Viewport.Items = append(delta.Viewport.Items, item)
		delta.History.IDs = append(delta.History.IDs, item.ID)
		delta.History.Items = append(delta.History.Items, item)
	}
	data, err := json.Marshal(remote.Event{Kind: "result", Seq: 1, Payload: delta})
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), wire.MaxEventBytes)
}

func TestRemoteFileUpdateStaysWithSession(t *testing.T) {
	t.Parallel()
	m, ws := remoteUI(t)
	m.state, m.session, m.detailsOpen = uiChat, &session.Session{ID: "s1"}, true
	warmCaches(m, false)
	ws.EXPECT().ListSessionHistory(gomock.Any(), "s1").Return([]history.File{
		{Path: "first.go", Version: 1}, {Path: "first.go", Version: 2, Content: "new"},
	}, nil)
	refresh := m.handleFileEvent(history.File{SessionID: "s1"})
	m.session = &session.Session{ID: "s2"}
	update := refresh()
	m.Update(update)
	require.Empty(t, m.remoteSessionDetails().Files)
	m.session = &session.Session{ID: "s1"}
	m.Update(update)
	require.Equal(t, []remote.ChangedFile{{Path: "first.go", Added: 1}}, m.remoteSessionDetails().Files)
}

func TestRemoteTurnTickAndRetryPrivacy(t *testing.T) {
	pinTTLs(t)
	common.StopTurn()
	t.Cleanup(common.StopTurn)
	m, _ := remoteUI(t)
	m.state, m.detailsOpen = uiChat, true
	m.session = &session.Session{ID: "s1", Title: "Title", PromptTokens: 40, Todos: manyTodos(3)}
	warmCaches(m, true)
	r := startControl(t, m)
	snap := r.attach()
	require.Equal(t, "stop", snap.Turn.Escape)
	require.Empty(t, snap.Turn.Elapsed)
	m.Update(pubsub.Event[notify.Notification]{Payload: notify.Notification{
		Type: notify.TypeAgentRetrying, SessionID: "s1", RetryAttempt: 2, RetryMaxAttempts: 4, RetryDelay: time.Minute,
		SessionTitle: "SECRET title", Message: "SECRET https://private.example",
	}})
	retry := r.receive("result")
	require.Regexp(t, `^Retrying 2/4 \(.+\)$`, *retry.Activity)
	require.Contains(t, m.currentActivity(), "SECRET")
	require.Equal(t, remote.Changes{Activity: retry.Activity}, retry)

	// NOTE: A tick must not sample the inventory, counters or title again.
	m.com.Workspace = NewMockWorkspace(gomock.NewController(t))
	m.session.Title, m.session.PromptTokens, m.session.Todos = "changed", 100, nil
	m.promptQueue = 4
	m.retryStatus.until = time.Time{}
	common.StartTurn()
	m.publishRemoteEvent(spinner.TickMsg{})
	tick := r.receive("result")
	require.NotEmpty(t, tick.Turn.Elapsed)
	expected := *snap.Turn
	expected.Elapsed = tick.Turn.Elapsed
	require.Equal(t, remote.Changes{Turn: &expected, Activity: new("Thinking")}, tick)
}

func TestRemoteEscapeAndQueueRestore(t *testing.T) {
	pinTTLs(t)
	common.StopTurn()
	m, ws := remoteUI(t)
	m.state, m.session = uiChat, &session.Session{ID: "s1"}
	warmCaches(m, true)
	m.textarea.SetValue("draft")
	m.promptQueue, m.promptQueueItems = 1, []message.QueuedPrompt{{Prompt: "follow-up"}}
	r := startControl(t, m)
	snap := r.attach()
	require.Equal(t, &remote.TurnStatus{Queued: 1, Escape: "restore"}, snap.Turn)
	take := r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "esc"}})
	require.Nil(t, r.receive("key").Turn)
	ws.EXPECT().AgentTakeQueuedPrompts("s1").Return(m.promptQueueItems, nil)
	m.Update(workMsg(t, take))
	restored := r.receive("result")
	require.Equal(t, &remote.TurnStatus{Escape: "stop"}, restored.Turn)
	require.Equal(t, "follow-up\n\ndraft", restored.Editor.Draft)
	require.False(t, m.isCanceling)
	require.Equal(t, "confirm", r.key("esc").Turn.Escape)
	m.cancelGesture.deadline = time.Time{}
	m.Update(spinner.TickMsg{})
	require.Equal(t, remote.Changes{Turn: &remote.TurnStatus{Escape: "stop"}}, r.receive("result"))
	m.Update(spinner.TickMsg{})
	require.Equal(t, r.seq, m.control.seq)
	require.Equal(t, "confirm", r.key("esc").Turn.Escape, "expired escape starts a new gesture")
	cancel := r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "esc"}})
	require.Equal(t, "stop", r.receive("key").Turn.Escape)
	gomock.InOrder(
		ws.EXPECT().AgentTakeQueuedPrompts("s1").Return(nil, nil),
		ws.EXPECT().AgentCancel("s1"),
	)
	require.True(t, workMsg(t, cancel).(queuedPromptsTakenMsg).cancelled)
}

func TestRemoteEscapeEligibility(t *testing.T) {
	t.Parallel()
	m, _ := newRunningShell(t)
	hint := func() string {
		return m.remoteTurn(m.remoteTurnMetrics(), true).Escape
	}
	m.agentReady = false
	require.Equal(t, "stop", hint(), "the running shell is cancellable independently of agent readiness")
	m.cancelAgent()
	require.Equal(t, "confirm", hint())
	gesture := m.cancelGesture
	m.cancelGesture.pendingID = "old shell"
	require.Equal(t, "stop", hint())
	m.cancelGesture = gesture
	m.cancelGesture.sessionID = "another session"
	require.Equal(t, "stop", hint())
	m.cancelGesture = gesture
	m.sessionBusyCache.set(true)
	require.Equal(t, "stop", hint())
	m.bangQueues = nil
	require.Empty(t, hint())
	m.agentReady = true
	m.session.ParentSessionID = "root"
	require.Empty(t, hint())
	m.sessionIsBranch = true
	require.Equal(t, "stop", hint())
	m.completionsOpen = true
	require.Empty(t, hint())
	m.completionsOpen = false
	m.dialog.OpenDialog(dialog.NewQuit(m.com))
	require.Empty(t, hint())
	m.dialog.CloseDialog(dialog.QuitID)
	m.activeInline = dialog.NewQuestionForm(m.com.Styles, question.Request{
		ID: "q", Questions: []question.Question{{ID: "1", Type: question.TypeFreeText, Text: "Why?"}},
	})
	require.Empty(t, hint())
	m.focus = uiFocusMain
	require.Equal(t, "stop", hint(), "a parked question does not own escape")
	m.sessionBusyCache.set(false)
	m.backgroundAgentsCache.set(1)
	require.Empty(t, hint())
	m.sessionBusyCache.set(true)
	m.session = nil
	require.Empty(t, hint())
}
