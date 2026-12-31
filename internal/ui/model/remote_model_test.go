package model

import (
	"encoding/json"
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
)

func remoteModelUI(t *testing.T) (*UI, *MockWorkspace) {
	t.Helper()
	m, ws := remoteUI(t)
	cfg, models := m.com.Config(), agentModelTestConfig()
	cfg.Slots, cfg.Providers, cfg.Agents = models.Slots, models.Providers, models.Agents
	m.agentActive = workspace.ActiveAgent{
		AgentID: "reviewer", AgentName: "Reviewer",
		ModelCfg:   config.SelectedModel{Provider: "acme", Model: "plain"},
		CatwalkCfg: *cfg.GetModel("acme", "plain"),
	}
	m.textarea.SetValue("unsent")
	return m, ws
}

func (r *testControl) finishModelEdit(ws *MockWorkspace, cmd tea.Cmd, after workspace.ActiveAgent) {
	r.t.Helper()
	id := r.m.currentSessionID()
	busy := r.m.isSessionBusy()
	ws.EXPECT().AgentIsReady().Return(true)
	ws.EXPECT().AgentIsBusy().Return(busy)
	if id != "" {
		ws.EXPECT().AgentSessionStatus(id).Return(busy, 0)
	}
	ws.EXPECT().PermissionMode().Return(permission.ModeManual)
	ws.EXPECT().AgentActive(gomock.Any(), id).Return(after, nil)
	for _, msg := range runCmds(r.m, cmd) {
		if result, ok := msg.(modelEditResultMsg); ok {
			r.m.Update(result)
			return
		}
	}
	r.t.Fatal("missing model edit result")
}

func TestRemoteModelSwitch(t *testing.T) {
	pinTTLs(t)
	for _, id := range []string{"", "s1"} {
		t.Run("session="+id, func(t *testing.T) {
			m, ws := remoteModelUI(t)
			busy := id != ""
			if busy {
				m.state, m.session = uiChat, &session.Session{ID: id}
				warmCaches(m, true)
			}
			r := startControl(t, m)
			snap := r.attach()
			require.Equal(t, "Reviewer", snap.Screen.AgentName)
			require.Equal(t, "Plain Model", snap.Screen.ModelName)
			require.Equal(t, "acme", snap.Screen.ModelProvider)
			r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "l", Ctrl: true}})
			panel := r.receive("key").Panel
			require.Equal(t, dialog.ModelsID, panel.ID)
			reauth := panelKey(panel, "e")
			reauth.Payload.Ctrl = true
			r.apply(reauth)
			require.Nil(t, r.receive("key").Panel)
			require.Equal(t, dialog.ModelsID, m.dialog.DialogLast().ID())
			panel = r.key("f").Panel
			require.Equal(t, "Fancy Model", panel.Options[panel.Selected].Label)
			pick := config.SelectedModel{Provider: "acme", Model: "fancy"}
			after := m.agentActive
			after.ModelCfg = pick
			after.CatwalkCfg = *m.com.Config().GetModel("acme", "fancy")
			after.CatwalkCfg.SupportsImages = true
			ws.EXPECT().RecordRecentModel(config.ScopeGlobal, config.SlotMain, pick)
			ws.EXPECT().AgentEditActive(gomock.Any(), id, config.ActiveAgentEdit{Model: &pick}).Return(after, nil)
			cmd := r.apply(panelKey(panel, "enter"))
			require.Equal(t, "Plain Model", r.receive("key").Screen.ModelName)
			r.finishModelEdit(ws, cmd, after)
			require.Equal(t, dialog.VariantsID, r.receive("result").Panel.ID)
			screen := r.receive("result").Screen
			require.Equal(t, "Fancy Model", screen.ModelName)
			require.True(t, screen.SupportsImages)
			require.Equal(t, busy, screen.Busy)
			require.NotEmpty(t, r.receive("result").Screen.ModelNotice)
			require.Equal(t, "Fancy Model", r.key("esc").Screen.ModelName)
			m.Update(util.ClearStatusMsg{})
			require.Empty(t, r.receive("result").Screen.ModelNotice)
			reconnected := r.attach()
			require.Equal(t, "unsent", reconnected.Editor.Draft)
			require.Equal(t, screen.ModelName, reconnected.Screen.ModelName)
			require.Equal(t, "editor", reconnected.Screen.Focus)
		})
	}
}

