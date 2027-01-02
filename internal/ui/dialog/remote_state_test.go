package dialog

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/list"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/NaturalSelect/angela/internal/undo"
	"github.com/NaturalSelect/angela/internal/workspace"
)

func TestRemotePanelPrivate(t *testing.T) {
	t.Parallel()
	type unknown struct{ *Quit }
	for _, d := range []Dialog{
		&unknown{}, &APIKeyInput{}, &OAuth{}, &AWSSSO{}, &MCPAuth{}, &SetEnv{}, &CustomProvider{}, &Models{isOnboarding: true},
	} {
		p, ok := RemotePanel(d)
		require.False(t, ok, "%T", d)
		require.Empty(t, p)
	}
}

func TestRemotePanelPermission(t *testing.T) {
	t.Parallel()
	d := newTestPermissions(t)
	d.permission.ToolName = toolnames.Read
	d.permission.Description = "private description"
	d.permission.Params = tools.ReadPermissionsParams{FilePath: "foo.go", Offset: 12, Limit: 40}
	d.permission.Path = "/project/foo.go"
	d.permission.Forced = true
	d.selectedOption = 1
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, d.RequestID(), p.RequestID)
	require.Contains(t, p.Text, "/project/foo.go")
	require.Contains(t, p.Text, "12")
	require.Contains(t, p.Text, "40")
	require.NotContains(t, p.Text, "private")
	require.Len(t, p.Options, 3)
	require.Equal(t, string(PermissionDeny), p.Options[p.Selected].ID)
	require.True(t, p.Options[p.Selected].Selected)

	d.enterDenyReasonMode()
	d.denyReasonInput.SetValue("请先问")
	d.denyReasonInput.SetCursor(2)
	p, ok = RemotePanel(d)
	require.True(t, ok)
	require.Empty(t, p.Options)
	require.Equal(t, -1, p.Selected)
	require.Equal(t, "请先问", p.Input)
	require.Equal(t, 2, p.Cursor)
	require.True(t, p.Fields[0].Focused)
	require.Equal(t, 2, d.denyReasonInput.Position())
	d.denyReasonInput.SetValue(strings.Repeat("a", remoteTextLimit+1))
	d.denyReasonInput.CursorStart()
	p, ok = RemotePanel(d)
	require.False(t, ok)
	require.Empty(t, p)
}

func TestRemotePanelListPermission(t *testing.T) {
	t.Parallel()
	d := newTestPermissions(t)
	d.permission.ToolName = toolnames.LS
	d.permission.Action = "list"
	d.permission.Params = tools.LSPermissionsParams{Path: "/project", Depth: 3, Ignore: []string{"tmp"}}
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Contains(t, p.Text, "/project")
	require.Contains(t, p.Text, "Depth: 3")
	require.Contains(t, p.Text, "Ignore: tmp")
	require.Equal(t, string(PermissionAllowForSession), p.Options[1].ID)
	d.permission.Action = "edit"
	p, ok = RemotePanel(d)
	require.False(t, ok)
	require.Empty(t, p)
}

func TestRemotePanelApprovalSummary(t *testing.T) {
	t.Parallel()
	d := newTestPermissions(t)
	d.permission.ToolName = toolnames.Bash
	d.permission.Action = "execute"
	const command = "pwd &&\n\tgit status --short"
	d.permission.Path = "/project/subdir"
	d.permission.Params = tools.BashPermissionsParams{Command: command, Description: "Check status", WorkingDir: "subdir"}
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, "Check status\n\nWorking directory: /project/subdir\nCommand:\n"+command, p.Text)
	require.Equal(t, d.RequestID(), p.RequestID)
	require.NotEmpty(t, p.Options)
	d.permission.Path = "/project"
	d.permission.Params = tools.BashPermissionsParams{Command: "pwd"}
	p, ok = RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, "Working directory: /project\nCommand:\npwd", p.Text)
	d.permission.Action = "edit"
	d.permission.ToolName = toolnames.Edit
	d.permission.Params = tools.EditPermissionsParams{FilePath: "foo.go"}
	p, ok = RemotePanel(d)
	require.True(t, ok)
	require.Contains(t, p.Text, "foo.go")
	require.NotEmpty(t, p.Options)
}

func TestRemoteBashApprovalRequiresFullDirectory(t *testing.T) {
	t.Parallel()
	d := newTestPermissions(t)
	d.permission.ToolName = toolnames.Bash
	d.permission.Params = tools.BashPermissionsParams{Command: "git status"}
	for _, path := range []string{"", "/work\nother", "/work\u202eabc", strings.Repeat("x", remoteTextLimit)} {
		d.permission.Path = path
		p, ok := RemotePanel(d)
		require.False(t, ok)
		require.Empty(t, p)
	}
}

func TestRemotePanelUnreviewable(t *testing.T) {
	t.Parallel()
	d := newTestPermissions(t)
	d.permission.Path = "/project"
	for _, tc := range []struct {
		tool   string
		params any
	}{
		{toolnames.Edit, tools.ReadPermissionsParams{FilePath: "file"}},
		{toolnames.Edit, tools.BashPermissionsParams{Command: "pwd"}},
		{toolnames.Bash, `{"command":"pwd"}`},
		{toolnames.Bash, tools.EditPermissionsParams{FilePath: "file"}},
		{toolnames.Bash, tools.BashPermissionsParams{Command: "pwd\x1b[2K"}},
		{toolnames.Bash, tools.BashPermissionsParams{Command: "echo \u202eabc"}},
		{toolnames.Bash, tools.BashPermissionsParams{Command: strings.Repeat("x", remoteTextLimit)}},
		{toolnames.Bash, tools.BashPermissionsParams{Command: strings.Repeat("x", remoteTextLimit+1)}},
		{toolnames.Read, `{"file_path":"private"}`},
		{toolnames.Read, tools.ReadPermissionsParams{FilePath: "a\x1b[2Kb"}},
		{toolnames.Read, tools.ReadPermissionsParams{FilePath: strings.Repeat("a", remoteTextLimit)}},
		{toolnames.LS, tools.LSPermissionsParams{Path: "dir", Ignore: []string{"a\nb"}}},
	} {
		d.permission.ToolName, d.permission.Params = tc.tool, tc.params
		p, ok := RemotePanel(d)
		require.False(t, ok)
		require.Empty(t, p)
	}
}

