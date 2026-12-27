package dialog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/exp/charmtone"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

type APIKeyInputState int

const (
	APIKeyInputStateInitial APIKeyInputState = iota
	APIKeyInputStateVerifying
	APIKeyInputStateVerified
	APIKeyInputStateSaving
	APIKeyInputStateError
)

// APIKeyInputID is the identifier for the model selection dialog.
const APIKeyInputID = "api_key_input"

// Field indices into APIKeyInput.inputs.
const (
	apiKeyFieldKey = iota
	apiKeyFieldBaseURL
	apiKeyFieldCount
)

var apiKeyFieldLabels = [apiKeyFieldCount]string{
	apiKeyFieldKey:     "API Key",
	apiKeyFieldBaseURL: "Base URL",
}

type credentialStore interface {
	Resolver() config.VariableResolver
	ReloadFromDisk(context.Context) error
}

var errRefreshProviderSettings = errors.New("could not refresh provider settings")

// NOTE: Rejected candidates never publish, so retry needs a disk reload.
func refreshAfterRejection(store credentialStore, err error) error {
	if errors.Is(err, config.ErrProviderVerificationRequired) {
		if reloadErr := store.ReloadFromDisk(context.Background()); reloadErr != nil {
			return fmt.Errorf("%w; %w: %w", err, errRefreshProviderSettings, reloadErr)
		}
	}
	return err
}

type credentialRefreshedMsg struct{ err error }

func retryCredentialRefresh(owner Dialog, store credentialStore) Action {
	return ActionCmd{credentialCommand(owner, func() tea.Msg {
		return credentialRefreshedMsg{store.ReloadFromDisk(context.Background())}
	})}
}

// APIKeyStore resolves provider variables and saves API keys and endpoints.
type APIKeyStore interface {
	credentialStore
	SetProviderAPIKey(scope config.Scope, providerID string, apiKey any) error
}

// APIKeyInput represents a model selection dialog.
type APIKeyInput struct {
	com          *common.Common
	store        APIKeyStore
	isOnboarding bool

	provider     catwalk.Provider
	setup        *config.Config
	probe        *config.APIKeyUpdate
	saveFailed   bool
	needsRefresh bool
	endpointErr  error
	onSuccess    Action

	frame   *Frame
	metrics FrameMetrics
	state   APIKeyInputState

	keyMap struct {
		Submit     key.Binding
		Next       key.Binding
		Previous   key.Binding
		SaveAnyway key.Binding
		Close      key.Binding
	}
	inputs  []textinput.Model
	focused int
	spinner spinner.Model
	help    help.Model
}

var _ Dialog = (*APIKeyInput)(nil)

// NewAPIKeyInput creates a new Models dialog.
func NewAPIKeyInput(
	com *common.Common,
	store APIKeyStore,
	isOnboarding bool,
	provider catwalk.Provider,
	onSuccess Action,
) (*APIKeyInput, tea.Cmd) {
	t := com.Styles

	m := APIKeyInput{}
	m.com = com
	m.store = store
	m.isOnboarding = isOnboarding
	m.provider = provider
	m.setup = com.Config()
	m.onSuccess = onSuccess
	m.frame = NewFrame(t, FrameSpec{MaxWidth: 60})

	m.inputs = make([]textinput.Model, apiKeyFieldCount)
	for i := range m.inputs {
		input := textinput.New()
		input.SetVirtualCursor(false)
		input.SetStyles(t.TextInput)
		input.Prompt = "> "
		m.inputs[i] = input
	}
	m.inputs[apiKeyFieldKey].Placeholder = "Enter your API key..."
	m.inputs[apiKeyFieldKey].EchoMode = textinput.EchoPassword
	m.inputs[apiKeyFieldBaseURL].Placeholder = cmp.Or(provider.APIEndpoint, "Provider default")
	m.inputs[apiKeyFieldBaseURL].SetValue(m.customBaseURL())
	m.inputs[apiKeyFieldKey].Focus()

	m.spinner = spinner.New(
		spinner.WithSpinner(spinner.Dot),
		spinner.WithStyle(t.Dialog.APIKey.Spinner),
	)

	m.help = help.New()
	m.help.Styles = t.DialogHelpStyles()

	m.keyMap.Submit = key.NewBinding(
		key.WithKeys("enter"),
		key.WithHelp("enter", "submit"),
	)
	m.keyMap.Next = key.NewBinding(
		key.WithKeys("down", "tab"),
		key.WithHelp("↓/tab", "next"),
	)
	m.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "shift+tab"),
		key.WithHelp("↑/shift+tab", "previous"),
	)
	m.keyMap.SaveAnyway = key.NewBinding(
		key.WithKeys("ctrl+y"),
		key.WithHelp("ctrl+y", "save anyway"),
	)
	m.keyMap.Close = CloseKey

	return &m, nil
}

