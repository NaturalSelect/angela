package dialog

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"

	"github.com/NaturalSelect/angela/internal/oauth/copilot"
	"github.com/NaturalSelect/angela/internal/ui/common"
)

func NewOAuthCopilot(
	com *common.Common,
	store OAuthTokenStore,
	isOnboarding bool,
	provider catwalk.Provider,
	onSuccess Action,
) (*OAuth, tea.Cmd) {
	pick, selecting := onSuccess.(ActionSelectModel)
	return newOAuth(com, store, isOnboarding, provider, onSuccess, &OAuthCopilot{
		store:     store,
		tryImport: selecting && pick.Model.Provider != "" && !pick.ReAuthenticate,
	})
}

type copilotImportedMsg struct{}

type OAuthCopilot struct {
	store      OAuthTokenStore
	tryImport  bool
	cancelFunc context.CancelFunc
}

var _ OAuthProvider = (*OAuthCopilot)(nil)

func (m *OAuthCopilot) name() string {
	return "GitHub Copilot"
}

func (m *OAuthCopilot) initiateAuth() tea.Msg {
	if m.tryImport {
		imported, err := m.store.ImportCopilot()
		if err != nil {
			return ActionOAuthErrored{Error: err}
		}
		if imported {
			return copilotImportedMsg{}
		}
	}
	if err := m.store.EnsureOAuthProtection(); err != nil {
		return ActionOAuthErrored{Error: err}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	deviceCode, err := copilot.RequestDeviceCode(ctx)
	if err != nil {
		return ActionOAuthErrored{Error: fmt.Errorf("failed to initiate device auth: %w", err)}
	}

	return ActionInitiateOAuth{
		DeviceCode:      deviceCode.DeviceCode,
		UserCode:        deviceCode.UserCode,
		VerificationURL: deviceCode.VerificationURI,
		ExpiresIn:       deviceCode.ExpiresIn,
		Interval:        deviceCode.Interval,
	}
}

func (m *OAuthCopilot) startPolling(code ActionInitiateOAuth) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancelFunc = cancel
	dc := &copilot.DeviceCode{DeviceCode: code.DeviceCode, ExpiresIn: code.ExpiresIn, Interval: code.Interval}
	ensureProtection := m.store.EnsureOAuthProtection
	return func() tea.Msg {
		defer cancel()
		token, err := copilot.PollForToken(ctx, dc, ensureProtection)
		if err != nil {
			if ctx.Err() != nil {
				return nil // cancelled, don't report error.
			}
			return ActionOAuthErrored{Error: err}
		}

		return ActionCompleteOAuth{Token: token}
	}
}

func (m *OAuthCopilot) stopPolling() tea.Msg {
	if m.cancelFunc != nil {
		m.cancelFunc()
	}
	return nil
}
