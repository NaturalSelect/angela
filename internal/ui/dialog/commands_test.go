package dialog

import (
	"testing"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/google"
	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/NaturalSelect/angela/internal/workspace"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

// newTestCommands builds a fully wired Commands dialog the way the app
// does, backed by a configWorkspace so defaultCommands can read config.
func newTestCommands(t *testing.T, cfg *config.Config, sessionID string, hasSession bool, active *workspace.ActiveAgent, custom []commands.CustomCommand, prompts []commands.MCPPrompt) *Commands {
	t.Helper()
	if cfg == nil {
		cfg = &config.Config{}
	}
	s := styles.CharmtonePantera()
	com := &common.Common{
		Styles:    &s,
		Workspace: &configWorkspace{cfg: cfg},
	}
	c, err := NewCommands(com, com.Workspace, CommandsSpec{
		SessionID:      sessionID,
		HasSession:     hasSession,
		Active:         active,
		CustomCommands: custom,
		MCPPrompts:     prompts,
	})
	require.NoError(t, err)
	return c
}

func TestToggleTranslationCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		enabled bool
		label   string
	}{
		{false, "Enable Translation"},
		{true, "Disable Translation"},
	} {
		sty := styles.CharmtonePantera()
		ws := &configWorkspace{cfg: &config.Config{}}
		c, err := NewCommands(&common.Common{Styles: &sty, Workspace: ws}, ws, CommandsSpec{TranslationEnabled: tc.enabled})
		require.NoError(t, err)
		item := findVisibleCommand(c, "toggle_translation")
		require.NotNil(t, item)
		require.Equal(t, tc.label, item.Filter())
		require.Equal(t, ActionToggleTranslation{}, item.Action())
	}
}