// ID implements Dialog.
func (m *APIKeyInput) ID() string {
	return APIKeyInputID
}

// customBaseURL returns the endpoint override already configured for this
// provider, or "" when it still points at the catalog default.
func (m *APIKeyInput) customBaseURL() string {
	cfg := m.setup
	if cfg == nil {
		return ""
	}
	pc := cfg.ProviderSetup(string(m.provider.ID))
	if pc.BaseURL == m.provider.APIEndpoint && !strings.Contains(pc.BaseURL, "$") {
		return ""
	}
	return pc.BaseURL
}

// editing reports whether the user can currently type into the form.
func (m *APIKeyInput) editing() bool {
	return m.state == APIKeyInputStateInitial || m.state == APIKeyInputStateError
}

// focusInput moves focus to a field by index, wrapping at both ends.
func (m *APIKeyInput) focusInput(newIndex int) {
	m.inputs[m.focused].Blur()

	n := len(m.inputs)
	m.focused = ((newIndex % n) + n) % n

	m.inputs[m.focused].Focus()
}

// HandleMsg implements [Dialog].
func (m *APIKeyInput) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case endpointErrorMsg:
		m.endpointErr = msg.err
		m.probe = nil
		m.state = APIKeyInputStateInitial
	case apiKeyProbeMsg:
		m.probe = &msg.update
		m.state = APIKeyInputStateError
		if msg.verified {
			m.state = APIKeyInputStateVerified
		}
	case credentialRefreshedMsg:
		m.needsRefresh = msg.err != nil
		m.resetVerification()
		if msg.err != nil {
			return ActionCmd{util.ReportError(msg.err)}
		}
		if err := m.checkEndpoint(); err != nil {
			return ActionCmd{util.ReportError(err)}
		}
	case apiKeySavedMsg:
		if msg.dialog != m {
			return nil
		}
		if msg.err != nil {
			m.state = msg.previous
			m.saveFailed = true
			m.needsRefresh = errors.Is(msg.err, errRefreshProviderSettings)
			if errors.Is(msg.err, config.ErrProviderVerificationRequired) || m.setup != m.com.Config() {
				m.resetVerification()
			}
			return ActionCmd{util.ReportError(msg.err)}
		}
		return m.onSuccess
	case ActionChangeAPIKeyState:
		if msg.State == APIKeyInputStateVerifying {
			m.state = msg.State
			m.endpointErr = nil
			m.saveFailed = false
			m.probe = nil
			cmd := tea.Batch(m.spinner.Tick, credentialCommand(m, m.verifyAPIKey()))
			return ActionCmd{cmd}
		}
	case spinner.TickMsg:
		switch m.state {
		case APIKeyInputStateVerifying:
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			if cmd != nil {
				return ActionCmd{cmd}
			}
		}
	case tea.KeyPressMsg:
		switch {
		case m.state == APIKeyInputStateVerifying || m.state == APIKeyInputStateSaving:
			return nil
		case key.Matches(msg, m.keyMap.Close):
			if m.state == APIKeyInputStateVerified && !m.saveFailed {
				return m.saveKeyAndContinue()
			}
			return ActionClose{}
		case m.state == APIKeyInputStateError && key.Matches(msg, m.keyMap.SaveAnyway):
			return m.saveKeyAndContinue()
		case key.Matches(msg, m.keyMap.Submit):
			switch m.state {
			case APIKeyInputStateInitial, APIKeyInputStateError:
				if strings.TrimSpace(m.inputs[apiKeyFieldKey].Value()) == "" {
					return ActionCmd{util.ReportError(errors.New("enter an API key"))}
				}
				// NOTE: A local override may have been removed since rejection.
				if m.needsRefresh || m.checkEndpoint() != nil {
					m.state = APIKeyInputStateVerifying
					return retryCredentialRefresh(m, m.store)
				}
				return ActionChangeAPIKeyState{State: APIKeyInputStateVerifying}
			case APIKeyInputStateVerified:
				return m.saveKeyAndContinue()
			}
		case !m.editing():
			return nil
		case key.Matches(msg, m.keyMap.Next):
			m.focusInput(m.focused + 1)
		case key.Matches(msg, m.keyMap.Previous):
			m.focusInput(m.focused - 1)
		default:
			var cmd tea.Cmd
			m.inputs[m.focused], cmd = m.inputs[m.focused].Update(msg)
			if cmd != nil {
				return ActionCmd{cmd}
			}
		}
	case tea.PasteMsg:
		if !m.editing() {
			return nil
		}
		var cmd tea.Cmd
		m.inputs[m.focused], cmd = m.inputs[m.focused].Update(msg)
		if cmd != nil {
			return ActionCmd{cmd}
		}
	}
	return nil
}