func TestRemotePanelArguments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		arg          commands.Argument
		action, want Action
		title, label string
	}{
		{
			arg: commands.Argument{ID: "QUESTION", Required: true}, title: "Ask Side Question", label: "Question",
			action: ActionAskSideQuestion{}, want: ActionAskSideQuestion{Question: "你好?"},
		},
		{
			arg: commands.Argument{ID: "PROMPT"}, title: "Generate Session Title", label: "Prompt",
			action: ActionGenerateTitle{}, want: ActionGenerateTitle{Guidance: "你好?", Asked: true},
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			t.Parallel()
			tc.arg.Title, tc.arg.Description = "private", "private"
			d := NewArguments(&common.Common{Styles: testStyles()}, "private", "private", []commands.Argument{tc.arg}, tc.action)
			overlay := NewOverlay(d)
			p, ok := overlay.RemotePanel()
			require.True(t, ok)
			require.NotEmpty(t, p.RequestID)
			require.NotEmpty(t, p.Text)
			require.NotContains(t, p.Text, "editor")
			require.NotContains(t, fmt.Sprint(p), "private")
			require.Equal(t, remote.Panel{
				ID: ArgumentsID, RequestID: p.RequestID, Title: tc.title, Text: p.Text, Selected: -1,
				Fields: []remote.Field{{Label: tc.label, Focused: true}},
			}, p)
			if tc.arg.Required {
				require.IsType(t, ActionCmd{}, overlay.Update(keyEnter))
				invalid, ok := overlay.RemotePanel()
				require.True(t, ok)
				require.Equal(t, "Question is required", invalid.Text)
			} else {
				require.Equal(t, ActionGenerateTitle{Asked: true}, overlay.Update(keyEnter))
			}
			overlay.Update(tea.PasteMsg{Content: "你好?"})
			overlay.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
			p.Input, p.Cursor = "你好?", 2
			p.Fields[0].Value, p.Fields[0].Cursor = p.Input, p.Cursor
			edited, ok := overlay.RemotePanel()
			require.True(t, ok)
			require.Equal(t, p, edited)
			require.Equal(t, tc.want, overlay.Update(keyEnter))
		})
	}
}

func TestRemoteArgumentsFailClosed(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*Arguments){
		"missing action":    func(d *Arguments) { d.resultAction = nil },
		"pointer action":    func(d *Arguments) { d.resultAction = &ActionAskSideQuestion{} },
		"custom command":    func(d *Arguments) { d.resultAction = ActionRunCustomCommand{} },
		"MCP prompt":        func(d *Arguments) { d.resultAction = ActionRunMCPPrompt{} },
		"wrong action":      func(d *Arguments) { d.resultAction = ActionGenerateTitle{} },
		"required prompt":   func(d *Arguments) { d.resultAction = ActionGenerateTitle{}; d.arguments[0].ID = "PROMPT" },
		"optional question": func(d *Arguments) { d.arguments[0].Required = false },
		"wrong ID":          func(d *Arguments) { d.arguments[0].ID = "PASSWORD" },
		"missing argument":  func(d *Arguments) { d.arguments = nil },
		"extra argument":    func(d *Arguments) { d.arguments = append(d.arguments, commands.Argument{}) },
		"missing input":     func(d *Arguments) { d.inputs = nil },
		"extra input":       func(d *Arguments) { d.inputs = append(d.inputs, textinput.New()) },
		"loading":           func(d *Arguments) { d.loading = true },
		"wrong focus":       func(d *Arguments) { d.focused = 1 },
		"blurred":           func(d *Arguments) { d.inputs[0].Blur() },
		"masked":            func(d *Arguments) { d.inputs[0].EchoMode = textinput.EchoPassword },
		"hidden":            func(d *Arguments) { d.inputs[0].EchoMode = textinput.EchoNone },
		"bidi":              func(d *Arguments) { d.SetValue("QUESTION", "unsafe\u202e") },
		"oversized":         func(d *Arguments) { d.SetValue("QUESTION", strings.Repeat("界", remoteTextLimit/3+1)) },
	} {
		d := NewSideQuestion(&common.Common{Styles: testStyles()}, ActionAskSideQuestion{})
		d.SetValue("QUESTION", "private")
		change(d)
		p, ok := RemotePanel(d)
		require.False(t, ok, name)
		require.Empty(t, p, name)
	}
	form := NewSideQuestion(&common.Common{Styles: testStyles()}, ActionAskSideQuestion{})
	p, ok := NewOverlay(&SetEnv{}, form).RemotePanel()
	require.False(t, ok)
	require.Empty(t, p)
}

func TestRemoteDescribeArguments(t *testing.T) {
	t.Parallel()
	com := &common.Common{Styles: testStyles()}
	d := NewArguments(com, "private", "private", []commands.Argument{
		{ID: "BASE", Title: "private", Required: true},
		{ID: "HEAD", Description: "private"},
	}, ActionDescribe{})
	overlay := NewOverlay(d)
	first, ok := overlay.RemotePanel()
	require.True(t, ok)
	require.NotContains(t, fmt.Sprint(first), "private")
	require.True(t, first.Fields[0].Focused)
	overlay.Update(keyEnter)
	overlay.Update(keyEnter)
	second, ok := overlay.RemotePanel()
	require.True(t, ok)
	require.NotEqual(t, first.RequestID, second.RequestID)
	require.True(t, second.Fields[1].Focused)
	require.Contains(t, second.Text, "Base branch is required")

	d.inputs[0].EchoMode = textinput.EchoPassword
	_, ok = overlay.RemotePanel()
	require.False(t, ok, "an inactive masked field must stay private")
	d.inputs[0].EchoMode = textinput.EchoNormal
	d.arguments[1].ID = "PATH"
	_, ok = overlay.RemotePanel()
	require.False(t, ok)
}