func TestSubagentLimitsCommand(t *testing.T) {
	t.Parallel()

	for _, hasSession := range []bool{false, true} {
		c := newTestCommands(t, nil, "", hasSession, nil, nil, nil)
		for _, r := range "subagents" {
			c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		require.Equal(t, ActionEditSubagentLimits{}, c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
	}
}

func TestDataMaskingCommand(t *testing.T) {
	t.Parallel()
	for _, active := range []*workspace.ActiveAgent{nil, {ModelCfg: config.SelectedModel{Model: "test"}}} {
		c := newTestCommands(t, nil, "", false, active, nil, nil)
		item := findVisibleCommand(c, "select_data_masking")
		require.NotNil(t, item)
		require.Equal(t, ActionOpenDialog{DialogID: DataMaskingID}, item.Action())
		label := "Data Masking: Inherit"
		if active != nil {
			label += " (off)"
		}
		require.Equal(t, label, item.Filter())
	}
}

// newCommandsForDefaults builds the menu the way the dialog does, with
// only the fields defaultCommands's session-independent gates read.
// Session/branch/parent gating is already covered by
// commands_branch_test.go.
func newCommandsForDefaults(t *testing.T, cfg *config.Config, hasSession bool, active *workspace.ActiveAgent, dockerAvailable *bool) *Commands {
	t.Helper()
	if cfg == nil {
		cfg = &config.Config{}
	}
	s := styles.CharmtonePantera()
	ws := &configWorkspace{cfg: cfg}
	return &Commands{
		com: &common.Common{
			Styles:    &s,
			Workspace: ws,
		},
		sandboxState:       ws,
		hasSession:         hasSession,
		active:             active,
		dockerMCPAvailable: dockerAvailable,
	}
}

// visibleCommandIDs collects the IDs of the CommandItems currently shown
// in the dialog's list, in display order.
func visibleCommandIDs(c *Commands) []string {
	var ids []string
	for _, it := range c.list.FilteredItems() {
		if ci, ok := it.(*CommandItem); ok && ci != nil {
			ids = append(ids, ci.ID())
		}
	}
	return ids
}

// findVisibleCommand returns the CommandItem with the given ID from the
// dialog's current list, or nil if not present.
func findVisibleCommand(c *Commands, id string) *CommandItem {
	for _, it := range c.list.FilteredItems() {
		if ci, ok := it.(*CommandItem); ok && ci != nil && ci.ID() == id {
			return ci
		}
	}
	return nil
}

func TestCommandType_String(t *testing.T) {
	t.Parallel()

	require.Equal(t, "System", SystemCommands.String())
	require.Equal(t, "User", UserCommands.String())
	require.Equal(t, "MCP", MCPPrompts.String())
}

// TestNewCommands_DefaultSystemCommands verifies the menu opens on the
// system list with the commands that need neither a session nor an
// active agent.
func TestNewCommands_DefaultSystemCommands(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	require.Equal(t, CommandsID, c.ID())
	require.Equal(t, SystemCommands, c.selected)

	ids := visibleCommandIDs(c)
	require.Contains(t, ids, "new_session")
	require.Contains(t, ids, "switch_session")
	require.Contains(t, ids, "switch_model")
	require.Contains(t, ids, "switch_agent")
	require.Contains(t, ids, "suspend")
	require.Contains(t, ids, "quit")
	require.NotContains(t, ids, "session_details", "no session is open yet")
	require.NotContains(t, ids, "show_todos", "no session is open yet")
	require.NotContains(t, ids, "show_tps", "no session is open yet")
	require.NotContains(t, ids, "show_cache", "no session is open yet")
	require.NotContains(t, ids, "show_tree_usage", "no session is open yet")
	require.NotContains(t, ids, "show_ttft", "no session is open yet")
	require.NotContains(t, ids, "scroll_to_top", "no session is open yet")
	require.NotContains(t, ids, "scroll_to_latest_user", "no session is open yet")
	require.Contains(t, ids, "commit", "committing staged changes needs no session")
	require.Contains(t, ids, "describe", "describing a branch needs no session")
}

// TestNewCommands_SessionGatedCommands verifies the commands that only
// make sense with an open session appear once one exists.
func TestNewCommands_SessionGatedCommands(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "sess-1", true, nil, nil, nil)
	ids := visibleCommandIDs(c)
	require.Contains(t, ids, "session_details")
	require.Contains(t, ids, "summarize")
	require.Contains(t, ids, "undo")
	require.Contains(t, ids, "scroll_to_top")
	require.Contains(t, ids, "scroll_to_bottom")
	require.Contains(t, ids, "scroll_to_latest_user")
	require.Contains(t, ids, "toggle_compact")
	require.Contains(t, ids, "show_todos")
	require.Contains(t, ids, "show_tps")
	require.Contains(t, ids, "show_cache")
	require.Contains(t, ids, "show_tree_usage")
	require.Contains(t, ids, "show_ttft")
}

// TestNewCommands_ExportReportNeedsASession pins that the report
// export only appears once a session exists to hold reports.
func TestNewCommands_ExportReportNeedsASession(t *testing.T) {
	t.Parallel()

	withSession := visibleCommandIDs(newTestCommands(t, nil, "sess-1", true, nil, nil, nil))
	require.Contains(t, withSession, "export_report")

	withoutSession := visibleCommandIDs(newTestCommands(t, nil, "", false, nil, nil, nil))
	require.NotContains(t, withoutSession, "export_report", "no session is open yet")
}

// TestNewCommands_OpenReportNeedsASession pins that a report can be
// opened whenever a session exists, in or out of VS Code, because the TUI
// has its own viewer for it.
func TestNewCommands_OpenReportNeedsASession(t *testing.T) {
	t.Parallel()

	withSession := visibleCommandIDs(newTestCommands(t, nil, "sess-1", true, nil, nil, nil))
	require.Contains(t, withSession, "open_report")

	withoutSession := visibleCommandIDs(newTestCommands(t, nil, "", false, nil, nil, nil))
	require.NotContains(t, withoutSession, "open_report", "no session is open yet")
}

// TestNewCommands_ImportReportNeedsASession pins that a report can only
// be imported once a session exists to receive it.
func TestNewCommands_ImportReportNeedsASession(t *testing.T) {
	t.Parallel()

	withSession := visibleCommandIDs(newTestCommands(t, nil, "sess-1", true, nil, nil, nil))
	require.Contains(t, withSession, "import_report")

	withoutSession := visibleCommandIDs(newTestCommands(t, nil, "", false, nil, nil, nil))
	require.NotContains(t, withoutSession, "import_report", "no session is open yet")
}

// TestDefaultCommands_ActiveAgentGating pins which of the thinking
// toggle and the variant selector the menu offers, since they cover
// overlapping ground: a model that reasons without named levels gets
// the plain toggle, while named levels (reasoning or custom) get the
// selector instead.
func TestDefaultCommands_ActiveAgentGating(t *testing.T) {
	t.Parallel()

	t.Run("no active agent offers neither", func(t *testing.T) {
		t.Parallel()
		ids := commandIDs(newCommandsForDefaults(t, nil, false, nil, nil).defaultCommands())
		require.NotContains(t, ids, "toggle_thinking")
		require.NotContains(t, ids, "select_variant")
	})

	t.Run("reasoning without levels offers the thinking toggle", func(t *testing.T) {
		t.Parallel()
		active := &workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{CanReason: true}}}
		items := newCommandsForDefaults(t, nil, false, active, nil).defaultCommands()
		ids := commandIDs(items)
		require.Contains(t, ids, "toggle_thinking")
		require.NotContains(t, ids, "select_variant")

		toggle := commandByID(items, "toggle_thinking")
		require.NotNil(t, toggle)
		require.Contains(t, toggle.Filter(), "Enable Thinking Mode")
	})

	t.Run("thinking already on flips the label to disable", func(t *testing.T) {
		t.Parallel()
		active := &workspace.ActiveAgent{
			CatwalkCfg: config.ProviderModel{Model: catwalk.Model{CanReason: true}},
			Think:      true,
		}
		items := newCommandsForDefaults(t, nil, false, active, nil).defaultCommands()
		toggle := commandByID(items, "toggle_thinking")
		require.NotNil(t, toggle)
		require.Contains(t, toggle.Filter(), "Disable Thinking Mode")
	})

	t.Run("reasoning levels offer the variant selector instead", func(t *testing.T) {
		t.Parallel()
		active := &workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{
			Model: catwalk.Model{CanReason: true, ReasoningLevels: []string{"low", "high"}},
		}}
		ids := commandIDs(newCommandsForDefaults(t, nil, false, active, nil).defaultCommands())
		require.NotContains(t, ids, "toggle_thinking")
		require.Contains(t, ids, "select_variant")
	})

	t.Run("custom variants without reasoning also offer the selector", func(t *testing.T) {
		t.Parallel()
		active := &workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{
			Model:    catwalk.Model{CanReason: false},
			Variants: map[string]config.SelectedModelOverride{"terse": {}},
		}}
		ids := commandIDs(newCommandsForDefaults(t, nil, false, active, nil).defaultCommands())
		require.NotContains(t, ids, "toggle_thinking")
		require.Contains(t, ids, "select_variant")
	})
}

// commandByID returns the item with the given ID, or nil.
func commandByID(items []*CommandItem, id string) *CommandItem {
	for _, it := range items {
		if it.ID() == id {
			return it
		}
	}
	return nil
}