// Draw implements [Dialog].
func (m *APIKeyInput) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := m.com.Styles

	m.frame.SetTitle(m.dialogTitle(), "")
	m.metrics = m.frame.Measure(area)
	innerWidth := m.metrics.ContentWidth - 2
	inputWidth := max(0, innerWidth-t.Dialog.InputPrompt.GetHorizontalFrameSize()-1) // (1) cursor padding
	for i := range m.inputs {
		m.inputs[i].SetWidth(inputWidth)
	}

	m.syncInputs()

	textStyle := t.Dialog.SecondaryText
	dialogStyle := t.Dialog.View.Width(m.metrics.Width)
	helpView := m.frame.RenderHelp(&m.help, m, m.metrics.ContentWidth)

	content := strings.Join([]string{
		m.headerView(),
		m.fieldView(apiKeyFieldKey),
		m.fieldView(apiKeyFieldBaseURL),
		textStyle.Render("New global settings go in shared angela.json."),
		textStyle.Render("Private: set api_key in global .angela.json first."),
		"",
		helpView,
	}, "\n")

	cur := m.Cursor()

	if m.isOnboarding {
		view := content
		cur = adjustOnboardingInputCursor(t, cur)
		DrawOnboardingCursor(scr, area, view, cur)
	} else {
		view := dialogStyle.Render(content)
		DrawCenterCursor(scr, area, view, cur)
	}
	return cur
}

func (m *APIKeyInput) headerView() string {
	var (
		t           = m.com.Styles
		titleStyle  = t.Dialog.Title
		textStyle   = t.Dialog.PrimaryText
		dialogStyle = t.Dialog.View.Width(m.metrics.Width)
		title       = m.frame.Spec().Title
	)
	if m.isOnboarding {
		return textStyle.Render(title)
	}
	headerOffset := titleStyle.GetHorizontalFrameSize() + dialogStyle.GetHorizontalFrameSize()
	return common.DialogTitle(t, titleStyle.Render(title), m.metrics.Width-headerOffset, m.com.Styles.Dialog.TitleGradFromColor, m.com.Styles.Dialog.TitleGradToColor)
}

func (m *APIKeyInput) formState() APIKeyInputState {
	if m.state == APIKeyInputStateError && !m.matchesProbe() {
		return APIKeyInputStateInitial
	}
	return m.state
}

