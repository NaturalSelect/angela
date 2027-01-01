package model

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// recordedEdit is one AgentEditActive call.
type recordedEdit struct {
	sessionID string
	edit      config.ActiveAgentEdit
}

// stubAgentEditActive wires AgentEditActive on ws to apply the edit to
// *active exactly like the server would (a ToggleThink flips it, an
// explicit Think sets it) and returns the updated value — mirroring the
// server's read-modify-write semantics, where a toggle resolves against
// the session's own state rather than the caller's. Every call is also
// recorded into *edits, so tests can assert on what was sent and for
// which session.
func stubAgentEditActive(ws *MockWorkspace, active *workspace.ActiveAgent, edits *[]recordedEdit) {
	ws.EXPECT().AgentEditActive(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, sessionID string, edit config.ActiveAgentEdit) (workspace.ActiveAgent, error) {
			*edits = append(*edits, recordedEdit{sessionID: sessionID, edit: edit})
			switch {
			case edit.ToggleThink:
				active.Think = !active.Think
			case edit.Think != nil:
				active.Think = *edit.Think
			}
			return *active, nil
		}).AnyTimes()
}

// TestActiveAgentIsScopedToTheCurrentSession pins that the memoized agent
// is never rendered for a session it was not probed for. The probe runs
// off-thread, so between a session switch and the next result the cache
// still holds the previous session's agent — showing it would tell the
// user this session runs on a model it does not.
func TestActiveAgentIsScopedToTheCurrentSession(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	active := workspace.ActiveAgent{ModelCfg: config.SelectedModel{Model: "s1-model"}}
	warmCaches(m, false)
	m.agentActive = active
	stubBusyProbe(ws, true, false, permission.ModeManual, &active)

	got := m.activeAgent()
	require.NotNil(t, got, "precondition: the probe landed for this session")
	require.Equal(t, "s1-model", got.ModelCfg.Model)

	// The user opens another session; its probe has not landed yet.
	m.session = &session.Session{ID: "s2"}
	require.Nil(t, m.activeAgent(),
		"the previous session's agent must not be shown for the new one")

	// Once the probe lands for s2, its own agent renders. Reassigning
	// active is visible to stubBusyProbe's closure on its next call, the
	// same mutable-fixture shape countingWorkspace's active field had.
	active = workspace.ActiveAgent{ModelCfg: config.SelectedModel{Model: "s2-model"}}
	runCmds(m, m.dispatchBusyRefresh())

	got = m.activeAgent()
	require.NotNil(t, got)
	require.Equal(t, "s2-model", got.ModelCfg.Model,
		"the refreshed agent must be the one belonging to the open session")
}

func TestActiveAgentProbeDoesNotLogCredentials(t *testing.T) {
	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true)
	ws.EXPECT().AgentIsBusy().Return(false)
	ws.EXPECT().AgentSessionStatus("s1").Return(false, 0)
	ws.EXPECT().AgentActive(gomock.Any(), "s1").Return(workspace.ActiveAgent{}, errors.New("provider rejected test-credential"))
	ws.EXPECT().PermissionMode().Return(permission.ModeManual)

	var logs bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	msg := m.dispatchBusyRefresh()().(busyStateMsg)

	require.False(t, msg.activeKnown)
	require.Contains(t, logs.String(), "Failed to probe the session's active agent")
	require.NotContains(t, logs.String(), "test-credential")
}

func TestActiveAgentEditKeepsProviderErrorsOutOfLogs(t *testing.T) {
	pinTTLs(t)
	m, ws := newMockBusyUI(t)
	warmCaches(m, false)
	provider := config.ProviderConfig{APIKey: "fixture-marker-${MISSING}"}
	resolver := config.NewShellVariableResolver(env.New(), config.WithExpander(func(context.Context, string, []string) (string, error) {
		return "", errors.New("missing variable")
	}))
	_, err := provider.ResolveAPIKey(resolver)
	require.ErrorContains(t, err, "fixture-marker")
	ws.EXPECT().AgentEditActive(gomock.Any(), "s1", config.ActiveAgentEdit{ToggleThink: true}).Return(workspace.ActiveAgent{}, err)

	var logs bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	commands := sequencedCmds(m.toggleThinkingCmd()())
	require.NotEmpty(t, commands)
	m.Update(commands[0]())
	require.Equal(t, util.InfoTypeError, m.status.msg.Type)
	require.Equal(t, err.Error(), m.status.msg.Msg)
	require.NotContains(t, logs.String(), "fixture-marker")
}