func TestDefaultCommands_FilePickerGating(t *testing.T) {
	t.Parallel()

	imageActive := &workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: true}}}
	textActive := &workspace.ActiveAgent{CatwalkCfg: config.ProviderModel{Model: catwalk.Model{SupportsImages: false}}}

	t.Run("session on an image model offers the file picker", func(t *testing.T) {
		t.Parallel()
		ids := commandIDs(newCommandsForDefaults(t, nil, true, imageActive, nil).defaultCommands())
		require.Contains(t, ids, "file_picker")
	})

	t.Run("session on a recording-only model offers the file picker", func(t *testing.T) {
		t.Parallel()
		model := config.ProviderModel{Attachments: config.AttachmentTypes{"audio"}}
		active := &workspace.ActiveAgent{AttachmentFormats: agent.AttachmentFormatsFor(google.Name, config.ProviderConfig{}, model)}
		ids := commandIDs(newCommandsForDefaults(t, nil, true, active, nil).defaultCommands())
		require.Contains(t, ids, "file_picker")
	})

	t.Run("session on a text-only model hides it", func(t *testing.T) {
		t.Parallel()
		ids := commandIDs(newCommandsForDefaults(t, nil, true, textActive, nil).defaultCommands())
		require.NotContains(t, ids, "file_picker")
	})

	t.Run("no session hides it even on an image model", func(t *testing.T) {
		t.Parallel()
		ids := commandIDs(newCommandsForDefaults(t, nil, false, imageActive, nil).defaultCommands())
		require.NotContains(t, ids, "file_picker")
	})
}

// TestDefaultCommands_DockerMCPGating verifies the enable/disable
// Docker MCP commands are mutually exclusive and depend on both the
// configured state and the availability probe.
func TestDefaultCommands_DockerMCPGating(t *testing.T) {
	t.Parallel()

	trueVal, falseVal := true, false

	t.Run("already enabled shows only disable", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Config{MCP: config.MCPs{config.DockerMCPName: {}}}
		ids := commandIDs(newCommandsForDefaults(t, cfg, false, nil, nil).defaultCommands())
		require.Contains(t, ids, "disable_docker_mcp")
		require.NotContains(t, ids, "enable_docker_mcp")
	})

	t.Run("available and not enabled shows only enable", func(t *testing.T) {
		t.Parallel()
		ids := commandIDs(newCommandsForDefaults(t, nil, false, nil, &trueVal).defaultCommands())
		require.Contains(t, ids, "enable_docker_mcp")
		require.NotContains(t, ids, "disable_docker_mcp")
	})

	t.Run("known unavailable shows neither", func(t *testing.T) {
		t.Parallel()
		ids := commandIDs(newCommandsForDefaults(t, nil, false, nil, &falseVal).defaultCommands())
		require.NotContains(t, ids, "enable_docker_mcp")
		require.NotContains(t, ids, "disable_docker_mcp")
	})

	t.Run("unknown availability shows neither", func(t *testing.T) {
		t.Parallel()
		ids := commandIDs(newCommandsForDefaults(t, nil, false, nil, nil).defaultCommands())
		require.NotContains(t, ids, "enable_docker_mcp")
		require.NotContains(t, ids, "disable_docker_mcp")
	})
}

