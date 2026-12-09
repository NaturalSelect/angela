package model

import (
	"image"
	"strings"
	"testing"

	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/completions"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

// drawableUI builds a UI that can render a full frame. newBusyUI leaves the
// status bar without a keymap because its tests never draw one.
func drawableUI(t *testing.T, w, h int) *UI {
	t.Helper()
	ws, _ := detailsMockWorkspace(t)
	m := newBusyUIWithWorkspace(ws)
	m.status = NewStatus(m.com, m)
	m.width, m.height = w, h
	m.session = &session.Session{ID: "s1", Title: "a fairly long session title here"}
	return m
}

// drawFrame renders a full frame in the given state and returns its lines.
func drawFrame(m *UI, state uiState) []string {
	m.state = state
	m.updateLayoutAndSize()
	scr := uv.NewScreenBuffer(m.width, m.height)
	m.Draw(scr, scr.Bounds())
	return strings.Split(scr.Render(), "\n")
}

// The header band is one row in every state: it is an instrument bar, not a
// brand banner. The letterform wall belongs to the landing body, where it can
// be composed with the menu and dropped on a short terminal.
func TestHeaderFitsItsBand(t *testing.T) {
	pinTTLs(t)

	for _, tc := range []struct {
		name  string
		state uiState
	}{
		{"chat", uiChat},
		{"landing", uiLanding},
		{"initialize", uiInitialize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := drawableUI(t, 140, 40)
			m.state = tc.state
			m.updateLayoutAndSize()

			band := m.layout.header
			require.Equal(t, headerHeight, band.Dy())

			scr := uv.NewScreenBuffer(m.width, m.height)
			m.drawHeader(scr, band)
			lines := strings.Split(scr.Render(), "\n")

			for i, line := range lines {
				inBand := i >= band.Min.Y && i < band.Max.Y
				content := strings.TrimSpace(ansi.Strip(line))
				if !inBand {
					require.Empty(t, content,
						"header wrote outside its band on row %d", i)
				}
			}
			require.NotEmpty(t,
				strings.TrimSpace(ansi.Strip(lines[band.Min.Y])),
				"the header band must not be blank")

			require.Contains(t, ansi.Strip(lines[band.Min.Y]), "A N G E L A",
				"the header bar must carry the inline wordmark")
		})
	}
}

// The shadow under the header says "content has scrolled beneath this band", so
// it appears only in a session whose transcript is scrolled away from the top.
func TestHeaderShadowAppearsOnlyOverScrolledContent(t *testing.T) {
	pinTTLs(t)

	hasShadow := func(m *UI, state uiState) bool {
		lines := drawFrame(m, state)
		return strings.Contains(ansi.Strip(lines[m.layout.header.Max.Y]), "▔")
	}

	m := drawableUI(t, 140, 40)
	require.False(t, hasShadow(m, uiLanding), "the landing page has nothing under the header")
	require.False(t, hasShadow(m, uiChat), "an empty session is at its top")

	m.chat.SetMessages(testItems("m", 100)...)
	m.updateLayoutAndSize()
	m.chat.ScrollToTop()
	require.False(t, hasShadow(m, uiChat), "a session at its top has nothing under the header")

	m.chat.ScrollToIndex(50)
	require.False(t, m.chat.AtTop())
	require.True(t, hasShadow(m, uiChat), "scrolling away from the top casts the shadow")

	m.forceCompactMode = true
	require.False(t, hasShadow(m, uiChat),
		"compact mode drops the gap row, so there is no room for a shadow")
}

// The landing page is an entry screen, not a status report: the diagnostics it
// used to print now live behind ctrl+d. What it does owe the user is a way in.
func TestLandingOffersEntryPoints(t *testing.T) {
	pinTTLs(t)

	m := drawableUI(t, 140, 40)
	body := ansi.Strip(strings.Join(drawFrame(m, uiLanding), "\n"))

	for _, entry := range []string{"Resume session", "Commands", "Switch model", "Quit"} {
		require.Contains(t, body, entry,
			"the landing page must offer %q as a way in", entry)
	}
	for _, gone := range []string{"LSP", "MCP", "Skills"} {
		require.NotContains(t, body, gone,
			"%q belongs to the details panel, not the landing page", gone)
	}
}

// Whatever the terminal size, no frame may render a line wider than the
// terminal: one overflowing line corrupts every row below it.
func TestFramesNeverExceedTerminalWidth(t *testing.T) {
	pinTTLs(t)

	for _, size := range []struct{ w, h int }{
		{80, 24}, {120, 30}, {200, 50}, {60, 20},
	} {
		for _, state := range []uiState{uiLanding, uiChat, uiInitialize} {
			m := drawableUI(t, size.w, size.h)

			for i, line := range drawFrame(m, state) {
				require.LessOrEqual(t, ansi.StringWidth(line), size.w,
					"state %d at %dx%d: line %d overflows: %q",
					state, size.w, size.h, i, line)
			}
		}
	}
}

// TestDraw_CompletionsPopupRectIsClampedToScreenWidth pins the popup's
// on-screen rect math: completionsRect is what later mouse-click
// resolution reads back (see key_routing_test.go's mouse-click
// tests), so a popup that would run off the right edge of a narrow
// terminal must be clamped inside it instead of drawn (and clicked)
// out of bounds.
func TestDraw_CompletionsPopupRectIsClampedToScreenWidth(t *testing.T) {
	pinTTLs(t)

	m := drawableUI(t, 40, 20)
	m.state = uiChat
	m.completions.SetItems([]completions.FileCompletionValue{{Path: "main.go"}}, nil)
	m.completionsOpen = true
	m.completionsPositionStart = image.Pt(35, 10)
	m.updateLayoutAndSize()

	scr := uv.NewScreenBuffer(m.width, m.height)
	m.Draw(scr, scr.Bounds())

	require.NotZero(t, m.completionsRect, "an open popup with items must get a stored rect")
	require.LessOrEqual(t, m.completionsRect.Max.X, m.width, "the popup must be clamped inside the screen width")
	require.GreaterOrEqual(t, m.completionsRect.Min.X, 0)
}
