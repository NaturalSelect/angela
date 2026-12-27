package dialog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/pkg/browser"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

type OAuthProvider interface {
	name() string
	initiateAuth(ctx context.Context) tea.Msg
	poll(ctx context.Context, code ActionInitiateOAuth) tea.Msg
}

// OAuthState represents the current state of the device flow.
type OAuthState int

const (
	OAuthStateInitializing OAuthState = iota
	OAuthStateDisplay
	OAuthStateSuccess
	OAuthStateSaving
	OAuthStateDiscoveryError
	OAuthStateError
)

const OAuthID = "oauth"

// OAuthTokenStore saves a provider's OAuth credential.
type OAuthTokenStore interface {
	EnsureOAuthProtection() error
	ImportCopilot(ctx context.Context) (bool, error)
	SetProviderAPIKey(scope config.Scope, providerID string, apiKey any) error
}

// NOTE: A reopened dialog has the same ID but a different attempt.
type OAuthResult struct {
	Attempt *OAuth
	Msg     tea.Msg
}

type OAuth struct {
	ctx          context.Context
	cancel       context.CancelFunc
	com          *common.Common
	store        OAuthTokenStore
	isOnboarding bool

	provider      catwalk.Provider
	onSuccess     Action
	oAuthProvider OAuthProvider

	retryDiscovery func(context.Context) error
	State          OAuthState

	spinner spinner.Model
	help    help.Model
	keyMap  struct {
		Copy    key.Binding
		CopyURL key.Binding
		Submit  key.Binding
		Close   key.Binding
	}

	frame           *Frame
	metrics         FrameMetrics
	userCode        string
	verificationURL string
}

var _ Dialog = (*OAuth)(nil)

// newOAuth creates a new device flow component.
func newOAuth(
	com *common.Common,
	store OAuthTokenStore,
	isOnboarding bool,
	provider catwalk.Provider,
	onSuccess Action,
	oAuthProvider OAuthProvider,
) (*OAuth, tea.Cmd) {
	t := com.Styles

	m := OAuth{}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.com = com
	m.store = store
	m.isOnboarding = isOnboarding
	m.provider = provider
	m.onSuccess = onSuccess
	m.oAuthProvider = oAuthProvider
	m.frame = NewFrame(t, FrameSpec{
		MaxWidth: 60,
		Title:    fmt.Sprintf("Let’s authenticate with %s", oAuthProvider.name()),
	})
	m.State = OAuthStateInitializing

	m.spinner = spinner.New(
		spinner.WithSpinner(spinner.Dot),
		spinner.WithStyle(t.Dialog.OAuth.Spinner),
	)

	m.help = help.New()
	m.help.Styles = t.DialogHelpStyles()

	m.keyMap.Copy = key.NewBinding(
		key.WithKeys("c"),
		key.WithHelp("c", "copy code"),
	)
	m.keyMap.CopyURL = key.NewBinding(
		key.WithKeys("u"),
		key.WithHelp("u", "copy url"),
	)
	m.keyMap.Submit = key.NewBinding(
		key.WithKeys("enter", "ctrl+y"),
		key.WithHelp("enter", "copy & open"),
	)
	m.keyMap.Close = CloseKey

	return &m, tea.Batch(m.spinner.Tick, m.command(oAuthProvider.initiateAuth))
}

func (m *OAuth) onDismiss() {
	m.cancel()
}

// NOTE: A queued save can start after the dialog has already closed.
func (m *OAuth) command(run func(context.Context) tea.Msg) tea.Cmd {
	ctx := m.ctx
	return func() tea.Msg {
		if ctx.Err() != nil {
			return nil
		}
		msg := run(ctx)
		if ctx.Err() != nil || msg == nil {
			return nil
		}
		return OAuthResult{Attempt: m, Msg: msg}
	}
}

// ID implements Dialog.
func (m *OAuth) ID() string {
	return OAuthID
}

// HandleMsg handles messages and state transitions.
func (m *OAuth) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case spinner.TickMsg:
		switch m.State {
		case OAuthStateInitializing, OAuthStateDisplay, OAuthStateSaving:
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			if cmd != nil {
				return ActionCmd{cmd}
			}
		}

	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, m.keyMap.Copy):
			cmd := m.copyCode()
			return ActionCmd{cmd}

		case key.Matches(msg, m.keyMap.CopyURL):
			cmd := m.copyURL()
			return ActionCmd{cmd}

		case key.Matches(msg, m.keyMap.Submit):
			switch m.State {
			case OAuthStateSuccess:
				return m.onSuccess

			case OAuthStateSaving:
				// Save in progress; ignore submits until it finishes.
				return nil

			case OAuthStateDiscoveryError:
				m.State = OAuthStateSaving
				return ActionCmd{tea.Batch(m.spinner.Tick, m.retryDiscoveryCmd())}

			default:
				cmd := m.copyCodeAndOpenURL()
				return ActionCmd{cmd}
			}

		case key.Matches(msg, m.keyMap.Close):
			switch m.State {
			case OAuthStateSuccess:
				return m.onSuccess

			case OAuthStateSaving:
				// Save in progress; ignore submits until it finishes.
				return nil

			default:
				m.cancel()
				return ActionClose{}
			}
		}

	case OAuthResult:
		if msg.Attempt == m && m.ctx.Err() == nil {
			return m.handleResult(msg.Msg)
		}
	}
	return nil
}