func TestSandboxCommandSearch(t *testing.T) {
	t.Parallel()

	for _, query := range []string{"sandbox", "Enter sandbox", "Leave sandbox"} {
		s := styles.CharmtonePantera()
		ws := &configWorkspace{cfg: &config.Config{}, canEnterSandbox: true}
		c, err := NewCommands(&common.Common{Styles: &s, Workspace: ws}, ws, CommandsSpec{})
		require.NoError(t, err)
		for _, r := range query {
			c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		require.Equal(t, ActionOpenDialog{DialogID: SandboxID}, c.HandleMsg(enterKey), query)
	}
}

func TestDefaultCommands_SandboxGating(t *testing.T) {
	t.Parallel()

	c := newCommandsForDefaults(t, nil, false, nil, nil)
	c.sandboxState = &configWorkspace{canEnterSandbox: false}
	require.NotContains(t, commandIDs(c.defaultCommands()), SandboxID)

	c.sandboxState = &configWorkspace{canEnterSandbox: true}
	require.Contains(t, commandIDs(c.defaultCommands()), SandboxID)
}

// TestDefaultCommands_YoloSkipMergeGating verifies the enable/disable
// yolo-skip-merge commands are mutually exclusive and named for the
// action they perform, the opposite of the current setting.
func TestDefaultCommands_YoloSkipMergeGating(t *testing.T) {
	t.Parallel()

	t.Run("currently skipping merge approval shows only disable", func(t *testing.T) {
		t.Parallel()
		c := newCommandsForDefaults(t, nil, false, nil, nil)
		c.sandboxState = &configWorkspace{yoloSkipMerge: true}
		ids := commandIDs(c.defaultCommands())
		require.Contains(t, ids, "disable_yolo_skip_merge")
		require.NotContains(t, ids, "enable_yolo_skip_merge")
	})

	t.Run("currently requiring approval shows only enable", func(t *testing.T) {
		t.Parallel()
		c := newCommandsForDefaults(t, nil, false, nil, nil)
		ids := commandIDs(c.defaultCommands())
		require.Contains(t, ids, "enable_yolo_skip_merge")
		require.NotContains(t, ids, "disable_yolo_skip_merge")
	})
}

// TestDefaultCommands_TransparentBackgroundLabel verifies the toggle's
// label always names the action it performs, the opposite of the
// current setting.
func TestDefaultCommands_TransparentBackgroundLabel(t *testing.T) {
	t.Parallel()

	t.Run("unset config defaults to the disable label", func(t *testing.T) {
		t.Parallel()
		item := commandByID(newCommandsForDefaults(t, &config.Config{}, false, nil, nil).defaultCommands(), "toggle_transparent")
		require.NotNil(t, item)
		require.Contains(t, item.Filter(), "Disable Background Color")
	})

	t.Run("transparent already enabled flips to the enable label", func(t *testing.T) {
		t.Parallel()
		on := true
		cfg := &config.Config{Options: &config.Options{TUI: &config.TUIOptions{Transparent: &on}}}
		item := commandByID(newCommandsForDefaults(t, cfg, false, nil, nil).defaultCommands(), "toggle_transparent")
		require.NotNil(t, item)
		require.Contains(t, item.Filter(), "Enable Background Color")
	})
}

// TestDefaultCommands_SwitchAgentModelAlwaysVisible verifies the
// "Switch Agent Model" entry is always on the menu: it is how the
// first override gets set, so it cannot be gated behind one already
// existing.
func TestDefaultCommands_SwitchAgentModelAlwaysVisible(t *testing.T) {
	t.Parallel()

	ids := commandIDs(newCommandsForDefaults(t, nil, false, nil, nil).defaultCommands())
	require.Contains(t, ids, "switch_agent_model")
}

// TestDefaultCommands_ResetCommandsGating verifies each reset only
// appears once there is something for it to clear: the session reset
// needs a model of the session's own, the agent reset needs a pick in
// the tree's table.
// TestDefaultCommands_OpenImageGating verifies "Open Image" is offered
// only with a session and only inside VS Code, since it hands the file to
// the `code` CLI.
func TestDefaultCommands_OpenImageGating(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		hasSession bool
		inVSCode   bool
		want       bool
	}{
		{name: "session in VS Code", hasSession: true, inVSCode: true, want: true},
		{name: "session elsewhere", hasSession: true, inVSCode: false, want: false},
		{name: "no session in VS Code", hasSession: false, inVSCode: true, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCommandsForDefaults(t, nil, tc.hasSession, nil, nil)
			c.inVSCode = tc.inVSCode
			ids := commandIDs(c.defaultCommands())
			if tc.want {
				require.Contains(t, ids, "open_image")
			} else {
				require.NotContains(t, ids, "open_image")
			}
		})
	}
}

func TestDefaultCommands_ResetCommandsGating(t *testing.T) {
	t.Parallel()

	pick := config.ModelSelection{Provider: "acme", Model: "big"}

	t.Run("nothing picked hides both", func(t *testing.T) {
		t.Parallel()
		ids := commandIDs(newCommandsForDefaults(t, &config.Config{}, true, &workspace.ActiveAgent{}, nil).defaultCommands())
		require.NotContains(t, ids, "reset_session_model")
		require.NotContains(t, ids, "reset_agent_models")
	})

	t.Run("a session model reveals only the session reset", func(t *testing.T) {
		t.Parallel()
		active := &workspace.ActiveAgent{SessionModel: pick}
		ids := commandIDs(newCommandsForDefaults(t, &config.Config{}, true, active, nil).defaultCommands())
		require.Contains(t, ids, "reset_session_model")
		require.NotContains(t, ids, "reset_agent_models")
	})

	t.Run("a tree pick reveals only the agent reset", func(t *testing.T) {
		t.Parallel()
		active := &workspace.ActiveAgent{AgentPicks: map[string]config.ModelSelection{"coder": pick}}
		ids := commandIDs(newCommandsForDefaults(t, &config.Config{}, true, active, nil).defaultCommands())
		require.NotContains(t, ids, "reset_session_model")
		require.Contains(t, ids, "reset_agent_models")
	})
}

// TestDefaultCommands_ResetCommandsRunTheirOwnAction pins that the two
// resets are wired to different actions, since mixing them up would clear
// the wrong layer.
func TestDefaultCommands_ResetCommandsRunTheirOwnAction(t *testing.T) {
	t.Parallel()

	pick := config.ModelSelection{Provider: "acme", Model: "big"}
	active := &workspace.ActiveAgent{
		SessionModel: pick,
		AgentPicks:   map[string]config.ModelSelection{"coder": pick},
	}
	items := newCommandsForDefaults(t, &config.Config{}, true, active, nil).defaultCommands()

	session := commandByID(items, "reset_session_model")
	require.NotNil(t, session)
	require.Equal(t, ActionClearSessionModel{}, session.Action())

	agents := commandByID(items, "reset_agent_models")
	require.NotNil(t, agents)
	require.Equal(t, ActionClearAgentModels{}, agents.Action())
}