func TestRemoteModelSetupStaysLocal(t *testing.T) {
	t.Parallel()
	m, _ := remoteModelUI(t)
	m.openModelsDialog()
	models := m.dialog.DialogLast().(*dialog.Models)
	models.SetProviders([]catwalk.Provider{{ID: "other", Name: "Other", Models: []catwalk.Model{{ID: "other", Name: "Other"}}}})
	r := startControl(t, m)
	first := r.attach().Panel
	queued := r.filter.Filter(m, r.queue(panelKey(first, "enter")))
	require.NotNil(t, queued)
	cfg := m.com.Config()
	provider, _ := cfg.Providers.Get("acme")
	cfg.Providers.Del("acme")
	m.Update(queued)
	require.Same(t, models, m.dialog.DialogLast())
	cfg.Providers.Set("acme", provider)
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "other"}})
	blocked := r.receive("paste").Panel
	require.Equal(t, "Set up on host", blocked.Options[blocked.Selected].UnavailableReason)
	for _, key := range []string{"enter", "y", "e"} {
		input := panelKey(blocked, key)
		input.Payload.Ctrl = key != "enter"
		require.Nil(t, r.filter.Filter(m, r.queue(input)))
	}
	require.Equal(t, first.RequestID, r.key("backspace").Panel.RequestID)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.True(t, m.dialog.ContainsDialog(dialog.APIKeyInputID))
	require.Equal(t, remote.Changes{Paused: true}, r.receive("pause"))
	m.handleClose()
	m.Update(plainMsg{})
	require.Equal(t, "unsent", r.receive("snapshot").Editor.Draft)
}

func TestRemoteAgentModelStack(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteModelUI(t)
	m.agentActive.AgentID, m.agentActive.AgentName = "coder", "Coder"
	cfg := m.com.Config()
	provider, _ := cfg.Providers.Get("acme")
	provider.Models[1].Variants["fast"] = config.SelectedModelOverride{}
	m.openAgentModelTargetDialog()
	r := startControl(t, m)
	panel := r.attach().Panel
	require.Equal(t, dialog.AgentModelAgentsID, panel.ID)
	r.apply(panelKey(panel, "enter"))
	require.Equal(t, dialog.AgentModelModelsID, r.receive("key").Panel.ID)
	panel = r.key("f").Panel
	r.apply(panelKey(panel, "enter"))
	require.Equal(t, dialog.AgentModelVariantsID, r.receive("key").Panel.ID)
	panel = r.key("s").Panel
	r.apply(panelKey(panel, "enter"))
	panel = r.receive("key").Panel
	require.Equal(t, dialog.AgentModelStackVariantsID, panel.ID)
	for _, letter := range []string{"c", "f"} {
		panel = r.key(letter).Panel
		r.apply(panelKey(panel, "space"))
		panel = r.receive("key").Panel
		require.True(t, panel.Options[panel.Selected].Selected)
	}
	move := panelKey(panel, "up")
	move.Payload.Shift = true
	unbound := remote.Input{Kind: "key", Payload: remote.Controls{Shift: true, Key: "up"}}
	require.Nil(t, r.filter.Filter(m, r.queue(unbound)))
	r.apply(move)
	panel = r.receive("key").Panel
	require.Equal(t, "Stack position 1", panel.Options[panel.Selected].Description)
	panel = r.key("z").Panel
	require.Equal(t, -1, panel.Selected)

	// NOTE: The provider may disappear while a stack is being edited.
	cfg.Providers.Del("acme")
	cmd := r.apply(panelKey(panel, "enter"))
	require.Nil(t, r.receive("key").Panel)
	require.Equal(t, dialog.AgentModelStackVariantsID, m.dialog.DialogLast().ID())
	target := modelEditTarget{generation: m.control.generation}
	require.Contains(t, runCmds(m, cmd), target.failed(config.ErrAgentOverrideUnknownModel))
	cfg.Providers.Set("acme", provider)

	pick := config.SelectedModel{Provider: "acme", Model: "fancy"}
	edit := config.ActiveAgentEdit{ForAgent: "reviewer", Model: &pick, Variant: &config.VariantStack{"fast", "careful"}}
	ws.EXPECT().RecordRecentModel(config.ScopeGlobal, config.SlotMain, pick)
	ws.EXPECT().AgentEditActive(gomock.Any(), "", edit).Return(m.agentActive, nil)
	r.finishModelEdit(ws, r.apply(panelKey(panel, "enter")), m.agentActive)
	require.Empty(t, r.receive("key").Panel.ID)
	screen := r.receive("result").Screen
	require.Equal(t, "Plain Model", screen.ModelName)
	require.Contains(t, screen.ModelNotice, "Reviewer model saved")
}