func (m *OAuth) handleResult(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case ActionInitiateOAuth:
		if m.State != OAuthStateInitializing {
			return nil
		}
		m.userCode = msg.UserCode
		m.verificationURL = msg.VerificationURL
		m.State = OAuthStateDisplay
		provider := m.oAuthProvider
		return ActionCmd{m.command(func(ctx context.Context) tea.Msg {
			return provider.poll(ctx, msg)
		})}

	case copilotImportedMsg:
		if m.State != OAuthStateInitializing {
			return nil
		}
		m.cancel()
		return m.onSuccess

	case ActionCompleteOAuth:
		if m.State != OAuthStateDisplay {
			return nil
		}
		// NOTE: Wait for persistence before reporting a successful login.
		m.State = OAuthStateSaving
		return ActionCmd{m.saveCredential(msg.Token)}

	case ActionOAuthErrored:
		if m.State != OAuthStateInitializing && m.State != OAuthStateDisplay {
			return nil
		}
		return m.authError(msg.Error)

	case oauthSaveDoneMsg:
		if m.State != OAuthStateSaving {
			return nil
		}
		m.cancel()
		m.State = OAuthStateSuccess
		return nil

	case oauthSaveErrMsg:
		if m.State != OAuthStateSaving {
			return nil
		}
		return m.authError(msg.err)
	}
	return nil
}

// NOTE: Both import and device login may save a grant before discovery
// fails. Keep the attempt alive to retry only the unfinished step.
func (m *OAuth) authError(err error) Action {
	if discovery, ok := errors.AsType[*config.CopilotDiscoveryError](err); ok {
		m.retryDiscovery = discovery.Retry
		m.State = OAuthStateDiscoveryError
		return nil
	}
	m.cancel()
	m.State = OAuthStateError
	return ActionCmd{util.ReportError(err)}
}

func (m *OAuth) retryDiscoveryCmd() tea.Cmd {
	retry := m.retryDiscovery
	return m.command(func(ctx context.Context) tea.Msg {
		if err := retry(ctx); err != nil {
			return oauthSaveErrMsg{err: err}
		}
		return oauthSaveDoneMsg{}
	})
}

// NOTE: The background save has persisted and published the credential.
type oauthSaveDoneMsg struct{}

// NOTE: Either persistence or subsequent model discovery failed.
type oauthSaveErrMsg struct {
	err error
}

// View renders the device flow dialog.
func (m *OAuth) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := m.com.Styles
	m.metrics = m.frame.Measure(area)
	if m.isOnboarding {
		view := m.dialogContent()
		DrawOnboarding(scr, area, view)
	} else {
		view := t.Dialog.View.Width(m.metrics.Width).Render(m.dialogContent())
		DrawCenter(scr, area, view)
	}
	return nil
}

func (m *OAuth) dialogContent() string {
	switch m.State {
	case OAuthStateInitializing, OAuthStateSaving:
		return m.innerDialogContent()

	default:
		elements := []string{
			m.headerContent(),
			m.innerDialogContent(),
			m.frame.RenderHelp(&m.help, m, m.metrics.ContentWidth),
		}
		return strings.Join(elements, "\n")
	}
}

func (m *OAuth) headerContent() string {
	var (
		t            = m.com.Styles
		titleStyle   = t.Dialog.Title
		textStyle    = t.Dialog.PrimaryText
		dialogStyle  = t.Dialog.View.Width(m.metrics.Width)
		headerOffset = titleStyle.GetHorizontalFrameSize() + dialogStyle.GetHorizontalFrameSize()
		dialogTitle  = m.frame.Spec().Title
	)
	if m.isOnboarding {
		return textStyle.Render(dialogTitle)
	}
	return common.DialogTitle(t, titleStyle.Render(dialogTitle), m.metrics.Width-headerOffset, t.Dialog.TitleGradFromColor, t.Dialog.TitleGradToColor)
}