func TestRemoteViewerPrivateByDefault(t *testing.T) {
	t.Parallel()
	viewer := newTestViewer(t, ViewerSpec{Title: "Describe", Content: "private report"})
	p, ok := RemotePanel(viewer)
	require.False(t, ok)
	require.Empty(t, p)
}

func TestRemoteCommandAvailability(t *testing.T) {
	t.Parallel()
	for _, id := range []string{RemoteID, SandboxID, SetEnvID, APIKeyInputID, OAuthID, AWSSSOID, MCPAuthID, ProvidersID, CustomProviderID} {
		require.Equal(t, "Private setup — use the host", RemoteCommandUnavailableReason(ActionOpenDialog{id}), id)
	}
	for _, action := range []Action{
		nil,
		struct{}{},
		ActionOpenDialog{"unknown"},
		ActionOpenDialog{FilePickerID},
		ActionOpenDialog{MCPServersID},
		ActionChangeSandbox{},
		ActionExternalEditor{},
		ActionExportSession{},
		ActionExportProfile{},
		ActionExportImage{},
		ActionOpenImage{},
		ActionExportReport{},
		ActionOpenReport{},
		ActionImportReport{},
	} {
		require.Equal(t, "Not available in the browser", RemoteCommandUnavailableReason(action), "%#v", action)
	}
	for _, action := range []Action{
		ActionOpenDialog{SessionsID},
		ActionOpenDialog{SubSessionsID},
		ActionOpenDialog{ModelsID},
		ActionOpenDialog{VariantsID},
		ActionOpenDialog{AgentsID},
		ActionOpenDialog{AgentModelAgentsID},
		ActionOpenDialog{NotificationsID},
		ActionOpenDialog{DataMaskingID},
		ActionEditSubagentLimits{},
		ActionToggleDetails{},
		ActionCyclePermissionMode{},
		ActionUndo{},
		ActionAskSideQuestion{},
		ActionGenerateTitle{},
		ActionAttachSkill{},
		ActionCommit{},
		ActionDescribe{},
		ActionReload{},
		ActionEnableYoloSkipMerge{},
		ActionDisableYoloSkipMerge{},
		ActionSummarize{},
		ActionQuit{},
	} {
		require.Empty(t, RemoteCommandUnavailableReason(action), "%#v", action)
	}
}

func TestRemotePromptAvailability(t *testing.T) {
	t.Parallel()
	args := []commands.Argument{{ID: "PROMPT", Description: "private"}}
	d := newTestCommands(t, nil, "", false, nil, []commands.CustomCommand{
		{ID: "private/path", Name: "Generate Session Title", Arguments: args},
		{ID: "private/plain", Name: "Remote Control"},
	}, []commands.MCPPrompt{
		{ID: "private/prompt", PromptID: "Generate Session Title", Arguments: args},
		{ID: "private/plain", PromptID: "Remote Control"},
	})
	for _, kind := range []CommandType{UserCommands, MCPPrompts} {
		d.setCommandItems(kind)
		p, ok := RemotePanel(d)
		require.True(t, ok)
		require.Len(t, p.Options, 2)
		require.Equal(t, 0, p.Selected)
		require.Empty(t, p.Options[0].UnavailableReason)
		require.Empty(t, p.Options[1].UnavailableReason)
		require.NotContains(t, fmt.Sprint(p), "private")
		for _, option := range p.Options {
			require.False(t, option.Disabled)
			require.True(t, strings.HasPrefix(option.ID, "command:"))
		}
		d.HandleMsg(keyDown)
		moved, ok := RemotePanel(d)
		require.True(t, ok)
		require.Equal(t, 1, moved.Selected)
		require.Equal(t, p.Options[1].ID, moved.Options[1].ID)
	}
}

func TestRemoteCommandArgumentPrivacy(t *testing.T) {
	t.Parallel()
	many := make([]commands.Argument, remoteRows+1)
	for i := range many {
		many[i].ID = fmt.Sprintf("ARG%d", i)
	}
	require.Empty(t, RemoteCommandUnavailableReason(ActionRunMCPPrompt{Arguments: many[:remoteRows]}))
	for _, args := range [][]commands.Argument{
		{{Title: "unsafe\u202e"}},
		{{Title: "two\nlines"}},
		{{Title: strings.Repeat("x", remoteLabelLimit+1)}},
		many,
	} {
		for _, action := range []Action{ActionRunCustomCommand{Arguments: args}, ActionRunMCPPrompt{Arguments: args}} {
			require.NotEmpty(t, RemoteCommandUnavailableReason(action))
		}
	}
	args := []commands.Argument{{ID: "INPUT"}, {ID: "OTHER"}}
	for _, action := range []Action{ActionRunCustomCommand{Arguments: args}, ActionRunMCPPrompt{Arguments: args}} {
		d := NewArguments(&common.Common{Styles: testStyles()}, "private", "private", args, action)
		d.SetValue("INPUT", "private")
		_, ok := RemotePanel(d)
		require.False(t, ok)
		d.ShareCommandArguments = true
		d.inputs[1].EchoMode = textinput.EchoPassword
		p, ok := RemotePanel(d)
		require.False(t, ok)
		require.Empty(t, p)
		d.inputs[1].EchoMode = textinput.EchoNormal
		d.SetValue("OTHER", strings.Repeat("x", remoteTextLimit+1))
		_, ok = RemotePanel(d)
		require.False(t, ok)
	}
	d := NewArguments(&common.Common{Styles: testStyles()}, "Import", "", []commands.Argument{{ID: "PATH"}}, ActionImportReport{})
	d.ShareCommandArguments = true
	_, ok := RemotePanel(d)
	require.False(t, ok)
}

