package model

import (
	"image"
	"strings"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/workspace"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

// TestEditorPromptCarriesMode pins that the three input modes are told apart
// by color alone — the glyphs must stay identical so the gutter width never
// shifts under the textarea.
func TestEditorPromptCarriesMode(t *testing.T) {
	pinTTLs(t)

	render := func(bang bool, mode permission.PermissionMode) string {
		m, ws := newMockBusyUI(t)
		ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
		m.textarea.Focus()
		m.textarea.SetWidth(40)
		m.bangMode = bang
		m.permissionModeCache.set(mode)
		m.setEditorPrompt(mode)
		return m.textarea.View()
	}

	normal := render(false, permission.ModeManual)
	bang := render(true, permission.ModeManual)
	autoAccept := render(false, permission.ModeAutoAcceptEdits)
	yolo := render(false, permission.ModeYolo)

	require.NotEqual(t, normal, bang, "bang mode must recolor the prompt")
	require.NotEqual(t, normal, autoAccept, "auto-accept-edits mode must recolor the prompt")
	require.NotEqual(t, normal, yolo, "yolo mode must recolor the prompt")
	require.NotEqual(t, autoAccept, yolo, "auto-accept-edits and yolo must use different colors")

	// Colors differ, glyphs do not: the gutter keeps its width in every mode.
	require.Equal(t, ansi.Strip(normal), ansi.Strip(bang))
	require.Equal(t, ansi.Strip(normal), ansi.Strip(autoAccept))
	require.Equal(t, ansi.Strip(normal), ansi.Strip(yolo))

	lines := strings.Split(ansi.Strip(normal), "\n")
	require.True(t, strings.HasPrefix(lines[0], editorPromptGlyph),
		"the marker opens the first line, got %q", lines[0])
	for _, line := range lines[1:] {
		require.False(t, strings.HasPrefix(line, editorPromptGlyph),
			"the marker belongs on the first line only, got %q", line)
	}
}

// TestEditorPromptFunc_YoloSandboxUsesDedicatedRailStyle pins that a
// sandboxed yolo session gets its own gutter color: the sandbox already
// enforces the boundaries yolo mode skips past, so the color should read
// as less dangerous than plain yolo rather than reusing its rail as-is.
func TestEditorPromptFunc_YoloSandboxUsesDedicatedRailStyle(t *testing.T) {
	pinTTLs(t)

	render := func(sandboxActive bool) string {
		m, ws := newMockBusyUI(t)
		ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
		m.textarea.Focus()
		m.textarea.SetWidth(40)
		m.sandboxActive = sandboxActive
		m.permissionModeCache.set(permission.ModeYolo)
		m.setEditorPrompt(permission.ModeYolo)
		return m.textarea.View()
	}

	plain := render(false)
	sandboxed := render(true)
	require.NotEqual(t, plain, sandboxed, "the sandboxed yolo rail must use its own color")
	require.Equal(t, ansi.Strip(plain), ansi.Strip(sandboxed), "the glyph must stay identical; only the color differs")
}

// TestEditorBorderStyle pins the box-border color to the same input-mode
// precedence as the prompt gutter (bang > yolo > auto-accept-edits >
// focus), including the sandbox override on the yolo branch.
func TestEditorBorderStyle(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	sty := m.com.Styles

	for _, tc := range []struct {
		name  string
		setup func(m *UI)
		want  lipgloss.Style
	}{
		{
			name: "bang mode wins over everything else",
			setup: func(m *UI) {
				m.bangMode = true
				m.permissionModeCache.set(permission.ModeYolo)
				m.sandboxActive = true
			},
			want: sty.Editor.RailBang,
		},
		{
			name: "yolo mode without sandbox",
			setup: func(m *UI) {
				m.bangMode = false
				m.sandboxActive = false
				m.permissionModeCache.set(permission.ModeYolo)
			},
			want: sty.Editor.RailYolo,
		},
		{
			name: "yolo mode with sandbox uses the dedicated rail",
			setup: func(m *UI) {
				m.sandboxActive = true
				m.permissionModeCache.set(permission.ModeYolo)
			},
			want: sty.Editor.RailYoloSandbox,
		},
		{
			name: "auto-accept-edits mode",
			setup: func(m *UI) {
				m.sandboxActive = false
				m.permissionModeCache.set(permission.ModeAutoAcceptEdits)
			},
			want: sty.Editor.RailAutoAcceptEdits,
		},
		{
			name: "manual mode with the editor focused",
			setup: func(m *UI) {
				m.permissionModeCache.set(permission.ModeManual)
				m.focus = uiFocusEditor
			},
			want: sty.Editor.BorderFocused,
		},
		{
			name: "manual mode without focus falls back to the plain border",
			setup: func(m *UI) {
				m.permissionModeCache.set(permission.ModeManual)
				m.focus = uiFocusMain
			},
			want: sty.Editor.Border,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tm, _ := newMockBusyUI(t)
			tc.setup(tm)
			require.Equal(t, tc.want, tm.editorBorderStyle())
		})
	}
}