func (m *OAuth) innerDialogContent() string {
	var (
		t                = m.com.Styles
		instructionStyle = t.Dialog.OAuth.Instructions
		enterKeyStyle    = t.Dialog.OAuth.Enter
		successStyle     = t.Dialog.OAuth.Success
		linkStyle        = t.Dialog.OAuth.Link
		errorStyle       = t.Dialog.OAuth.ErrorText
		statusTextStyle  = t.Dialog.OAuth.StatusText
	)

	// innerWidth is the dialog's content area: total width minus the
	// View frame (border). Every block sizes to this so nothing gets
	// re-wrapped when the dialog frame renders it.
	innerWidth := m.metrics.ContentWidth

	switch m.State {
	case OAuthStateInitializing:
		return lipgloss.NewStyle().
			Width(innerWidth).
			Align(lipgloss.Center).
			Render(
				successStyle.Render(m.spinner.View()) +
					statusTextStyle.Render("Initializing..."),
			)

	case OAuthStateDisplay:
		// Render each text segment with its own style. Wrapping the
		// whole concatenation in a single style would lose the text
		// color after enterKeyStyle's reset code.
		instructionText := instructionStyle.Render("Press ") +
			enterKeyStyle.Render("enter") +
			instructionStyle.Render(" to copy the code below and open the browser.")
		instructions := lipgloss.NewStyle().
			Width(innerWidth).
			Padding(0, 1).
			Render(instructionText)

		codeBox := lipgloss.NewStyle().
			Width(innerWidth).
			Height(7).
			Align(lipgloss.Center, lipgloss.Center).
			Background(t.Dialog.OAuth.UserCodeBg).
			Render(
				t.Dialog.OAuth.UserCode.Render(m.userCode),
			)

		link := linkStyle.Hyperlink(m.verificationURL, "id=oauth-verify").Render(m.verificationURL)
		url := statusTextStyle.
			Width(innerWidth).
			Padding(0, 1).
			Render("Browser not opening? Pay a visit to:\n" + link)

		waiting := statusTextStyle.
			Width(innerWidth).
			Padding(0, 1).
			Render(
				successStyle.Render(m.spinner.View()) + statusTextStyle.Render("Verifying..."),
			)

		return lipgloss.JoinVertical(
			lipgloss.Left,
			"",
			instructions,
			"",
			codeBox,
			"",
			url,
			"",
			waiting,
			"",
		)

	case OAuthStateSuccess:
		return successStyle.
			Width(innerWidth).
			Padding(1).
			Render("Authentication successful!")

	case OAuthStateSaving:
		status := " Saving credentials..."
		if m.retryDiscovery != nil {
			status = " Discovering models..."
		}
		return lipgloss.NewStyle().
			Width(innerWidth).
			Align(lipgloss.Center).
			Render(
				successStyle.Render(m.spinner.View()) +
					statusTextStyle.Render(status),
			)

	case OAuthStateDiscoveryError:
		return errorStyle.Width(innerWidth).Padding(1).
			Render("Credentials saved, but Copilot model discovery failed.")

	case OAuthStateError:
		return errorStyle.
			Width(innerWidth).
			Padding(1).
			Render("Authentication failed.")

	default:
		return ""
	}
}

// FullHelp returns the full help view.
func (m *OAuth) FullHelp() [][]key.Binding {
	return [][]key.Binding{m.ShortHelp()}
}

// ShortHelp returns the full help view.
func (m *OAuth) ShortHelp() []key.Binding {
	switch m.State {
	case OAuthStateError:
		return []key.Binding{m.keyMap.Close}

	case OAuthStateDiscoveryError:
		retry := m.keyMap.Submit
		retry.SetHelp("enter", "retry discovery")
		return []key.Binding{retry, m.keyMap.Close}

	case OAuthStateSuccess:
		return []key.Binding{
			key.NewBinding(
				key.WithKeys("enter", "ctrl+y", "esc"),
				key.WithHelp("enter", "finish"),
			),
		}

	case OAuthStateSaving:
		// No actionable keys while the save completes.
		return nil

	default:
		return []key.Binding{
			m.keyMap.Copy,
			m.keyMap.CopyURL,
			m.keyMap.Submit,
			m.keyMap.Close,
		}
	}
}

func (m *OAuth) copyCode() tea.Cmd {
	if m.State != OAuthStateDisplay {
		return nil
	}
	return common.CopyToClipboard(m.userCode, "Code copied to clipboard")
}

func (m *OAuth) copyURL() tea.Cmd {
	if m.State != OAuthStateDisplay {
		return nil
	}
	return common.CopyToClipboard(m.verificationURL, "URL copied to clipboard")
}

func (m *OAuth) copyCodeAndOpenURL() tea.Cmd {
	if m.State != OAuthStateDisplay {
		return nil
	}
	verificationURL := m.verificationURL
	return common.CopyToClipboardWithCallback(
		m.userCode,
		"Code copied and URL opened",
		m.command(func(context.Context) tea.Msg {
			if err := browser.OpenURL(verificationURL); err != nil {
				return ActionOAuthErrored{fmt.Errorf("failed to open browser: %w", err)}
			}
			return nil
		}),
	)
}

func (m *OAuth) saveCredential(token *oauth.Token) tea.Cmd {
	store, provider := m.store, m.provider
	return m.command(func(context.Context) tea.Msg {
		if err := store.SetProviderAPIKey(config.ScopeGlobal, string(provider.ID), token); err != nil {
			if !errors.Is(err, config.ErrCopilotDiscovery) {
				err = fmt.Errorf("failed to save OAuth credential: %w", err)
			}
			return oauthSaveErrMsg{err: err}
		}
		return oauthSaveDoneMsg{}
	})
}