func TestRemotePanelCommands(t *testing.T) {
	t.Parallel()
	items := make([]list.FilterableItem, 128)
	for i := range items {
		items[i] = NewCommandItem(nil, fmt.Sprintf("custom_/private/%d", i), fmt.Sprintf("Command %d", i), "", ActionRunCustomCommand{Content: "private"})
	}
	d := &Commands{list: list.NewFilterableList(items...), input: textinput.New(), selected: UserCommands}
	d.list.SetSelected(len(items) - 1)
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Len(t, p.Options, remoteRows)
	require.Equal(t, "Command 127", p.Options[p.Selected].Label)
	require.NotContains(t, fmt.Sprint(p), "private")
	d.input.SetValue("127")
	d.list.SetFilter(d.input.Value())
	d.list.SetSelected(0)
	p, ok = RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, "127", p.Input)
	require.Len(t, p.Options, 1)
	require.Equal(t, "Command 127", p.Options[0].Label)
	p.Options[0].Label = "changed"
	require.Equal(t, "Command 127", d.list.SelectedItem().(*CommandItem).title)
}

func TestRemotePanelModels(t *testing.T) {
	t.Parallel()
	d := newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, nil)
	catalog := catalogFor()
	catalog[0].Models = append(catalog[0].Models, catwalk.Model{ID: "catalog-only"})
	d.SetProviders(append(catalog, catwalk.Provider{ID: "other", Models: []catwalk.Model{{ID: "unnamed"}}}))
	d.list.SetSelectedItem("acme:catalog-only")
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.True(t, p.Options[0].Disabled)
	require.Contains(t, p.Options, remote.Option{
		ID: "acme:global-model", Label: "Global Model", Description: "Acme", Selected: true,
	})
	require.Equal(t, remote.Option{
		ID: "acme:catalog-only", Label: "catalog-only", Description: "Acme", UnavailableReason: "Set up on host",
	}, p.Options[p.Selected])
	require.Contains(t, p.Options, remote.Option{
		ID: "other:unnamed", Label: "unnamed", Description: "other", UnavailableReason: "Set up on host",
	})
	require.Contains(t, p.Options, remote.Option{ID: "inherited", Label: "inherited"})
}

func TestRemotePanelModelWindow(t *testing.T) {
	t.Parallel()
	d := newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, &workspace.ActiveAgent{
		ModelCfg:     config.SelectedModel{Provider: testProviderID, Model: globalModelID},
		SessionModel: config.ModelSelection{Inherited: true},
	})
	catalog := catalogFor()
	for i := range 128 {
		catalog[0].Models = append(catalog[0].Models, catwalk.Model{ID: fmt.Sprintf("extra-%d", i)})
	}
	d.SetProviders(catalog)
	d.HandleMsg(keyUp)
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.LessOrEqual(t, len(p.Options), 64)
	require.Equal(t, "acme:extra-127", p.Options[p.Selected].ID)
	require.False(t, p.Options[p.Selected].Selected)
	require.Contains(t, p.Options, remote.Option{ID: "inherited", Label: "inherited", Selected: true})
}

func TestRemotePanelRecentModel(t *testing.T) {
	t.Parallel()
	model := config.SelectedModel{Provider: testProviderID, Model: sessionModelID}
	ws := &configWorkspace{cfg: modelsConfig(t, model)}
	d := newModelsDialog(t, ws, &workspace.ActiveAgent{ModelCfg: model})
	// NOTE: A literal "recent:" prefix could alias this catalog row.
	id := modelKey(model.Provider, model.Model)
	d.SetProviders(append(catalogFor(), catwalk.Provider{ID: "recent", Models: []catwalk.Model{{ID: id}}}))
	p, ok := RemotePanel(d)
	require.True(t, ok)
	recent := p.Options[p.Selected]
	require.Equal(t, id, d.list.SelectedItem().(*ModelItem).ID())
	require.NotEqual(t, id, recent.ID)
	require.True(t, recent.Selected)
	require.Empty(t, recent.UnavailableReason)
	require.Contains(t, p.Options, remote.Option{
		ID: id, Label: "Session Model", Description: "Acme", Selected: true,
	})
	seen := make(map[string]bool)
	for _, option := range p.Options {
		require.NotEmpty(t, option.ID)
		require.False(t, seen[option.ID], "duplicate remote ID %q", option.ID)
		seen[option.ID] = true
	}

	d.HandleMsg(tea.PasteMsg{Content: "session"})
	filtered, ok := RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, recent, filtered.Options[filtered.Selected])
}

