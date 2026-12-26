package dialog

import (
	"context"
	"errors"
	"net/http"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

type copilotStore struct {
	importToken func(context.Context) (bool, error)
	guards      int
	writes      int
}

func (s *copilotStore) ImportCopilot(ctx context.Context) (bool, error) {
	return s.importToken(ctx)
}

func (s *copilotStore) EnsureOAuthProtection() error {
	s.guards++
	return nil
}

func (s *copilotStore) SetProviderAPIKey(config.Scope, string, any) error {
	s.writes++
	return nil
}

func newCopilotAttempt(store *copilotStore) (*OAuth, tea.Cmd) {
	theme := styles.CharmtonePantera()
	provider := catwalk.Provider{ID: catwalk.InferenceProviderCopilot}
	pick := ActionSelectModel{Provider: provider, Model: config.SelectedModel{Provider: string(provider.ID), Model: "model"}}
	dlg, cmd := NewOAuthCopilot(&common.Common{Styles: &theme}, store, false, provider, pick)
	return dlg, cmd().(tea.BatchMsg)[1]
}

func TestOAuthDismissImport(t *testing.T) {
	t.Parallel()
	store := &copilotStore{}
	dlg, initiate := newCopilotAttempt(store)
	esc := tea.KeyPressMsg{Code: tea.KeyEsc}
	require.Equal(t, ActionClose{}, dlg.HandleMsg(esc))
	require.Nil(t, initiate(), "a queued command must not start after dismissal")

	dlg, initiate = newCopilotAttempt(store)
	store.importToken = func(ctx context.Context) (bool, error) {
		require.NoError(t, ctx.Err())
		require.Equal(t, ActionClose{}, dlg.HandleMsg(esc))
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		return false, nil
	}
	require.Nil(t, initiate())
	require.Zero(t, store.guards, "dismissal must not start device login")
}

type deviceTransport func(*http.Request) (*http.Response, error)

func (f deviceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOAuthDismissDeviceRequest(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	store := &copilotStore{importToken: func(context.Context) (bool, error) { return false, nil }}
	dlg, initiate := newCopilotAttempt(store)
	overlay := NewOverlay(dlg)
	called := false
	http.DefaultTransport = deviceTransport(func(req *http.Request) (*http.Response, error) {
		called = true
		require.Equal(t, "/login/device/code", req.URL.Path)
		require.NoError(t, req.Context().Err())
		overlay.CloseDialog(OAuthID)
		require.ErrorIs(t, req.Context().Err(), context.Canceled)
		return nil, req.Context().Err()
	})
	require.Nil(t, initiate())
	require.True(t, called)
	require.Equal(t, 1, store.guards)
}

func TestOAuthReopenIgnoresLateResults(t *testing.T) {
	t.Parallel()
	store := &copilotStore{importToken: func(context.Context) (bool, error) { return true, nil }}
	old, initiate := newCopilotAttempt(store)
	overlay := NewOverlay(old)
	imported := initiate()
	require.IsType(t, copilotImportedMsg{}, imported.(OAuthResult).Msg)
	require.Equal(t, ActionClose{}, overlay.Update(tea.KeyPressMsg{Code: tea.KeyEsc}))
	require.Nil(t, overlay.Update(imported))
	overlay.CloseFrontDialog()

	current, _ := newCopilotAttempt(store)
	overlay.OpenDialog(current)
	failed := ActionOAuthErrored{Error: errors.New("previous attempt failed")}
	complete := ActionCompleteOAuth{Token: &oauth.Token{AccessToken: "current"}}
	stale := []tea.Msg{
		imported,
		OAuthResult{old, ActionInitiateOAuth{UserCode: "old code"}},
		OAuthResult{old, failed},
		OAuthResult{old, ActionCompleteOAuth{Token: &oauth.Token{AccessToken: "old"}}},
		OAuthResult{old, oauthSaveErrMsg{err: failed.Error}},
		OAuthResult{old, oauthSaveDoneMsg{}},
	}
	checkStale := func(state OAuthState) {
		t.Helper()
		for _, msg := range stale {
			require.Nil(t, overlay.Update(msg))
			require.Equal(t, state, current.State)
		}
	}
	checkStale(OAuthStateInitializing)
	require.Nil(t, overlay.Update(OAuthResult{current, complete}), "cannot finish before receiving the device code")
	device := OAuthResult{current, ActionInitiateOAuth{UserCode: "current code"}}
	poll := overlay.Update(device).(ActionCmd)
	checkStale(OAuthStateDisplay)
	require.Equal(t, "current code", current.userCode)
	require.Nil(t, overlay.Update(device), "a duplicate device result must not start another poll")
	save := overlay.Update(OAuthResult{current, complete}).(ActionCmd)
	checkStale(OAuthStateSaving)
	require.Nil(t, overlay.Update(OAuthResult{current, failed}))
	require.Nil(t, overlay.Update(OAuthResult{current, complete}))
	require.Equal(t, OAuthStateSaving, current.State)
	require.Nil(t, overlay.Update(save.Cmd()))
	checkStale(OAuthStateSuccess)
	require.Equal(t, 1, store.writes)
	require.Nil(t, poll.Cmd(), "queued polling must stop after success")
}

func TestOAuthDismissBeforeSave(t *testing.T) {
	t.Parallel()
	store := &copilotStore{}
	dlg, _ := newCopilotAttempt(store)
	overlay := NewOverlay(dlg)
	overlay.Update(OAuthResult{dlg, ActionInitiateOAuth{}})
	save := overlay.Update(OAuthResult{dlg, ActionCompleteOAuth{Token: &oauth.Token{AccessToken: "late"}}}).(ActionCmd)
	overlay.CloseFrontDialog()
	require.Nil(t, save.Cmd())
	require.Zero(t, store.writes)
}
