package dialog

import (
	"context"
	"fmt"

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
	store     OAuthTokenStore
	tryImport bool
}

var _ OAuthProvider = (*OAuthCopilot)(nil)

func (m *OAuthCopilot) name() string {
	return "GitHub Copilot"
}

func (m *OAuthCopilot) initiateAuth(ctx context.Context) tea.Msg {
	if m.tryImport {
		imported, err := m.store.ImportCopilot(ctx)
		if err != nil {
			return ActionOAuthErrored{Error: err}
		}
		if imported {
			return copilotImportedMsg{}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := m.store.EnsureOAuthProtection(); err != nil {
		return ActionOAuthErrored{Error: err}
	}
	if ctx.Err() != nil {
		return nil
	}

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

func (m *OAuthCopilot) poll(ctx context.Context, code ActionInitiateOAuth) tea.Msg {
	dc := &copilot.DeviceCode{DeviceCode: code.DeviceCode, ExpiresIn: code.ExpiresIn, Interval: code.Interval}
	token, err := copilot.PollForToken(ctx, dc, m.store.EnsureOAuthProtection)
	if err != nil {
		return ActionOAuthErrored{Error: err}
	}
	return ActionCompleteOAuth{Token: token}
}