func TestRemotePanelImageModelInheritance(t *testing.T) {
	t.Parallel()
	ws := &configWorkspace{cfg: modelsConfig(t)}
	provider, _ := ws.cfg.Providers.Get(testProviderID)
	provider.Type, provider.APIKey = "anthropic", "private-key"
	ws.cfg.Providers.Set(testProviderID, provider)
	model, _ := ws.cfg.ModelForSlot(config.SlotMain)
	d := NewModelsForAgent(common.DefaultCommon(ws), ws, AgentModelTarget{
		AgentID: config.AgentImage, Model: model, Inherited: true,
	})
	d.SetProviders(catalogFor())
	d.list.SetSelectedItem(modelKey(model.Provider, model.Model))
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, AgentModelModelsID, p.ID)
	require.Contains(t, p.Options, remote.Option{
		ID: "inherited", Label: "OpenAI image default (inherited)", Selected: true,
	})
	require.Equal(t, remote.Option{
		ID: "acme:global-model", Label: "Global Model", Description: "Acme", UnavailableReason: "Set up on host",
	}, p.Options[p.Selected])
	require.NotContains(t, fmt.Sprint(p), provider.APIKey)
	require.Empty(t, RemoteModelUnavailableReason(ws.cfg, "", model))
	require.Empty(t, RemoteModelUnavailableReason(ws.cfg, "reviewer", model))

	provider.Type = "openai"
	ws.cfg.Providers.Set(testProviderID, provider)
	p, ok = RemotePanel(d)
	require.True(t, ok)
	require.Empty(t, p.Options[p.Selected].UnavailableReason)
	require.NotContains(t, fmt.Sprint(p), provider.APIKey)
	provider.APIKey = ""
	ws.cfg.Providers.Set(testProviderID, provider)
	require.Equal(t, "Set up on host", RemoteModelUnavailableReason(ws.cfg, config.AgentImage, model))
	provider.Disable = true
	ws.cfg.Providers.Set(testProviderID, provider)
	require.Equal(t, "Set up on host", RemoteModelUnavailableReason(ws.cfg, "", model))
}

func TestRemotePanelVariants(t *testing.T) {
	t.Parallel()
	v := newTestVariants(t, "high")
	v.ForAgentModel("reviewer", config.SelectedModel{Provider: testProviderID, Model: sessionModelID})
	focusPickerRow(t, v, stackVariantsTitle)
	p, ok := RemotePanel(v)
	require.True(t, ok)
	require.Equal(t, AgentModelVariantsID, p.ID)
	require.Contains(t, p.Title, "reviewer")
	require.Equal(t, stackVariantsTitle, p.Options[p.Selected].ID)
	for _, option := range p.Options {
		require.Equal(t, option.ID == "high", option.Selected)
	}

	stack := v.HandleMsg(keyEnter).(ActionOpenStackVariants).Dialog
	focusRow(t, stack, "deep")
	stack.HandleMsg(keySpace)
	stack.HandleMsg(keyShiftUp)
	focusRow(t, stack, "")
	p, ok = RemotePanel(stack)
	require.True(t, ok)
	require.Equal(t, AgentModelStackVariantsID, p.ID)
	require.Contains(t, p.Title, "reviewer")
	require.Equal(t, 0, p.Selected)
	require.False(t, p.Options[0].Selected)
	require.Equal(t, remote.Option{
		ID: "deep", Label: "deep", Selected: true, Description: "Stack position 1",
	}, p.Options[1])
	require.Equal(t, remote.Option{
		ID: "high", Label: "high", Selected: true, Description: "Stack position 2",
	}, p.Options[2])
	require.NotContains(t, fmt.Sprint(p), "32000")
	require.NotContains(t, fmt.Sprint(p), "mcp-client")

	stack.HandleMsg(keySpace)
	stack.HandleMsg(keyDown)
	p, ok = RemotePanel(stack)
	require.True(t, ok)
	require.True(t, p.Options[0].Selected)
	require.False(t, p.Options[p.Selected].Selected)
}

func TestRemotePanelRenameSession(t *testing.T) {
	t.Parallel()
	d, _ := newTestSessions(t, []session.Session{{ID: "s", Title: "Old title"}}, "s")
	d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	d.HandleMsg(tea.PasteMsg{Content: "New title"})
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, "New title", p.Input)
	require.Equal(t, "Old title", p.Options[p.Selected].Label)
}

func TestRemotePickerPaste(t *testing.T) {
	t.Parallel()
	sessions, _ := newTestSessionsPage(t, pageOf(twoTestSessions(), true), "s2")
	subs := newTestSubSessions(t, backgroundSubSessions())
	subs.HandleMsg(keyDown)
	subs.HandleMsg(tab())
	require.True(t, subs.stopFocused)
	models := newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, nil)
	models.SetProviders(catalogFor())

	for _, tc := range []struct {
		dialog Dialog
		query  string
		wantID string
	}{
		{newTestCommands(t, nil, "", false, nil, nil, nil), "quit", "quit"},
		{sessions, "First", "s1"},
		{subs, "login", "plain-run"},
		{models, "session", modelKey(testProviderID, sessionModelID)},
		{newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, nil), "inherited", "inherited"},
		{newTestVariants(t, "high"), "fast", "fast"},
		{newTestStackVariants(t, "high"), "fast", "fast"},
		{newTestAgents(t, ""), "review", "reviewer"},
	} {
		t.Run(tc.dialog.ID(), func(t *testing.T) {
			t.Parallel()
			action, ok := tc.dialog.HandleMsg(tea.PasteMsg{Content: tc.query}).(ActionCmd)
			require.True(t, ok)
			p, ok := RemotePanel(tc.dialog)
			require.True(t, ok)
			require.Equal(t, tc.query, p.Input)
			require.Equal(t, utf8.RuneCountInString(tc.query), p.Cursor)
			var ids []string
			for _, option := range p.Options {
				if !option.Disabled {
					ids = append(ids, option.ID)
				}
			}
			require.Equal(t, []string{tc.wantID}, ids)
			require.GreaterOrEqual(t, p.Selected, 0)
			require.Equal(t, tc.wantID, p.Options[p.Selected].ID)
			switch d := tc.dialog.(type) {
			case *Session:
				require.True(t, d.loadingPage)
				require.NotNil(t, action.Cmd)
			case *SubSessions:
				require.False(t, d.stopFocused)
			}
		})
	}
}