func (m *APIKeyInput) dialogTitle() string {
	var (
		t           = m.com.Styles
		textStyle   = t.Dialog.TitleText
		errorStyle  = t.Dialog.TitleError
		accentStyle = t.Dialog.TitleAccent
	)
	switch m.formState() {
	case APIKeyInputStateInitial:
		if m.endpointErr != nil {
			return errorStyle.Render(m.endpointErr.Error())
		}
		return textStyle.Render("Enter your ") + accentStyle.Render(fmt.Sprintf("%s Key", m.provider.Name)) + textStyle.Render(".")
	case APIKeyInputStateVerifying:
		return textStyle.Render("Verifying your ") + accentStyle.Render(fmt.Sprintf("%s Key", m.provider.Name)) + textStyle.Render("...")
	case APIKeyInputStateSaving:
		return textStyle.Render("Saving your ") + accentStyle.Render(m.provider.Name) + textStyle.Render(" key...")
	case APIKeyInputStateVerified:
		return accentStyle.Render(fmt.Sprintf("%s Key", m.provider.Name)) + textStyle.Render(" validated.")
	case APIKeyInputStateError:
		return errorStyle.Render("Could not reach ") + accentStyle.Render(m.provider.Name) + errorStyle.Render(". Try again?")
	}
	return ""
}

// syncInputs applies the dialog state to both fields. Only the API key
// field carries the verification affordance, and nothing holds focus while
// a check is in flight.
func (m *APIKeyInput) syncInputs() {
	t := m.com.Styles

	state := m.formState()
	for i := range m.inputs {
		m.inputs[i].Prompt = "> "
		switch state {
		case APIKeyInputStateInitial:
			m.inputs[i].SetStyles(t.TextInput)
		case APIKeyInputStateVerifying, APIKeyInputStateVerified, APIKeyInputStateSaving:
			ts := t.TextInput
			ts.Blurred.Prompt = ts.Focused.Prompt
			m.inputs[i].SetStyles(ts)
			m.inputs[i].Blur()
		case APIKeyInputStateError:
			ts := t.TextInput
			ts.Focused.Prompt = ts.Focused.Prompt.Foreground(charmtone.Cherry)
			m.inputs[i].SetStyles(ts)
		}
	}

	switch state {
	case APIKeyInputStateVerifying:
		m.inputs[apiKeyFieldKey].Prompt = m.spinner.View()
	case APIKeyInputStateVerified:
		m.inputs[apiKeyFieldKey].Prompt = styles.CheckIcon + " "
	case APIKeyInputStateError:
		m.inputs[apiKeyFieldKey].Prompt = styles.LSPErrorIcon + " "
	}

	if m.editing() {
		m.focusInput(m.focused)
	}
}

func (m *APIKeyInput) fieldView(i int) string {
	t := m.com.Styles

	labelStyle := t.Dialog.Arguments.InputLabelBlurred
	if i == m.focused && m.editing() {
		labelStyle = t.Dialog.Arguments.InputLabelFocused
	}
	// The input carries its left inset as a margin, which does not reach
	// the label above it. Pad the label by the same amount so the two line
	// up with each other and with the rest of the dialog.
	labelStyle = labelStyle.PaddingLeft(t.Dialog.InputPrompt.GetMarginLeft())

	return labelStyle.Render(apiKeyFieldLabels[i]) + "\n" +
		t.Dialog.InputPrompt.Render(m.inputs[i].View()) + "\n"
}

// fieldHeight is the number of lines fieldView emits for one field: the
// label, the input line with the vertical margins InputPrompt frames it
// with, and the blank line separating it from the next field. Cursor steps
// by this per field, so it has to be derived from the style rather than
// guessed — a mismatch parks the cursor on a label.
func (m *APIKeyInput) fieldHeight() int {
	const labelLine, inputLine, separatorLine = 1, 1, 1
	return labelLine + inputLine +
		m.com.Styles.Dialog.InputPrompt.GetVerticalFrameSize() + separatorLine
}

// Cursor returns the cursor position relative to the dialog.
func (m *APIKeyInput) Cursor() *tea.Cursor {
	cur := m.inputs[m.focused].Cursor()
	if cur != nil {
		// textinput.Cursor() offsets X by rune count, not display width;
		// correct for double-width runes (CJK).
		value := []rune(m.inputs[m.focused].Value())
		n := m.inputs[m.focused].Position()
		cur.X += lipgloss.Width(string(value[:n])) - n
	}
	cur = InputCursor(m.com.Styles, cur)
	if cur == nil {
		return nil
	}
	// InputCursor lands on the first line below the title; each field adds
	// its own label line on top of its block.
	cur.Y += m.focused*m.fieldHeight() + 1
	return cur
}