// TestEditorCaptionDegradesWithWidth pins that the caption never overflows and
// drops the agent name before the model name when space runs out.
func TestEditorCaptionDegradesWithWidth(t *testing.T) {
	pinTTLs(t)

	ws, _ := detailsMockWorkspace(t)
	m := newBusyUIWithWorkspace(ws)
	m.session = &session.Session{ID: "s1", Title: "a session"}
	m.agentReady = true
	m.agentActiveKnown = true
	m.agentActiveSession = m.currentSessionID()
	m.agentActive = workspace.ActiveAgent{
		AgentID:    "coder",
		AgentName:  "coder",
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{Name: "claude-sonnet-4-5"}},
	}
	require.NotNil(t, m.activeAgent(), "the caption needs a resolved agent")

	for _, width := range []int{200, 100, 80, 60, 30, 12, 1} {
		m.width = width
		out := m.editorCaption(width)
		require.LessOrEqual(t, ansi.StringWidth(out), width,
			"caption must fit width %d, got %q", width, out)
	}

	m.width = 200
	wide := m.editorCaption(200)
	m.width = 60
	narrow := m.editorCaption(60)
	require.Contains(t, wide, "coder", "wide captions name the agent")
	require.NotContains(t, narrow, "coder",
		"narrow captions drop the agent name and keep the model")
	require.Contains(t, narrow, "claude-sonnet-4-5")
	m.translation = config.TranslationPolicy{Enabled: true, CommunicationLanguage: "中文", WorkingLanguage: "English"}
	require.Contains(t, m.editorCaption(200), "中文 ↔ English")
	require.Equal(t, narrow, m.editorCaption(60))
	m.bangMode = true
	require.NotContains(t, m.editorCaption(200), "English")
}

// TestEditorCaptionShowsReasoningEffort pins that a model with graduated
// reasoning levels names its effort in the caption, formatted the same way
// the sidebar does, and that narrow terminals drop it alongside the agent
// name. A model with only a binary think toggle has no effort scale, so it
// must not show one.
func TestEditorCaptionShowsReasoningEffort(t *testing.T) {
	pinTTLs(t)

	ws, _ := detailsMockWorkspace(t)
	m := newBusyUIWithWorkspace(ws)
	m.session = &session.Session{ID: "s1", Title: "a session"}
	m.agentReady = true
	m.agentActiveKnown = true
	m.agentActiveSession = m.currentSessionID()
	m.agentActive = workspace.ActiveAgent{
		AgentID:   "coder",
		AgentName: "coder",
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			Name:                   "claude-opus-5-5",
			CanReason:              true,
			ReasoningLevels:        []string{"high", "max", "xhigh"},
			DefaultReasoningEffort: "xhigh",
		}},
	}

	m.width = 200
	wide := m.editorCaption(200)
	require.Contains(t, wide, "X-High", "wide captions name the reasoning effort")

	m.width = 60
	narrow := m.editorCaption(60)
	require.NotContains(t, narrow, "X-High",
		"narrow captions drop the effort alongside the agent name")

	m.agentActive.CatwalkCfg.ReasoningLevels = nil
	m.agentActive.CatwalkCfg.DefaultReasoningEffort = ""
	m.width = 200
	require.NotContains(t, m.editorCaption(200), "X-High",
		"a think-only model has no effort level to show")
}