func TestRemotePickerPasteIsNotAShortcut(t *testing.T) {
	t.Parallel()
	commands := newTestCommands(t, nil, "", false, nil, nil, nil)
	require.IsType(t, ActionCmd{}, commands.HandleMsg(tea.PasteMsg{Content: "ctrl+n"}))
	require.Equal(t, "ctrl+n", commands.input.Value())

	stack := newTestStackVariants(t, "high")
	stack.HandleMsg(tea.PasteMsg{Content: " "})
	require.Equal(t, " ", stack.input.Value())
	require.Equal(t, []string{"high"}, []string(stack.staged))

	sessions, _ := newTestSessions(t, twoTestSessions(), "s1")
	sessions.HandleMsg(ctrlX())
	require.Nil(t, sessions.HandleMsg(tea.PasteMsg{Content: "y"}))
	require.Equal(t, sessionsModeDeleting, sessions.sessionsMode)
	require.Empty(t, sessions.input.Value())
}

func TestRemoteSessionRenamePaste(t *testing.T) {
	t.Parallel()
	d, ws := newTestSessions(t, twoTestSessions(), "s1")
	d.HandleMsg(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	d.HandleMsg(keyMsg('!'))
	d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyLeft})
	d.HandleMsg(tea.PasteMsg{Content: "新标题"})
	p, ok := RemotePanel(d)
	require.True(t, ok)
	require.Equal(t, "新标题!", p.Input)
	require.Equal(t, 3, p.Cursor)
	require.Empty(t, d.input.Value())
	require.Len(t, p.Options, 2)
	action, ok := d.HandleMsg(enterKey).(ActionCmd)
	require.True(t, ok)
	action.Cmd()
	require.Equal(t, map[string]string{"s1": p.Input}, ws.renamed)
}

func TestRemotePanelSandbox(t *testing.T) {
	t.Parallel()
	d := newSandboxWithOptionalSockets(t)
	for _, stage := range []sandboxStage{sandboxStageLoading, sandboxStageForm, sandboxStageConfirm, sandboxStageSwitching} {
		d.stage = stage
		p, ok := RemotePanel(d)
		require.False(t, ok)
		require.Empty(t, p)
		_, ok = NewOverlay(d, NewQuit(nil)).RemotePanel()
		require.False(t, ok, "even a covered sandbox must keep the remote paused")
	}
}

func TestRemotePanelConfirmations(t *testing.T) {
	t.Parallel()
	p, ok := RemotePanel(NewQuit(nil))
	require.True(t, ok)
	require.Equal(t, "no", p.Options[p.Selected].ID)
	p, ok = RemotePanel(NewUndo(nil, "session", undo.Preview{Delete: []string{"file.go"}, CutMessageID: "private"}))
	require.True(t, ok)
	require.Equal(t, "Cancel", p.Options[p.Selected].Label)
	require.Equal(t, "file.go", p.Fields[0].Value)
	require.NotContains(t, fmt.Sprint(p), "private")
}

func TestRemotePanelBindingFollowsFrontDialog(t *testing.T) {
	t.Parallel()
	overlay := NewOverlay(NewUndo(nil, "session", undo.Preview{}))
	undoPanel, ok := overlay.RemotePanel()
	require.True(t, ok)
	require.NotEmpty(t, undoPanel.RequestID)
	overlay.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	moved, ok := overlay.RemotePanel()
	require.True(t, ok)
	require.Equal(t, undoPanel.RequestID, moved.RequestID)
	overlay.OpenDialog(NewQuit(nil))
	quit, ok := overlay.RemotePanel()
	require.True(t, ok)
	require.NotEqual(t, moved.RequestID, quit.RequestID)
	overlay.CloseFrontDialog()
	back, ok := overlay.RemotePanel()
	require.True(t, ok)
	require.NotEqual(t, moved.RequestID, back.RequestID)
	require.Equal(t, moved.Options, back.Options)
}

func TestRemoteQuestionOptionBindings(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("界", remoteLabelLimit)
	form := NewQuestionForm(testStyles(), question.Request{ID: long, Questions: []question.Question{{
		ID: long, Type: question.TypeSingleChoice, Text: "Pick",
		Choices: []question.Choice{{ID: long + "a"}, {ID: long + "b"}, {ID: ":custom"}},
	}}})
	panel := RemoteQuestion(form)
	require.NotEmpty(t, panel.RequestID)
	require.LessOrEqual(t, len(panel.RequestID), remoteLabelLimit)
	seen := make(map[string]bool)
	for _, opt := range panel.Options {
		require.NotEmpty(t, opt.ID)
		require.LessOrEqual(t, len(opt.ID), remoteLabelLimit)
		require.False(t, seen[opt.ID])
		seen[opt.ID] = true
	}
}

func remoteChoiceForm(t *testing.T, kind question.Type) *QuestionForm {
	t.Helper()
	return newTestQuestionForm(t, question.Request{Questions: []question.Question{{
		ID: "pick", Type: kind, Text: "Pick",
		Choices: []question.Choice{{ID: "a", Label: "Alpha"}, {ID: "b", Label: "Beta"}},
	}}})
}

func hoverRemoteChoice(t *testing.T, form *QuestionForm, q *choiceList, idx int) {
	t.Helper()
	const w, h = 40, 20
	form.Draw(uv.NewScreenBuffer(w, h), uv.Rect(0, 0, w, h))
	form.SetHover(choiceHitPos(t, q.choiceCompositor, idx, w, h))
	require.Equal(t, idx, q.hoveredChoice)
}