// TestDefaultCommands_ModelCommandsBySessionKind pins which model
// commands each kind of session offers. A sub-agent runs on what its
// session tree gives it, so the commands that edit a model of its own
// are hidden there; a branch is driven by the user and keeps them all.
// The commands that edit the tree are offered everywhere.
func TestDefaultCommands_ModelCommandsBySessionKind(t *testing.T) {
	t.Parallel()

	pick := config.ModelSelection{Provider: "acme", Model: "big"}
	active := &workspace.ActiveAgent{
		CatwalkCfg: config.ProviderModel{
			Model:    catwalk.Model{CanReason: true},
			Variants: map[string]config.SelectedModelOverride{"terse": {}},
		},
		SessionModel: pick,
		AgentPicks:   map[string]config.ModelSelection{"coder": pick},
	}
	// The thinking toggle and the preset selector exclude each other,
	// so a second model without presets covers the toggle.
	reasoning := &workspace.ActiveAgent{
		CatwalkCfg:   config.ProviderModel{Model: catwalk.Model{CanReason: true}},
		SessionModel: pick,
		AgentPicks:   map[string]config.ModelSelection{"coder": pick},
	}

	local := []string{"switch_model", "select_variant", "toggle_thinking", "reset_session_model"}
	tree := []string{"switch_agent_model", "reset_agent_models"}

	for _, tt := range []struct {
		name      string
		hasParent bool
		inBranch  bool
		hidden    bool
	}{
		{"top-level session", false, false, false},
		{"branch", true, true, false},
		{"sub-agent", true, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var ids []string
			for _, a := range []*workspace.ActiveAgent{active, reasoning} {
				c := newCommandsForDefaults(t, &config.Config{}, true, a, nil)
				c.hasParent, c.inBranch = tt.hasParent, tt.inBranch
				ids = append(ids, commandIDs(c.defaultCommands())...)
			}

			for _, id := range local {
				if tt.hidden {
					require.NotContains(t, ids, id, "%s must be hidden in a %s", id, tt.name)
				} else {
					require.Contains(t, ids, id, "%s must be offered in a %s", id, tt.name)
				}
			}
			for _, id := range tree {
				require.Contains(t, ids, id, "%s edits the tree and must be offered in a %s", id, tt.name)
			}
		})
	}
}

func TestCommands_HandleMsg_Close(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	require.Equal(t, ActionClose{}, c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEscape}))
}

// TestCommands_HandleMsg_Navigation verifies up/down wrap around the
// ends of the list.
func TestCommands_HandleMsg_Navigation(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	require.True(t, c.list.IsSelectedFirst())

	c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	require.True(t, c.list.IsSelectedLast(), "up from the first item must wrap to the last")

	c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	require.True(t, c.list.IsSelectedFirst(), "down from the last item must wrap to the first")
}

// TestCommands_HandleMsg_Select verifies enter dispatches the
// highlighted command's action.
func TestCommands_HandleMsg_Select(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	item, ok := c.list.SelectedItem().(*CommandItem)
	require.True(t, ok)

	action := c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	require.Equal(t, item.Action(), action)
}

// TestCommands_HandleMsg_ShortcutBypassesSelection verifies a key that
// matches a command's shortcut fires that command directly, regardless
// of which item is currently highlighted.
func TestCommands_HandleMsg_ShortcutBypassesSelection(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	c.list.SelectNext()

	action := c.HandleMsg(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	require.Equal(t, ActionNewSession{}, action)
}

// TestCommands_HandleMsg_TypingFiltersList verifies free text narrows
// the list through the shared fuzzy filter.
func TestCommands_HandleMsg_TypingFiltersList(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	var lastAction Action
	for _, r := range "quit" {
		lastAction = c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, ok := lastAction.(ActionCmd)
	require.True(t, ok)

	ids := visibleCommandIDs(c)
	require.Equal(t, []string{"quit"}, ids)
}

// TestCommands_HandleMsg_TypingTodoFiltersToShowTodos verifies the
// "todo"/"todos" aliases make the show_todos command reachable by
// typing "/todo", the way a user would invoke it.
func TestCommands_HandleMsg_TypingTodoFiltersToShowTodos(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "sess-1", true, nil, nil, nil)
	for _, r := range "todos" {
		c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}

	require.Contains(t, visibleCommandIDs(c), "show_todos")
}

// TestCommands_HandleMsg_TypingTpsFiltersToShowTPS verifies the "tps"
// alias makes the show_tps command reachable by typing "/tps", the
// way a user would invoke it.
func TestCommands_HandleMsg_TypingTpsFiltersToShowTPS(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "sess-1", true, nil, nil, nil)
	for _, r := range "tps" {
		c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}

	require.Contains(t, visibleCommandIDs(c), "show_tps")
}

// TestCommands_HandleMsg_TypingCacheFiltersToShowCache verifies the
// "cache" alias makes the show_cache command reachable by typing
// "/cache", the way a user would invoke it.
func TestCommands_HandleMsg_TypingCacheFiltersToShowCache(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "sess-1", true, nil, nil, nil)
	for _, r := range "cache" {
		c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}

	require.Contains(t, visibleCommandIDs(c), "show_cache")
}

// TestCommands_HandleMsg_TypingUsageFiltersToShowTreeUsage verifies the
// "usage" alias makes the show_tree_usage command reachable by typing
// "/usage", the way a user would invoke it.
func TestCommands_HandleMsg_TypingUsageFiltersToShowTreeUsage(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "sess-1", true, nil, nil, nil)
	for _, r := range "usage" {
		c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}

	require.Contains(t, visibleCommandIDs(c), "show_tree_usage")
}

// TestCommands_HandleMsg_TypingTTFTFiltersToShowTTFT verifies the
// "ttft" alias makes the show_ttft command reachable by typing "/ttft",
// the way a user would invoke it.
func TestCommands_HandleMsg_TypingTTFTFiltersToShowTTFT(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "sess-1", true, nil, nil, nil)
	for _, r := range "ttft" {
		c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}

	require.Contains(t, visibleCommandIDs(c), "show_ttft")
}