// TestRuntimeEditsGoToTheSessionNotTheConfig pins the point of the whole
// refactor at the UI edge: switching variant, model or thinking mode
// edits the session's own agent instance. UpdatePreferredModel and the
// other config-writing methods are deliberately left unstubbed, so a
// call that still reached for global config would fail the test rather
// than pass quietly.
func TestRuntimeEditsGoToTheSessionNotTheConfig(t *testing.T) {
	tests := []struct {
		name   string
		active workspace.ActiveAgent
		act    func(m *UI)
		want   func(t *testing.T, edit config.ActiveAgentEdit)
	}{
		{
			name: "variant",
			act:  func(m *UI) { runCmds(m, m.handleSelectVariants(config.VariantStack{"fast"})) },
			want: func(t *testing.T, edit config.ActiveAgentEdit) {
				require.NotNil(t, edit.Variant)
				require.Equal(t, config.VariantStack{"fast"}, *edit.Variant)
			},
		},
		{
			name: "a stack of several variants",
			act:  func(m *UI) { runCmds(m, m.handleSelectVariants(config.VariantStack{"deep", "fast"})) },
			want: func(t *testing.T, edit config.ActiveAgentEdit) {
				require.NotNil(t, edit.Variant)
				require.Equal(t, config.VariantStack{"deep", "fast"}, *edit.Variant, "the whole stack travels in one edit")
			},
		},
		{
			name:   "clearing the variant back to the baseline",
			active: workspace.ActiveAgent{Variants: config.VariantStack{"fast"}},
			act:    func(m *UI) { runCmds(m, m.handleSelectVariants(nil)) },
			want: func(t *testing.T, edit config.ActiveAgentEdit) {
				require.NotNil(t, edit.Variant, "the baseline is a value, not an absent field")
				require.Empty(t, *edit.Variant)
			},
		},
		{
			name:   "thinking mode",
			active: workspace.ActiveAgent{Think: false},
			act:    func(m *UI) { runCmds(m, m.toggleThinkingCmd()) },
			want: func(t *testing.T, edit config.ActiveAgentEdit) {
				require.True(t, edit.ToggleThink, "a flip is sent as an intent, not a value")
				require.Nil(t, edit.Think, "the value must be resolved server-side")
			},
		},
		{
			name:   "agent",
			active: workspace.ActiveAgent{AgentID: "coder"},
			act:    func(m *UI) { runCmds(m, m.handleSelectAgent(dialog.ActionSelectAgent{AgentID: "helper"})) },
			want: func(t *testing.T, edit config.ActiveAgentEdit) {
				require.Equal(t, "helper", edit.Agent)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pinTTLs(t)

			m, ws := newMockBusyUI(t)
			active := tt.active
			warmCaches(m, false)
			m.agentActive = tt.active

			var edits []recordedEdit
			stubAgentEditActive(ws, &active, &edits)
			stubBusyProbe(ws, true, false, permission.ModeManual, &active)

			tt.act(m)

			require.Len(t, edits, 1, "the change must reach the session's agent instance")
			require.Equal(t, "s1", edits[0].sessionID,
				"the edit must be scoped to the open session")
			tt.want(t, edits[0].edit)
		})
	}
}

// TestThinkingStatusReportsTheServersValue pins the other half of B6.
// The UI used to render "enabled"/"disabled" from the value it had
// computed locally, so a stale cache announced a state the session was
// never in. The message must follow what came back from the edit.
func TestThinkingStatusReportsTheServersValue(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	// Another client already turned thinking on; this UI's cache still
	// says off.
	active := workspace.ActiveAgent{Think: true}
	warmCaches(m, false)
	m.agentActive = workspace.ActiveAgent{Think: false}

	var edits []recordedEdit
	stubAgentEditActive(ws, &active, &edits)

	msg := m.toggleThinkingCmd()()
	require.Contains(t, infoText(t, msg), "disabled",
		"the flip landed on a session already thinking, so it turned it off")
}

// infoText digs the rendered text out of what the command reported. The
// edit is sequenced ahead of the cache re-probe, so its message is the
// first of the sequence rather than the sequence itself.
func infoText(t *testing.T, msg tea.Msg) string {
	t.Helper()
	if cmds := sequencedCmds(msg); len(cmds) > 0 {
		msg = cmds[0]()
	}
	info, ok := msg.(util.InfoMsg)
	require.True(t, ok, "expected an info message, got %T", msg)
	return info.Msg
}