func TestRemoteQuestionHover(t *testing.T) {
	t.Parallel()
	for _, kind := range []question.Type{question.TypeSingleChoice, question.TypeMultiChoice} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			form := remoteChoiceForm(t, kind)
			var answers []question.Answer
			form.OnAnswer = func(a []question.Answer) { answers = a }
			var q *choiceList
			if kind == question.TypeSingleChoice {
				q = &form.questions[0].(*SingleChoice).choiceList
			} else {
				q = &form.questions[0].(*MultiChoice).choiceList
			}
			hoverRemoteChoice(t, form, q, 1)
			p := RemoteQuestion(form)
			require.Equal(t, 1, p.Selected)
			require.False(t, p.Options[0].Selected)
			require.Equal(t, kind == question.TypeSingleChoice, p.Options[1].Selected)
			require.Zero(t, q.cursorIdx, "projecting a hover must not commit it")
			require.True(t, q.mouseActive)
			if kind == question.TypeMultiChoice {
				form.HandleKey(spaceKey)
				require.True(t, RemoteQuestion(form).Options[p.Selected].Selected)
			}
			done, _ := form.HandleKey(enterKey)
			require.True(t, done)
			require.Len(t, answers, 1)
			require.Equal(t, []string{p.Options[p.Selected].ID}, answers[0].SelectedIDs)
		})
	}
}

func TestRemoteQuestionArrowsAfterHoverMiss(t *testing.T) {
	t.Parallel()
	for _, kind := range []question.Type{question.TypeSingleChoice, question.TypeMultiChoice} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			form := remoteChoiceForm(t, kind)
			form.HandleKey(keyDown)
			form.Draw(uv.NewScreenBuffer(40, 20), uv.Rect(0, 0, 40, 20))
			form.SetHover(0, 0) // The question header has no choice.
			require.Equal(t, 1, RemoteQuestion(form).Selected)
			form.HandleKey(keyUp)
			require.Equal(t, 0, RemoteQuestion(form).Selected)
			form.SetHover(0, 0)
			form.HandleKey(keyDown)
			require.Equal(t, 1, RemoteQuestion(form).Selected)
			if kind == question.TypeMultiChoice {
				form.HandleKey(spaceKey)
			}
			done, _ := form.HandleKey(enterKey)
			require.True(t, done)
			require.Equal(t, []string{"b"}, form.answers[0].SelectedIDs)
		})
	}
}

func TestRemoteQuestionHoverNextAndConfirm(t *testing.T) {
	t.Parallel()
	choices := []question.Choice{{ID: "a", Label: "Alpha"}, {ID: "b", Label: "Beta"}, {ID: "c", Label: "Gamma"}}
	form := newTestQuestionForm(t, question.Request{Questions: []question.Question{
		{ID: "q1", Type: question.TypeSingleChoice, Text: "Pick one", Choices: choices},
		{ID: "q2", Type: question.TypeMultiChoice, Text: "Pick some", Choices: choices},
	}})
	var answers []question.Answer
	form.OnAnswer = func(a []question.Answer) { answers = a }
	single := form.questions[0].(*SingleChoice)
	hoverRemoteChoice(t, form, &single.choiceList, 1)
	p := RemoteQuestion(form)
	require.Equal(t, "b", p.Options[p.Selected].ID)
	require.Equal(t, []string{"b"}, single.Response().SelectedIDs)
	require.Zero(t, single.cursorIdx, "reading the live answer must not commit hover")
	form.HandleKey(keyMsg(']'))
	require.Equal(t, []string{"b"}, form.answers[0].SelectedIDs)
	form.HandleKey(keyMsg('['))
	require.Equal(t, 1, RemoteQuestion(form).Selected, "returning must restore the saved answer")
	form.HandleKey(keyMsg(']'))

	multi := form.questions[1].(*MultiChoice)
	form.HandleKey(spaceKey)
	hoverRemoteChoice(t, form, &multi.choiceList, 2)
	p = RemoteQuestion(form)
	require.Equal(t, 2, p.Selected)
	require.False(t, p.Options[2].Selected)
	form.HandleKey(keyMsg(']'))
	require.True(t, form.isConfirmTab())
	p = RemoteQuestion(form)
	require.Equal(t, "Beta", p.Fields[0].Value)
	require.Equal(t, "Alpha", p.Fields[1].Value)
	form.HandleKey(keyMsg('['))
	require.Equal(t, 2, RemoteQuestion(form).Selected)
	form.HandleKey(keyMsg(']'))
	done, _ := form.HandleKey(enterKey)
	require.True(t, done)
	require.Len(t, answers, 2)
	require.Equal(t, []string{"b"}, answers[0].SelectedIDs)
	require.Equal(t, []string{"a"}, answers[1].SelectedIDs)
}

func TestRemoteQuestionSingleKeepsDraftSeparateFromChoice(t *testing.T) {
	t.Parallel()
	form := remoteChoiceForm(t, question.TypeSingleChoice)
	q := form.questions[0].(*SingleChoice)
	form.HandleKey(keyUp)
	form.HandlePaste(tea.PasteMsg{Content: "draft"})
	form.HandleKey(keyDown)
	hoverRemoteChoice(t, form, &q.choiceList, 1)
	p := RemoteQuestion(form)
	require.Equal(t, 1, p.Selected)
	require.True(t, p.Options[1].Selected)
	require.False(t, p.Options[2].Selected)
	require.Equal(t, "draft", p.Fields[0].Value)
	done, _ := form.HandleKey(enterKey)
	require.True(t, done)
	require.Equal(t, []string{"b"}, form.answers[0].SelectedIDs)
	require.Empty(t, form.answers[0].FillInText)
}

func TestRemoteQuestionMultiEnterFollowsHover(t *testing.T) {
	t.Parallel()
	form := remoteChoiceForm(t, question.TypeMultiChoice)
	q := form.questions[0].(*MultiChoice)
	form.HandleKey(spaceKey)
	hoverRemoteChoice(t, form, &q.choiceList, len(q.Request.Choices))
	done, _ := form.HandleKey(enterKey)
	require.False(t, done)
	require.True(t, RemoteQuestion(form).Fields[0].Focused)
	form.HandlePaste(tea.PasteMsg{Content: "also this"})
	hoverRemoteChoice(t, form, &q.choiceList, 1)
	require.Equal(t, len(q.Request.Choices), RemoteQuestion(form).Selected)
	done, _ = form.HandleKey(enterKey)
	require.True(t, done)
	require.Equal(t, []string{"a"}, form.answers[0].SelectedIDs)
	require.Equal(t, "also this", form.answers[0].FillInText)
}