// TestCommands_HandleMsg_TabCycling verifies tab is inert with only
// system commands, and cycles through user/MCP types once they exist.
func TestCommands_HandleMsg_TabCycling(t *testing.T) {
	t.Parallel()

	t.Run("without custom commands or MCP prompts, tab is a no-op", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
		require.Equal(t, SystemCommands, c.selected)
		c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
		require.Equal(t, SystemCommands, c.selected)
	})

	t.Run("cycles through user and MCP command types", func(t *testing.T) {
		t.Parallel()
		custom := []commands.CustomCommand{{ID: "c1", Name: "Custom One", Content: "do it"}}
		prompts := []commands.MCPPrompt{{ID: "p1", Title: "Prompt One", PromptID: "prompt-1", ClientID: "client-1"}}
		c := newTestCommands(t, nil, "", false, nil, custom, prompts)

		c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
		require.Equal(t, UserCommands, c.selected)
		require.Contains(t, visibleCommandIDs(c), "custom_c1")

		c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
		require.Equal(t, MCPPrompts, c.selected)

		c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
		require.Equal(t, SystemCommands, c.selected, "tab wraps back to system commands")

		c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
		require.Equal(t, MCPPrompts, c.selected, "shift+tab wraps backward")
	})
}

// TestCommands_NextCommandType pins the forward cycle order across
// every combination of available command types.
func TestCommands_NextCommandType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		selected   CommandType
		hasCustom  bool
		hasPrompts bool
		want       CommandType
	}{
		{"system with nothing else wraps to itself", SystemCommands, false, false, SystemCommands},
		{"system advances to user when custom commands exist", SystemCommands, true, false, UserCommands},
		{"system skips to MCP when only prompts exist", SystemCommands, false, true, MCPPrompts},
		{"system prefers user over MCP when both exist", SystemCommands, true, true, UserCommands},
		{"user advances to MCP when prompts exist", UserCommands, true, true, MCPPrompts},
		{"user wraps to system without prompts", UserCommands, true, false, SystemCommands},
		{"MCP always wraps to system", MCPPrompts, true, true, SystemCommands},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &Commands{selected: tc.selected}
			if tc.hasCustom {
				c.customCommands = []commands.CustomCommand{{ID: "x"}}
			}
			if tc.hasPrompts {
				c.mcpPrompts = []commands.MCPPrompt{{ID: "y"}}
			}
			require.Equal(t, tc.want, c.nextCommandType())
		})
	}
}

// TestCommands_PreviousCommandType pins the backward cycle order
// across every combination of available command types.
func TestCommands_PreviousCommandType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		selected   CommandType
		hasCustom  bool
		hasPrompts bool
		want       CommandType
	}{
		{"system with nothing else wraps to itself", SystemCommands, false, false, SystemCommands},
		{"system steps back to MCP when prompts exist", SystemCommands, false, true, MCPPrompts},
		{"system steps back to user when only custom commands exist", SystemCommands, true, false, UserCommands},
		{"system prefers MCP over user when both exist", SystemCommands, true, true, MCPPrompts},
		{"user always steps back to system", UserCommands, true, true, SystemCommands},
		{"MCP steps back to user when custom commands exist", MCPPrompts, true, true, UserCommands},
		{"MCP steps back to system without custom commands", MCPPrompts, false, true, SystemCommands},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &Commands{selected: tc.selected}
			if tc.hasCustom {
				c.customCommands = []commands.CustomCommand{{ID: "x"}}
			}
			if tc.hasPrompts {
				c.mcpPrompts = []commands.MCPPrompt{{ID: "y"}}
			}
			require.Equal(t, tc.want, c.previousCommandType())
		})
	}
}

// TestCommands_HandleMsg_DockerMCPAvailabilityChecked verifies the
// availability result is recorded, the in-flight flag clears, and the
// highlighted command survives the resulting rebuild while viewing
// system commands, but a different view is left untouched.
func TestCommands_HandleMsg_DockerMCPAvailabilityChecked(t *testing.T) {
	t.Parallel()

	t.Run("preserves the selection while on system commands", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		for i, id := range visibleCommandIDs(c) {
			if id == "suspend" {
				c.list.SetSelected(i)
				break
			}
		}
		selected, ok := c.list.SelectedItem().(*CommandItem)
		require.True(t, ok)
		require.Equal(t, "suspend", selected.ID())

		action := c.HandleMsg(dockerMCPAvailabilityCheckedMsg{available: true})
		require.Nil(t, action)
		require.NotNil(t, c.dockerMCPAvailable)
		require.True(t, *c.dockerMCPAvailable)
		require.False(t, c.dockerMCPCheckInFlight)

		after, ok := c.list.SelectedItem().(*CommandItem)
		require.True(t, ok)
		require.Equal(t, "suspend", after.ID(), "the highlighted command must survive the rebuild")
	})

	t.Run("updates availability without rebuilding a non-system view", func(t *testing.T) {
		t.Parallel()
		custom := []commands.CustomCommand{{ID: "c1", Name: "Custom One"}}
		c := newTestCommands(t, nil, "", false, nil, custom, nil)
		c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
		require.Equal(t, UserCommands, c.selected)

		c.HandleMsg(dockerMCPAvailabilityCheckedMsg{available: false})
		require.NotNil(t, c.dockerMCPAvailable)
		require.False(t, *c.dockerMCPAvailable)
		require.Equal(t, UserCommands, c.selected, "a non-system view must not be reset")
	})

	t.Run("keeps what the user has typed", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		for _, r := range "quit" {
			c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		require.Equal(t, []string{"quit"}, visibleCommandIDs(c))

		c.HandleMsg(dockerMCPAvailabilityCheckedMsg{available: true})

		require.Equal(t, "quit", c.input.Value())
		require.Equal(t, []string{"quit"}, visibleCommandIDs(c))
		selected, ok := c.list.SelectedItem().(*CommandItem)
		require.True(t, ok)
		require.Equal(t, "quit", selected.ID())
	})
}

