package model

import (
	"context"
	"errors"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
)

func TestIsAuthTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"context canceled", context.Canceled, true},
		{"context deadline exceeded", context.DeadlineExceeded, true},
		{"message wraps context canceled", errors.New("authorization cancelled: context canceled"), true},
		{"message wraps deadline exceeded", errors.New("oauth: context deadline exceeded"), true},
		{"authorization cancelled message", errors.New("authorization cancelled"), true},
		{"unrelated error", errors.New("connection refused"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isAuthTimeout(tc.err))
		})
	}
}

func TestAuthenticateMCP_Success(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	attempt := &dialog.ActionMCPAuthStarted{Ctx: t.Context(), Server: mcp.PendingAuthServer{Name: "docs", Generation: 3}}
	ws.EXPECT().MCPAuthenticate(gomock.Any(), attempt.Server).Return(nil)

	msg := m.authenticateMCP(attempt)()

	require.Equal(t, dialog.ActionMCPAuthComplete{Attempt: attempt}, msg)
}

func TestAuthenticateMCP_TimeoutErrorIsRewrapped(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	attempt := &dialog.ActionMCPAuthStarted{Ctx: t.Context(), Server: mcp.PendingAuthServer{Name: "docs", Generation: 3}}
	ws.EXPECT().MCPAuthenticate(gomock.Any(), attempt.Server).Return(context.Canceled)

	msg := m.authenticateMCP(attempt)()

	errored, ok := msg.(dialog.ActionMCPAuthErrored)
	require.True(t, ok)
	require.Same(t, attempt, errored.Attempt)
	require.EqualError(t, errored.Error, "authentication timed out")
}

func TestAuthenticateMCP_OtherErrorPassesThrough(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	wantErr := errors.New("boom")
	attempt := &dialog.ActionMCPAuthStarted{Ctx: t.Context(), Server: mcp.PendingAuthServer{Name: "docs", Generation: 3}}
	ws.EXPECT().MCPAuthenticate(gomock.Any(), attempt.Server).Return(wantErr)

	msg := m.authenticateMCP(attempt)()

	require.Equal(t, dialog.ActionMCPAuthErrored{Attempt: attempt, Error: wantErr}, msg)
}

func authDialogText(auth *dialog.MCPAuth) string {
	scr := uv.NewScreenBuffer(70, 20)
	auth.Draw(scr, uv.Rect(0, 0, 70, 20))
	return ansi.Strip(scr.Render())
}

func TestMCPAuthResultBehindQuit(t *testing.T) {
	pinTTLs(t)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"success", nil, "Authentication successful!"},
		{"error", errors.New("login rejected"), "login rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, ws := newMockBusyUI(t)
			warmCaches(m, false)
			server := mcp.PendingAuthServer{Name: "docs", Generation: 7}
			auth, _ := dialog.NewMCPAuth(m.com, []mcp.PendingAuthServer{server}, nil)
			m.dialog.OpenDialog(auth)
			attempt := submitMCPAuth(t, auth)
			_, cmd := m.Update(attempt)
			ws.EXPECT().MCPAuthenticate(attempt.Ctx, server).Return(tc.err)
			quit := dialog.NewQuit(m.com)
			m.dialog.OpenDialog(quit)
			m.Update(cmd())
			require.Same(t, quit, m.dialog.DialogLast())
			require.Contains(t, authDialogText(auth), "Waiting for authorization")
			m.Update(keyMsg("esc"))
			require.Same(t, auth, m.dialog.DialogLast())
			require.Contains(t, authDialogText(auth), tc.want)
			require.Nil(t, m.dialog.TakePending())
		})
	}
}

func TestMCPAuthDiscardDismissedAndSupersededResults(t *testing.T) {
	t.Parallel()
	m, _ := newMockBusyUI(t)
	pending := []mcp.PendingAuthServer{{Name: "docs", Generation: 7}, {Name: "search", Generation: 8}}
	open := func() (*dialog.MCPAuth, *dialog.ActionMCPAuthStarted) {
		auth, _ := dialog.NewMCPAuth(m.com, pending, nil)
		m.dialog.OpenDialog(auth)
		return auth, submitMCPAuth(t, auth)
	}
	_, old := open()
	m.dialog.OpenDialog(dialog.NewQuit(m.com))
	m.Update(dialog.ActionMCPAuthComplete{Attempt: old})
	m.dialog.CloseDialog(dialog.MCPAuthID)
	require.ErrorIs(t, old.Ctx.Err(), context.Canceled)
	require.Nil(t, m.authenticateMCP(old)())
	m.dialog.CloseFrontDialog()
	auth, replacement := open()
	m.Update(dialog.ActionMCPAuthComplete{Attempt: old})
	m.Update(dialog.ActionMCPAuthErrored{Attempt: old, Error: errors.New("stale error")})
	require.Contains(t, authDialogText(auth), "Waiting for authorization")
	require.NoError(t, replacement.Ctx.Err())
	m.Update(dialog.ActionMCPAuthComplete{Attempt: replacement})
	m.Update(keyMsg("enter"))
	second := submitMCPAuth(t, auth)
	m.Update(dialog.ActionMCPAuthErrored{Attempt: replacement, Error: errors.New("late error")})
	m.Update(dialog.ActionMCPAuthComplete{Attempt: replacement})
	require.Contains(t, authDialogText(auth), "Waiting for authorization")
	require.NoError(t, second.Ctx.Err())
	m.Update(dialog.ActionMCPAuthErrored{Attempt: second, Error: errors.New("search failed")})
	require.Contains(t, authDialogText(auth), "search failed")
}

func TestOpenMCPAuthDialog_NoPendingIsNoOp(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	ws.EXPECT().MCPPendingAuth().Return(nil)

	cmd := m.openMCPAuthDialog()

	require.Nil(t, cmd)
	require.False(t, m.dialog.ContainsDialog(dialog.MCPAuthID))
}

func TestOpenMCPAuthDialog_OpensThenBringsToFront(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	pending := []mcp.PendingAuthServer{{Name: "docs", URL: "https://example.com"}}
	ws.EXPECT().MCPPendingAuth().Return(pending).Times(2)

	cmd := m.openMCPAuthDialog()
	require.NotNil(t, cmd)
	require.True(t, m.dialog.ContainsDialog(dialog.MCPAuthID))

	// A second call finds the dialog already open and brings it to front
	// instead of stacking a duplicate.
	cmd = m.openMCPAuthDialog()
	require.Nil(t, cmd)
}

func TestCheckPendingMCPAuth_ReturnsCurrentStates(t *testing.T) {
	t.Parallel()

	m, ws := newMockBusyUI(t)
	states := map[string]mcp.ClientInfo{"docs": {Name: "docs", State: mcp.StateConnected}}
	ws.EXPECT().MCPGetStates().Return(states)

	msg := m.checkPendingMCPAuth()()

	changed, ok := msg.(mcpStateChangedMsg)
	require.True(t, ok)
	require.Equal(t, states, changed.states)
}