func TestRemoteQuestionHoverEndsOnBlur(t *testing.T) {
	t.Parallel()
	form := remoteChoiceForm(t, question.TypeSingleChoice)
	q := &form.questions[0].(*SingleChoice).choiceList
	hoverRemoteChoice(t, form, q, 1)
	form.SetFocused(false)
	require.Equal(t, 0, RemoteQuestion(form).Selected)
	form.SetFocused(true)
	done, _ := form.HandleKey(enterKey)
	require.True(t, done)
	require.Equal(t, []string{"a"}, form.answers[0].SelectedIDs)
}

func TestRemoteQuestionHoverWhileEditing(t *testing.T) {
	t.Parallel()
	form := remoteChoiceForm(t, question.TypeSingleChoice)
	q := &form.questions[0].(*SingleChoice).choiceList
	form.HandleKey(tea.KeyPressMsg{Code: 'n', Mod: tea.ModAlt})
	form.HandlePaste(tea.PasteMsg{Content: "note"})
	hoverRemoteChoice(t, form, q, 1)
	p := RemoteQuestion(form)
	require.Equal(t, 0, p.Selected)
	require.True(t, p.Options[0].Selected)
	require.Equal(t, "note", p.Input)
	done, _ := form.HandleKey(enterKey)
	require.False(t, done)
	require.Equal(t, "note", q.notes["a"])

	hoverRemoteChoice(t, form, q, 2)
	p = RemoteQuestion(form)
	require.Equal(t, 2, p.Selected)
	require.False(t, p.Fields[0].Focused, "hover alone does not focus the fill-in")
	focusID := p.Options[p.Selected].ID
	done, _ = form.HandleKey(enterKey)
	require.False(t, done)
	form.HandlePaste(tea.PasteMsg{Content: "custom"})
	hoverRemoteChoice(t, form, q, 1)
	p = RemoteQuestion(form)
	require.Equal(t, 2, p.Selected)
	require.True(t, p.Fields[0].Focused)
	require.NotEqual(t, focusID, p.Options[p.Selected].ID)
	require.Equal(t, "custom", p.Input)
	done, _ = form.HandleKey(enterKey)
	require.True(t, done)
	require.Empty(t, form.answers[0].SelectedIDs)
	require.Equal(t, p.Input, form.answers[0].FillInText)
}

func TestRemoteQuestionDraftsAndConfirm(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()
	form := NewQuestionForm(&sty, question.Request{
		ID: "batch", ConfirmTitle: "Ready?",
		Questions: []question.Question{
			{ID: "a", Type: question.TypeMultiChoice, Label: "Pick", Text: "Pick colors", Description: "Several allowed", Choices: []question.Choice{
				{ID: "red", Label: "Red"}, {ID: "blue", Label: "Blue"},
			}},
			{ID: "b", Type: question.TypeFreeText, Label: "Why", Text: "Why?"},
		},
	})
	form.SetFocused(true)
	q := form.questions[0].(*MultiChoice)
	q.selected[0], q.cursorIdx = true, 1
	q.openNote("blue")
	q.noteEditor.SetValue("draft note")
	p := RemoteQuestion(form)
	require.NotEmpty(t, p.RequestID)
	note := p.RequestID
	require.Contains(t, p.Text, "Several allowed")
	require.Equal(t, 1, p.Selected)
	require.True(t, p.Options[0].Selected)
	require.False(t, p.Options[1].Selected)
	require.Equal(t, "draft note", p.Input)
	require.Nil(t, form.answers[0])
	require.Empty(t, q.notes)
	q.closeNote("blue")
	first := RemoteQuestion(form).RequestID
	require.NotEqual(t, note, first)
	form.switchTab(1)
	form.questions[1].(*FreeText).editor.SetValue("中文\nOK")
	p = RemoteQuestion(form)
	require.Equal(t, "中文\nOK", p.Input)
	require.Equal(t, 5, p.Cursor)
	second := p.RequestID
	require.NotEqual(t, first, second)
	form.switchTab(2)
	p = RemoteQuestion(form)
	require.Equal(t, "Ready?", p.Title)
	require.NotEqual(t, first, p.RequestID)
	require.NotEqual(t, second, p.RequestID)
	require.Equal(t, "Red", p.Fields[0].Value)
	require.Equal(t, "中文\nOK", p.Fields[1].Value)
	require.Equal(t, "yes", p.Options[p.Selected].ID)
}

func TestRemoteQuestionSingleAndYesNo(t *testing.T) {
	t.Parallel()
	sty := styles.CharmtonePantera()
	form := NewQuestionForm(&sty, question.Request{Questions: []question.Question{
		{Type: question.TypeSingleChoice, Text: "Pick", Choices: []question.Choice{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}}},
		{Type: question.TypeYesNo, Text: "Continue?", Label: strings.Repeat("界", remoteLabelLimit)},
	}})
	form.SetFocused(true)
	q := form.questions[0].(*SingleChoice)
	q.cursorIdx = len(q.Request.Choices)
	q.fillIn.Focus()
	q.fillIn.SetValue("custom")
	p := RemoteQuestion(form)
	require.Equal(t, "custom", p.Input)
	require.Equal(t, 2, p.Selected)
	require.True(t, p.Options[p.Selected].Selected)
	form.switchTab(1)
	p = RemoteQuestion(form)
	require.True(t, utf8.ValidString(p.Title))
	require.Less(t, len(p.Title), 2*remoteLabelLimit)
	require.Equal(t, "No", p.Options[p.Selected].Label)
}