// A stack that holds more than reasoning levels is named in the caption,
// in apply order, in place of the effort it resolves to. A stack of
// levels alone still reads as the effort.
func TestEditorCaptionNamesAStackedVariantCombination(t *testing.T) {
	pinTTLs(t)

	ws, _ := detailsMockWorkspace(t)
	m := newBusyUIWithWorkspace(ws)
	m.session = &session.Session{ID: "s1", Title: "a session"}
	m.agentReady = true
	m.agentActiveKnown = true
	m.agentActiveSession = m.currentSessionID()
	m.agentActive = workspace.ActiveAgent{
		AgentID:   "coder",
		AgentName: "coder",
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			Name:                   "claude-opus-5-5",
			CanReason:              true,
			ReasoningLevels:        []string{"high", "xhigh"},
			DefaultReasoningEffort: "xhigh",
		}},
		Variants: config.VariantStack{"deep", "xhigh"},
	}

	m.width = 200
	wide := m.editorCaption(200)
	require.Contains(t, wide, "deep+xhigh")
	require.NotContains(t, wide, "X-High")

	m.width = 60
	require.NotContains(t, m.editorCaption(60), "deep+xhigh", "narrow captions keep only the model")

	m.agentActive.Variants = config.VariantStack{"xhigh"}
	m.width = 200
	require.Contains(t, m.editorCaption(200), "X-High")

	m.agentActive.CatwalkCfg.ReasoningLevels = nil
	m.agentActive.Variants = config.VariantStack{"fast"}
	require.Contains(t, m.editorCaption(200), "fast", "a model without levels still shows its variant")
}

func TestVariantStackInfo(t *testing.T) {
	t.Parallel()

	model := config.ProviderModel{Model: catwalk.Model{ReasoningLevels: []string{"high"}}}

	require.Empty(t, variantStackInfo(model, nil))
	require.Empty(t, variantStackInfo(model, config.VariantStack{"high"}), "the reasoning line already shows a lone level")
	require.Equal(t, "Variant deep", variantStackInfo(model, config.VariantStack{"deep"}))
	require.Equal(t, "Variants high → deep → fast", variantStackInfo(model, config.VariantStack{"high", "deep", "fast"}))
}

// TestEditorPlaceholderHasNoPersonality pins the fixed placeholder: it must
// tell the user what to do rather than emit a random mood word.
func TestEditorPlaceholderHasNoPersonality(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	m.width = 120

	require.Equal(t, "Ask anything — / for commands, @ for agents, # for files, & for skills", m.editorPlaceholder())

	m.width = 40
	require.Equal(t, "Ask anything…", m.editorPlaceholder())

	m.width = 120
	m.bangMode = true
	require.Equal(t, "Run a command on the host", m.editorPlaceholder())
	require.Contains(t, m.editorCaption(m.width), "host shell")

	m.bangMode = false
	m.permissionModeCache.set(permission.ModeYolo)
	require.Contains(t, m.editorPlaceholder(), "permissions are skipped")

	m.permissionModeCache.set(permission.ModeAutoAcceptEdits)
	require.Contains(t, m.editorPlaceholder(), "Auto-accepting edits")
}