// TestCommands_Draw_WidthChangeKeepsTypedFilter verifies a resize while the
// user is typing rebuilds the width-dependent items without discarding the
// filter.
func TestCommands_Draw_WidthChangeKeepsTypedFilter(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	c.Draw(uv.NewScreenBuffer(60, 24), uv.Rect(0, 0, 60, 24))
	for _, r := range "quit" {
		c.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	require.Equal(t, []string{"quit"}, visibleCommandIDs(c))

	c.Draw(uv.NewScreenBuffer(100, 24), uv.Rect(0, 0, 100, 24))

	require.Equal(t, "quit", c.input.Value())
	require.Equal(t, []string{"quit"}, visibleCommandIDs(c))
}

// TestCommands_HandleMsg_SpinnerTick verifies the spinner only
// animates while the dialog is loading.
func TestCommands_HandleMsg_SpinnerTick(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	require.Nil(t, c.HandleMsg(spinner.TickMsg{}), "ticks are ignored while not loading")

	c.StartLoading()
	action := c.HandleMsg(spinner.TickMsg{})
	_, ok := action.(ActionCmd)
	require.True(t, ok, "a loading dialog must keep animating")
}

// TestCommands_InitialCmd verifies the Docker MCP probe fires exactly
// once: not when the result is already known, not when a check is
// already in flight, and it marks the flight flag when it does start.
func TestCommands_InitialCmd(t *testing.T) {
	t.Parallel()

	t.Run("known availability skips the check", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		known := true
		c.dockerMCPAvailable = &known
		require.Nil(t, c.InitialCmd())
	})

	t.Run("a check already in flight is not duplicated", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		c.dockerMCPAvailable = nil
		c.dockerMCPCheckInFlight = true
		require.Nil(t, c.InitialCmd())
	})

	t.Run("unknown availability starts a check", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		c.dockerMCPAvailable = nil
		c.dockerMCPCheckInFlight = false
		cmd := c.InitialCmd()
		require.NotNil(t, cmd)
		require.True(t, c.dockerMCPCheckInFlight)
		// A workspace without a store cannot probe Docker on the host.
		require.Equal(t, dockerMCPAvailabilityCheckedMsg{available: false}, cmd())
	})
}

// TestCommands_SetCustomCommands verifies the stored commands refresh
// the visible list only when the user command type is showing.
func TestCommands_SetCustomCommands(t *testing.T) {
	t.Parallel()

	custom := []commands.CustomCommand{{ID: "c1", Name: "Custom One"}}

	t.Run("refreshes the list when user commands are showing", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		c.selected = UserCommands
		c.SetCustomCommands(custom)
		require.Equal(t, custom, c.customCommands)
		require.Contains(t, visibleCommandIDs(c), "custom_c1")
	})

	t.Run("stores the commands without touching a different view", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		before := visibleCommandIDs(c)
		c.SetCustomCommands(custom)
		require.Equal(t, custom, c.customCommands)
		require.Equal(t, before, visibleCommandIDs(c))
	})
}

// TestCommands_SetMCPPrompts verifies the stored prompts refresh the
// visible list only when the MCP command type is showing.
func TestCommands_SetMCPPrompts(t *testing.T) {
	t.Parallel()

	prompts := []commands.MCPPrompt{{ID: "p1", Title: "Prompt One", PromptID: "prompt-1"}}

	t.Run("refreshes the list when MCP prompts are showing", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		c.selected = MCPPrompts
		c.SetMCPPrompts(prompts)
		require.Equal(t, prompts, c.mcpPrompts)
		require.Len(t, visibleCommandIDs(c), 1)
	})

	t.Run("stores the prompts without touching a different view", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		before := visibleCommandIDs(c)
		c.SetMCPPrompts(prompts)
		require.Equal(t, prompts, c.mcpPrompts)
		require.Equal(t, before, visibleCommandIDs(c))
	})
}

// TestCommands_StartStopLoading verifies the spinner starts once,
// ignores a repeated start, and stops cleanly.
func TestCommands_StartStopLoading(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	require.False(t, c.loading)

	cmd := c.StartLoading()
	require.NotNil(t, cmd)
	require.True(t, c.loading)

	require.Nil(t, c.StartLoading(), "starting while already loading must not restart the spinner")

	c.StopLoading()
	require.False(t, c.loading)
}

// TestCommands_Draw covers the visible content across the default
// list, the radio view once alternate types exist, and the loading
// state.
func TestCommands_Draw(t *testing.T) {
	t.Parallel()

	t.Run("system commands", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		scr := uv.NewScreenBuffer(60, 24)
		c.Draw(scr, uv.Rect(0, 0, 60, 24))
		content := ansi.Strip(scr.Render())
		require.Contains(t, content, "Commands")
		require.Contains(t, content, "New Session")
	})

	t.Run("radio view appears once alternate command types exist", func(t *testing.T) {
		t.Parallel()
		custom := []commands.CustomCommand{{ID: "c1", Name: "Custom One"}}
		c := newTestCommands(t, nil, "", false, nil, custom, nil)
		scr := uv.NewScreenBuffer(60, 24)
		c.Draw(scr, uv.Rect(0, 0, 60, 24))
		content := ansi.Strip(scr.Render())
		require.Contains(t, content, "System")
		require.Contains(t, content, "User")
	})

	t.Run("loading state shows the generating prompt hint", func(t *testing.T) {
		t.Parallel()
		c := newTestCommands(t, nil, "", false, nil, nil, nil)
		c.StartLoading()
		scr := uv.NewScreenBuffer(60, 24)
		c.Draw(scr, uv.Rect(0, 0, 60, 24))
		content := ansi.Strip(scr.Render())
		require.Contains(t, content, "Generating Prompt...")
	})
}