// TestTogglingThinkingBeforeSessionEditsTheDraft pins that the landing
// screen, which has no session yet, still has an agent instance to
// flip thinking on: the workspace's draft. AgentEditActive must be
// called with an empty session ID rather than refusing outright.
func TestTogglingThinkingBeforeSessionEditsTheDraft(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	m.session = nil
	m.agentActive = workspace.ActiveAgent{AgentID: "coder"}
	warmCaches(m, false)

	active := workspace.ActiveAgent{AgentID: "coder", Think: false}
	var edits []recordedEdit
	stubAgentEditActive(ws, &active, &edits)

	msg := m.toggleThinkingCmd()()
	require.Contains(t, infoText(t, msg), "enabled")
	require.Len(t, edits, 1)
	require.Equal(t, "", edits[0].sessionID, "a pre-session toggle lands on the draft, not a session")
	require.True(t, edits[0].edit.ToggleThink)
}

// TestVariantPickBeforeSessionEditsTheDraft is the variant counterpart
// of TestSelectingTheChoreModelStaysGlobal's session-scoped case: with
// a resolved preview agent but no session yet, a preset pick has no
// session instance to land on, so it lands on the workspace's draft
// instead — the same AgentEditActive path a session uses, just with an
// empty session ID.
func TestVariantPickBeforeSessionEditsTheDraft(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	m.session = nil
	m.agentActive = workspace.ActiveAgent{AgentID: "coder"}
	warmCaches(m, false)

	active := workspace.ActiveAgent{AgentID: "coder"}
	var edits []recordedEdit
	stubAgentEditActive(ws, &active, &edits)

	msg := m.handleSelectVariants(config.VariantStack{"fast"})()
	// The edit is sequenced ahead of the cache re-probe (see infoText),
	// so the side effect only happens once the first element runs.
	text := infoText(t, msg)

	require.Len(t, edits, 1)
	require.Equal(t, "", edits[0].sessionID, "a pre-session pick lands on the draft, not a session")
	require.NotNil(t, edits[0].edit.Variant)
	require.Equal(t, config.VariantStack{"fast"}, *edits[0].edit.Variant)
	require.Contains(t, text, "fast")
}