// TestEditorHeightIsStable pins the editor's vertical footprint: the textarea
// plus its box chrome, never varying with the input mode.
func TestEditorHeightIsStable(t *testing.T) {
	pinTTLs(t)

	m, ws := newMockBusyUI(t)
	ws.EXPECT().AgentIsReady().Return(true).AnyTimes()
	m.width = 120
	m.textarea.SetWidth(100)

	for _, tc := range []struct {
		name string
		bang bool
		mode permission.PermissionMode
	}{
		{"normal", false, permission.ModeManual},
		{"bang", true, permission.ModeManual},
		{"auto-accept-edits", false, permission.ModeAutoAcceptEdits},
		{"yolo", false, permission.ModeYolo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.bangMode = tc.bang
			m.permissionModeCache.set(tc.mode)
			m.setEditorPrompt(tc.mode)

			require.Equal(t, m.textarea.Height()+editorHeightMargin, m.editorHeight(),
				"editor height must not depend on the input mode")
		})
	}
}

// TestPromptBoxDrawsBorderAndLabel pins the input as a box rather than a run of
// printed characters: a closed frame, with the run context inset into the
// bottom border instead of printed on a row of its own.
func TestPromptBoxDrawsBorderAndLabel(t *testing.T) {
	pinTTLs(t)

	ws, _ := detailsMockWorkspace(t)
	m := newBusyUIWithWorkspace(ws)
	m.session = &session.Session{ID: "s1", Title: "a session"}
	m.agentReady = true
	m.agentActiveKnown = true
	m.agentActiveSession = m.currentSessionID()
	m.agentActive = workspace.ActiveAgent{
		AgentID:    "coder",
		AgentName:  "coder",
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{Name: "claude-sonnet-4-5"}},
	}
	m.width = 60
	m.textarea.SetWidth(60 - editorBoxBorders)

	const w, h = 60, 6
	buf := uv.NewScreenBuffer(w, h)
	m.drawPromptBox(&buf, image.Rect(0, 0, w, h))

	rows := strings.Split(buf.Render(), "\n")
	require.Len(t, rows, h)
	for i, r := range rows {
		rows[i] = strings.TrimRight(ansi.Strip(r), " ")
	}

	// Row 0 is the attachments strip; the box opens beneath it.
	require.True(t, strings.HasPrefix(rows[1], "╭"), "box opens with a corner, got %q", rows[1])
	require.True(t, strings.HasSuffix(rows[1], "╮"), "box top closes, got %q", rows[1])

	for i, row := range rows[2 : h-1] {
		require.True(t, strings.HasPrefix(row, "│"),
			"box row %d carries the left border, got %q", i, row)
	}

	bottom := rows[h-1]
	require.True(t, strings.HasPrefix(bottom, "╰"), "box bottom opens, got %q", bottom)
	require.True(t, strings.HasSuffix(bottom, "╯"), "box bottom closes, got %q", bottom)
	require.Contains(t, bottom, "claude-sonnet-4-5",
		"the run context is inset into the bottom border, not printed on its own row")
}

// TestPromptBoxPaintsNoBackground pins the box as chrome drawn onto whatever
// is already underneath it. None of its styles set a background, so none of
// its cells may end up carrying one: a painted background turns the frame into
// a visibly different patch on any terminal whose own background is not an
// exact match — which is every terminal with transparency.
func TestPromptBoxPaintsNoBackground(t *testing.T) {
	pinTTLs(t)

	ws, _ := detailsMockWorkspace(t)
	m := newBusyUIWithWorkspace(ws)
	m.session = &session.Session{ID: "s1", Title: "a session"}
	m.agentReady = true
	m.agentActiveKnown = true
	m.agentActiveSession = m.currentSessionID()
	m.agentActive = workspace.ActiveAgent{
		AgentID:    "coder",
		AgentName:  "coder",
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{Name: "claude-sonnet-4-5"}},
	}
	m.width = 60
	m.textarea.SetWidth(60 - editorBoxBorders)

	const w, h = 60, 6
	buf := uv.NewScreenBuffer(w, h)
	m.drawPromptBox(&buf, image.Rect(0, 0, w, h))

	for y := range h {
		for x := range w {
			cell := buf.CellAt(x, y)
			if cell == nil {
				continue
			}
			require.Nil(t, cell.Style.Bg,
				"cell (%d,%d) %q paints a background of its own", x, y, cell.Content)
		}
	}
}