func TestRemoteModelInheritanceAndReset(t *testing.T) {
	pinTTLs(t)
	m, ws := remoteModelUI(t)
	m.openModelsDialog()
	r := startControl(t, m)
	r.attach()
	r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: "inherited"}})
	panel := r.receive("paste").Panel
	confirm := panelKey(panel, "y")
	confirm.Payload.Ctrl = true
	after := m.agentActive
	after.SessionModel = config.ModelSelection{Inherited: true}
	ws.EXPECT().AgentEditActive(gomock.Any(), "", config.ActiveAgentEdit{Inherit: true}).Return(after, nil)
	r.finishModelEdit(ws, r.apply(confirm), after)
	require.Empty(t, r.receive("key").Panel.ID)
	require.Contains(t, r.receive("result").Screen.ModelNotice, "inherited")

	reset := func(name, command string, edit config.ActiveAgentEdit) {
		t.Helper()
		r.apply(remote.Input{Kind: "key", Payload: remote.Controls{Key: "p", Ctrl: true}})
		require.Equal(t, dialog.CommandsID, r.receive("key").Panel.ID)
		r.apply(remote.Input{Kind: "paste", Payload: remote.Controls{Text: name}})
		commands := r.receive("paste").Panel
		require.Equal(t, command, commands.Options[commands.Selected].ID)
		ws.EXPECT().AgentEditActive(gomock.Any(), "", edit).Return(after, nil)
		r.finishModelEdit(ws, r.apply(panelKey(commands, "enter")), after)
		require.Empty(t, r.receive("key").Panel.ID)
		require.Contains(t, r.receive("result").Screen.ModelNotice, "reset")
	}
	after.SessionModel = config.ModelSelection{}
	reset("Reset Session Model", "reset_session_model", config.ActiveAgentEdit{ClearSessionModel: true})
	m.agentActive.AgentPicks = map[string]config.ModelSelection{"reviewer": {Inherited: true}}
	reset("Reset Agent Models", "reset_agent_models", config.ActiveAgentEdit{ClearAgentPicks: true})
}

func TestRemoteModelStateBoundaries(t *testing.T) {
	t.Parallel()
	m, _ := remoteModelUI(t)
	m.agentActive.AgentName = ""
	m.agentActive.CatwalkCfg.Name = "\x1b[31mPlain\x1b[0m\u202e\nModel"
	m.agentActive.Variants = config.VariantStack{"careful", "fast"}
	r := startControl(t, m)
	screen := r.attach().Screen
	require.Equal(t, "reviewer", screen.AgentName)
	require.Equal(t, "Plain Model", screen.ModelName)
	require.Equal(t, "careful+fast", screen.ModelVariant)
	m.Update(plainMsg{})
	require.Equal(t, r.seq, m.control.seq)
	target := modelEditTarget{generation: m.control.generation}
	failure := target.failed(errors.New("private credential"))
	m.Update(failure)
	changes := r.receive("result")
	require.Contains(t, changes.Screen.ModelNotice, "Check the host")
	data, err := json.Marshal(changes)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private credential")
	require.Empty(t, r.attach().Screen.ModelNotice)
	m.Update(failure)
	require.Equal(t, r.seq, m.control.seq)
	m.state, m.session = uiChat, &session.Session{ID: "other", ParentSessionID: "root"}
	m.Update(modelSwitchedMsg{model: *m.com.Config().GetModel("acme", "fancy")})
	require.False(t, m.dialog.HasDialogs())
	screen = r.receive("result").Screen
	require.True(t, screen.ModelLocked)
	require.Empty(t, screen.ModelName)
	require.Empty(t, screen.ModelVariant)
	m.sessionIsBranch = true
	require.False(t, m.remoteScreen().ModelLocked)
}