// TestCommandsRadioView verifies the radio row is hidden with only
// system commands, and otherwise names each available type.
func TestCommandsRadioView(t *testing.T) {
	t.Parallel()

	s := styles.CharmtonePantera()

	require.Empty(t, commandsRadioView(&s, SystemCommands, false, false))

	withUser := ansi.Strip(commandsRadioView(&s, SystemCommands, true, false))
	require.Contains(t, withUser, "System")
	require.Contains(t, withUser, "User")
	require.NotContains(t, withUser, "MCP")

	withBoth := ansi.Strip(commandsRadioView(&s, MCPPrompts, true, true))
	require.Contains(t, withBoth, "System")
	require.Contains(t, withBoth, "User")
	require.Contains(t, withBoth, "MCP")
}

// TestCommands_Help verifies the short help exposes the primary
// bindings, and that Tab is only advertised when there is a second or
// third tab it could actually cycle to — a bare System-only menu has
// nothing for Tab to do, so it must be absent from both help views.
func TestCommands_Help(t *testing.T) {
	t.Parallel()

	c := newTestCommands(t, nil, "", false, nil, nil, nil)
	require.Len(t, c.ShortHelp(), 3)
	require.NotContains(t, c.ShortHelp(), c.keyMap.Tab)

	var flat []string
	for _, row := range c.FullHelp() {
		for _, b := range row {
			flat = append(flat, b.Help().Key)
		}
	}
	require.Contains(t, flat, c.keyMap.Select.Help().Key)
	require.Contains(t, flat, c.keyMap.Close.Help().Key)
	require.NotContains(t, flat, c.keyMap.Tab.Help().Key)
}

// TestCommands_Help_WithUserCommandsShowsTab covers the counterpart to
// TestCommands_Help: once a second tab exists, Tab becomes real and both
// help views must advertise it.
func TestCommands_Help_WithUserCommandsShowsTab(t *testing.T) {
	t.Parallel()

	custom := []commands.CustomCommand{{ID: "c1", Name: "Custom One"}}
	c := newTestCommands(t, nil, "", false, nil, custom, nil)
	require.Len(t, c.ShortHelp(), 4)
	require.Contains(t, c.ShortHelp(), c.keyMap.Tab)

	var flat []string
	for _, row := range c.FullHelp() {
		for _, b := range row {
			flat = append(flat, b.Help().Key)
		}
	}
	require.Contains(t, flat, c.keyMap.Tab.Help().Key)
}

// TestCommands_SetCommandItems_MCPPrompts verifies MCP prompt items
// dispatch ActionRunMCPPrompt with the prompt's identifying fields.
func TestCommands_SetCommandItems_MCPPrompts(t *testing.T) {
	t.Parallel()

	prompts := []commands.MCPPrompt{{
		ID:          "p1",
		Title:       "Prompt One",
		Description: "does a thing",
		PromptID:    "prompt-1",
		ClientID:    "client-1",
	}}
	c := newTestCommands(t, nil, "", false, nil, nil, prompts)
	c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, MCPPrompts, c.selected)

	items := c.list.FilteredItems()
	require.Len(t, items, 1)
	item, ok := items[0].(*CommandItem)
	require.True(t, ok)

	action, ok := item.Action().(ActionRunMCPPrompt)
	require.True(t, ok)
	require.Equal(t, "prompt-1", action.PromptID)
	require.Equal(t, "client-1", action.ClientID)
}

// TestCommands_SetCommandItems_CustomCommand verifies a plain custom
// command dispatches ActionRunCustomCommand with its content.
func TestCommands_SetCommandItems_CustomCommand(t *testing.T) {
	t.Parallel()

	custom := []commands.CustomCommand{{ID: "c1", Name: "Custom One", Content: "do the thing"}}
	c := newTestCommands(t, nil, "", false, nil, custom, nil)
	c.HandleMsg(tea.KeyPressMsg{Code: tea.KeyTab})

	item := findVisibleCommand(c, "custom_c1")
	require.NotNil(t, item)

	action, ok := item.Action().(ActionRunCustomCommand)
	require.True(t, ok)
	require.Equal(t, "do the thing", action.Content)
}

// TestCommands_CursorAccountsForWideRunes verifies the filter input's
// screen cursor lands past double-width runes (CJK text) by their
// real display width, not by rune count.
func TestCommands_CursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	cASCII := newTestCommands(t, nil, "", false, nil, nil, nil)
	for _, r := range "abc" {
		cASCII.HandleMsg(keyMsg(r))
	}
	curASCII := cASCII.Cursor()
	require.NotNil(t, curASCII)

	cCJK := newTestCommands(t, nil, "", false, nil, nil, nil)
	for _, r := range "不好呀" {
		cCJK.HandleMsg(keyMsg(r))
	}
	curCJK := cCJK.Cursor()
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}

// TestNewCommands_ExportProfileNeedsNoSession pins that exporting a profile
// is offered even before a session exists, since it describes the process
// rather than a conversation.
func TestNewCommands_ExportProfileNeedsNoSession(t *testing.T) {
	t.Parallel()

	withoutSession := visibleCommandIDs(newTestCommands(t, nil, "", false, nil, nil, nil))
	require.Contains(t, withoutSession, "export_profile")

	withSession := visibleCommandIDs(newTestCommands(t, nil, "sess-1", true, nil, nil, nil))
	require.Contains(t, withSession, "export_profile")
}