// FullHelp returns the full help view.
func (m *APIKeyInput) FullHelp() [][]key.Binding {
	return [][]key.Binding{m.ShortHelp()}
}

// ShortHelp returns the full help view.
func (m *APIKeyInput) ShortHelp() []key.Binding {
	if m.formState() == APIKeyInputStateError {
		return []key.Binding{
			m.keyMap.Submit,
			m.keyMap.SaveAnyway,
			m.keyMap.Close,
		}
	}
	return []key.Binding{
		m.keyMap.Submit,
		m.keyMap.Next,
		m.keyMap.Close,
	}
}

type endpointErrorMsg struct {
	err error
}

type apiKeyProbeMsg struct {
	update   config.APIKeyUpdate
	verified bool
}

func (m *APIKeyInput) matchesProbe() bool {
	if m.probe == nil || m.probe.Key != m.inputs[apiKeyFieldKey].Value() {
		return false
	}
	url := m.customBaseURL()
	if m.probe.BaseURL != nil {
		url = *m.probe.BaseURL
	}
	return url == strings.TrimSpace(m.inputs[apiKeyFieldBaseURL].Value())
}

func (m *APIKeyInput) submission() func() (config.APIKeyUpdate, error) {
	cfg, provider := cmp.Or(m.setup, &config.Config{}), m.provider
	url := strings.TrimSpace(m.inputs[apiKeyFieldBaseURL].Value())
	update := config.APIKeyUpdate{Key: m.inputs[apiKeyFieldKey].Value()}
	if url != m.customBaseURL() {
		update.BaseURL = &url
	}
	return func() (config.APIKeyUpdate, error) {
		destination, err := cfg.GlobalProviderDestination(provider, url)
		update.Destination = destination
		return update, err
	}
}

func (m *APIKeyInput) verifyAPIKey() tea.Cmd {
	submit, store := m.submission(), m.store
	return func() tea.Msg {
		start := time.Now()
		update, err := submit()
		if err != nil {
			return endpointErrorMsg{err}
		}
		err = update.Destination.TestKey(update.Key, store.Resolver())

		waitForCredentialSpinner(start)

		if errors.Is(err, config.ErrProviderVerificationRequired) {
			return endpointErrorMsg{err}
		}
		return apiKeyProbeMsg{update: update, verified: err == nil}
	}
}

type apiKeySavedMsg struct {
	dialog   *APIKeyInput
	previous APIKeyInputState
	err      error
}

func (m *APIKeyInput) checkEndpoint() error {
	if cfg := m.com.Config(); cfg != nil {
		id := string(m.provider.ID)
		return cfg.ProviderSetup(id).CheckGlobalKey(id)
	}
	return nil
}

func (m *APIKeyInput) resetVerification() {
	m.state = APIKeyInputStateInitial
	m.probe = nil
	m.endpointErr = nil
	url := &m.inputs[apiKeyFieldBaseURL]
	unchanged := strings.TrimSpace(url.Value()) == m.customBaseURL()
	m.setup = m.com.Config()
	if unchanged {
		url.SetValue(m.customBaseURL())
	}
}

func (m *APIKeyInput) saveKeyAndContinue() Action {
	if !m.matchesProbe() {
		return nil
	}
	if err := m.checkEndpoint(); err != nil {
		m.resetVerification()
		return ActionCmd{util.ReportError(err)}
	}
	store, id := m.store, string(m.provider.ID)
	update := *m.probe
	previous := m.state
	m.state = APIKeyInputStateSaving
	return ActionCmd{func() tea.Msg {
		err := store.SetProviderAPIKey(config.ScopeGlobal, id, update)
		return apiKeySavedMsg{dialog: m, previous: previous, err: refreshAfterRejection(store, err)}
	}}
}