// TestVariantPickBeforeSessionReportsTheDraftEditError covers the error
// path TestVariantPickBeforeSessionEditsTheDraft does not reach: when
// the draft edit itself fails, the failure must be reported to the
// user rather than silently swallowed.
func TestVariantPickBeforeSessionReportsTheDraftEditError(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	m.session = nil
	m.agentActive = workspace.ActiveAgent{AgentID: "coder"}
	warmCaches(m, false)

	wantErr := errors.New("edit boom")
	ws.EXPECT().AgentEditActive(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(workspace.ActiveAgent{}, wantErr)

	msg := m.handleSelectVariants(config.VariantStack{"fast"})()
	text := infoText(t, msg)

	require.Contains(t, text, wantErr.Error())
}

// TestAgentPickBeforeSessionEditsTheDraft is the primary-agent
// counterpart of TestVariantPickBeforeSessionEditsTheDraft: with a
// resolved preview agent but no session yet, picking a different
// primary agent lands on the workspace's draft instead of refusing
// outright.
func TestAgentPickBeforeSessionEditsTheDraft(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	m.session = nil
	m.agentActive = workspace.ActiveAgent{AgentID: "coder"}
	warmCaches(m, false)

	active := workspace.ActiveAgent{AgentID: "reviewer"}
	var edits []recordedEdit
	stubAgentEditActive(ws, &active, &edits)

	msg := m.handleSelectAgent(dialog.ActionSelectAgent{AgentID: "reviewer"})()
	// The edit is sequenced ahead of the cache re-probe (see infoText),
	// so the side effect only happens once the first element runs.
	text := infoText(t, msg)

	require.Len(t, edits, 1)
	require.Equal(t, "", edits[0].sessionID, "a pre-session pick lands on the draft, not a session")
	require.Equal(t, "reviewer", edits[0].edit.Agent)
	require.Contains(t, text, "reviewer")
}

// TestAgentPickBeforeSessionReportsTheDraftEditError covers the error
// path TestAgentPickBeforeSessionEditsTheDraft does not reach: when the
// draft edit itself fails, the failure must be reported to the user
// rather than silently swallowed.
func TestAgentPickBeforeSessionReportsTheDraftEditError(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	m.session = nil
	m.agentActive = workspace.ActiveAgent{AgentID: "coder"}
	warmCaches(m, false)

	wantErr := errors.New("edit boom")
	ws.EXPECT().AgentEditActive(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(workspace.ActiveAgent{}, wantErr)

	msg := m.handleSelectAgent(dialog.ActionSelectAgent{AgentID: "reviewer"})()
	text := infoText(t, msg)

	require.Contains(t, text, wantErr.Error())
}

// TestCycleVariantWorksBeforeSession pins that ctrl+e, which used to
// warn "Start a session" unconditionally, now cycles the draft's
// preset the same as the dialog does.
func TestCycleVariantWorksBeforeSession(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	m.session = nil
	m.agentActive = workspace.ActiveAgent{
		AgentID:    "coder",
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{ReasoningLevels: []string{"low", "high"}}},
	}
	warmCaches(m, false)

	active := workspace.ActiveAgent{AgentID: "coder"}
	var edits []recordedEdit
	stubAgentEditActive(ws, &active, &edits)

	cmd := m.cycleVariant()
	require.NotNil(t, cmd)
	// The edit is sequenced ahead of the cache re-probe (see infoText),
	// so the side effect only happens once the first element runs.
	infoText(t, cmd())
	require.Len(t, edits, 1)
	require.Equal(t, "", edits[0].sessionID, "a pre-session cycle lands on the draft, not a session")
	require.NotNil(t, edits[0].edit.Variant)
	require.Equal(t, config.VariantStack{"low"}, *edits[0].edit.Variant, "cycling from the baseline lands on the first preset")
}

func TestReAuthArrivingBeforeTheProbeIsNotDropped(t *testing.T) {
	pinTTLs(t)

	providers := csync.NewMap[string, config.ProviderConfig]()
	providers.Set("mock", config.ProviderConfig{ID: "mock", Name: "Mock", Type: catwalk.TypeOpenAI})

	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	ws.EXPECT().Config().Return(&config.Config{Providers: providers}).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	active := workspace.ActiveAgent{ModelCfg: config.SelectedModel{Provider: "mock", Model: "session-model"}}
	stubBusyProbe(ws, true, false, permission.ModeManual, &active)

	m := newBusyUIWithWorkspace(ws)
	warmCaches(m, false)

	m.session = &session.Session{ID: "s2"}
	require.Nil(t, m.activeAgent(), "precondition: the agent is still unknown")

	m.handleReAuthenticate("mock")
	require.True(t, m.dialog.ContainsDialog(dialog.APIKeyInputID))

	ws.EXPECT().SetProviderAPIKey(config.ScopeGlobal, "mock", gomock.Any()).Return(nil)
	auth := m.dialog.Dialog(dialog.APIKeyInputID)
	m.dialog = dialog.NewOverlay(auth)
	probeDialogKey(t, m.dialog, ws, http.StatusOK)
	saved := runCmds(m, m.handleDialogMsg(keyMsg("enter")))
	require.Len(t, saved, 1)
	runCmds(m, m.handleDialogMsg(saved[0]))
	require.False(t, m.dialog.ContainsDialog(dialog.APIKeyInputID))
	require.Equal(t, active.ModelCfg, m.activeAgent().ModelCfg)
}

func TestReAuthPreservesBranchInheritance(t *testing.T) {
	pinTTLs(t)
	provider := string(catwalk.InferenceProviderCopilot)
	cfg := &config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Agents:    map[string]config.Agent{config.AgentPlan: {ID: config.AgentPlan, Mode: config.AgentModeBranch}},
	}
	cfg.Providers.Set(provider, config.ProviderConfig{ID: provider, Name: "Copilot"})
	branch := func(model string) workspace.ActiveAgent {
		parent := config.ActiveAgent{Model: config.SelectedModel{Provider: provider, Model: model}}
		child, ok := cfg.InstantiateLayered(config.AgentPlan, config.ModelSelection{Inherited: true}, nil, parent)
		require.True(t, ok)
		return workspace.ActiveAgent{AgentID: child.Agent.ID, ModelCfg: child.Model, SessionModel: child.SessionModel}
	}
	active := branch("first")
	ws := NewMockWorkspace(gomock.NewController(t))
	ws.EXPECT().Config().Return(cfg).AnyTimes()
	ws.EXPECT().WorkingDir().Return("").AnyTimes()
	stubBusyProbe(ws, true, false, permission.ModeManual, &active)
	m := newBusyUIWithWorkspace(ws)
	warmCaches(m, false)
	m.agentActive = active
	m.handleReAuthenticate(provider)
	auth := m.dialog.Dialog(dialog.OAuthID).(*dialog.OAuth)
	auth.State = dialog.OAuthStateSuccess
	m.dialog = dialog.NewOverlay(auth)
	runCmds(m, m.handleDialogMsg(keyMsg("enter")))
	require.False(t, m.dialog.ContainsDialog(dialog.OAuthID))
	require.True(t, m.activeAgent().SessionModel.Inherited)
	active = branch("second")
	runCmds(m, m.dispatchBusyRefresh())
	require.Equal(t, "second", m.activeAgent().ModelCfg.Model)
}
