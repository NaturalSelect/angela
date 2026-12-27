package dialog

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/NaturalSelect/angela/internal/ui/util"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/exp/charmtone"
)

// CustomProviderID is the identifier for the custom provider dialog.
const CustomProviderID = "custom_provider"

// CustomProviderState is the stage of the custom-provider form.
type CustomProviderState int

const (
	CustomProviderStateInitial CustomProviderState = iota
	CustomProviderStateVerifying
	CustomProviderStateVerified
	CustomProviderStateSaving
	CustomProviderStateError
)

// Field indices into CustomProvider.inputs.
const (
	customProviderFieldName = iota
	customProviderFieldBaseURL
	customProviderFieldAPIKey
	customProviderFieldModelID
	customProviderFieldCount
)

var customProviderFieldLabels = [customProviderFieldCount]string{
	customProviderFieldName:    "Name",
	customProviderFieldBaseURL: "Base URL",
	customProviderFieldAPIKey:  "API Key (optional)",
	customProviderFieldModelID: "Model ID",
}

// customProviderIDPattern is what a provider name must sanitize down to.
var customProviderIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// customProviderSavedMsg carries the result of a save attempt back into
// HandleMsg. It is not an [Action]: it never leaves the dialog, unlike
// the message types declared in actions.go.
type customProviderSavedMsg struct {
	provider catwalk.Provider
	err      error
}

type customProviderProbeMsg struct {
	connection  providerConnection
	destination config.ProviderDestination
	verified    bool
}

// ProviderConfigStore resolves provider variables and saves provider
// settings.
type ProviderConfigStore interface {
	credentialStore
	CreateCustomProvider(update config.CustomProviderUpdate) (config.ProviderConfig, error)
}

// CustomProvider is the onboarding entry point for a provider absent
// from the catalog: any OpenAI-compatible endpoint the user points it
// at. Saving writes a "providers.<id>" entry with type openai-compat.
type CustomProvider struct {
	com          *common.Common
	store        ProviderConfigStore
	isOnboarding bool

	// catalog is the provider list already fetched by the providers
	// dialog, used only to reject a name that collides with a known
	// provider. Never fetched again here: that can block for as long
	// as a catalog refresh takes, which must not happen on Update.
	catalog []catwalk.Provider

	// needsModel is set once a save attempt could not auto-discover
	// any models from the endpoint. A custom provider with zero models
	// does not survive a config reload, so a manual model id is the
	// only way such an endpoint can be kept.
	needsModel   bool
	needsRefresh bool
	probe        *customProviderProbeMsg

	// message is shown in place of the state-driven title when set:
	// a local validation failure, or the hint that asks for a model id.
	message        string
	messageIsError bool

	frame   *Frame
	metrics FrameMetrics
	state   CustomProviderState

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

var _ Dialog = (*CustomProvider)(nil)

// NewCustomProvider creates a new CustomProvider dialog.
func NewCustomProvider(com *common.Common, store ProviderConfigStore, isOnboarding bool, catalog []catwalk.Provider) (*CustomProvider, tea.Cmd) {
	t := com.Styles

	m := CustomProvider{}
	m.com = com
	m.store = store
	m.isOnboarding = isOnboarding
	m.catalog = catalog
	m.frame = NewFrame(t, FrameSpec{MaxWidth: 60})

	m.inputs = make([]textinput.Model, customProviderFieldCount)
	for i := range m.inputs {
		input := textinput.New()
		input.SetVirtualCursor(false)
		input.SetStyles(t.TextInput)
		input.Prompt = "> "
		m.inputs[i] = input
	}
	m.inputs[customProviderFieldName].Placeholder = "e.g. my-local-server"
	m.inputs[customProviderFieldBaseURL].Placeholder = "https://api.example.com/v1"
	m.inputs[customProviderFieldAPIKey].Placeholder = "Leave blank if none"
	m.inputs[customProviderFieldAPIKey].EchoMode = textinput.EchoPassword
	m.inputs[customProviderFieldModelID].Placeholder = "e.g. llama-3.1-70b"
	m.inputs[customProviderFieldName].Focus()

	m.spinner = spinner.New(
		spinner.WithSpinner(spinner.Dot),
		spinner.WithStyle(t.Dialog.Spinner),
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
func (m *CustomProvider) ID() string {
	return CustomProviderID
}

// providerID is the config key the form writes to: the name field,
// lowercased and slugified so it can never break a config field path.
func (m *CustomProvider) providerID() string {
	id := strings.ToLower(strings.TrimSpace(m.inputs[customProviderFieldName].Value()))
	return strings.ReplaceAll(id, " ", "-")
}

// validate checks the form locally, without touching the network. It
// runs before every state transition that would otherwise start one.
func (m *CustomProvider) validate() error {
	id := m.providerID()
	if id == "" {
		return errors.New("name is required")
	}
	if !customProviderIDPattern.MatchString(id) {
		return errors.New("name must start with a letter or digit, and contain only lowercase letters, digits, - or _")
	}
	if cfg := m.com.Config(); cfg != nil {
		setup := cfg.ProviderSetup(id)
		if setup.Reserved {
			return fmt.Errorf("a provider named %q already exists", id)
		}
		if setup.HasKey && m.connection().key == "" {
			return errors.New("re-enter the stored key or its $ENV_VAR for this URL")
		}
	}
	for _, p := range m.catalog {
		if string(p.ID) == id {
			return fmt.Errorf("%q is already a known provider", id)
		}
	}
	if strings.TrimSpace(m.inputs[customProviderFieldBaseURL].Value()) == "" {
		return errors.New("base URL is required")
	}
	if m.needsModel && strings.TrimSpace(m.inputs[customProviderFieldModelID].Value()) == "" {
		return errors.New("model ID is required")
	}
	return nil
}

// editing reports whether the user can currently type into the form.
func (m *CustomProvider) editing() bool {
	return m.state == CustomProviderStateInitial || m.state == CustomProviderStateError
}

// visibleFieldCount is 3 until the model id field is needed, so tabbing
// through the form never lands on a field that is not drawn.
func (m *CustomProvider) visibleFieldCount() int {
	if m.needsModel {
		return customProviderFieldCount
	}
	return customProviderFieldCount - 1
}

// focusInput moves focus to a field by index, wrapping at both ends.
func (m *CustomProvider) focusInput(newIndex int) {
	m.inputs[m.focused].Blur()

	n := m.visibleFieldCount()
	m.focused = ((newIndex % n) + n) % n

	m.inputs[m.focused].Focus()
}

// HandleMsg implements [Dialog].
func (m *CustomProvider) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case endpointErrorMsg:
		m.state = CustomProviderStateInitial
		m.probe = nil
		m.message, m.messageIsError = msg.err.Error(), true
	case customProviderProbeMsg:
		m.probe = &msg
		m.state = CustomProviderStateError
		if msg.verified {
			m.state = CustomProviderStateVerified
		}
	case ActionChangeCustomProviderState:
		m.state = msg.State
		switch m.state {
		case CustomProviderStateVerifying:
			m.probe = nil
			return ActionCmd{tea.Batch(m.spinner.Tick, credentialCommand(m, m.verifyConnection()))}
		case CustomProviderStateSaving:
			return ActionCmd{tea.Batch(m.spinner.Tick, credentialCommand(m, m.save()))}
		}
	case spinner.TickMsg:
		switch m.state {
		case CustomProviderStateVerifying, CustomProviderStateSaving:
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			if cmd != nil {
				return ActionCmd{cmd}
			}
		}
	case credentialRefreshedMsg:
		m.state = CustomProviderStateInitial
		m.needsRefresh = msg.err != nil
		if msg.err != nil {
			return ActionCmd{util.ReportError(msg.err)}
		}
	case customProviderSavedMsg:
		return m.handleSaved(msg)
	case tea.KeyPressMsg:
		switch {
		case m.state == CustomProviderStateVerifying || m.state == CustomProviderStateSaving:
			// A probe or save is in flight; input is inert until it resolves.
		case key.Matches(msg, m.keyMap.Close):
			return ActionClose{}
		case m.state == CustomProviderStateError && key.Matches(msg, m.keyMap.SaveAnyway):
			return m.submit(CustomProviderStateSaving)
		case key.Matches(msg, m.keyMap.Submit):
			return m.handleSubmit()
		case m.editing() && key.Matches(msg, m.keyMap.Next):
			m.focusInput(m.focused + 1)
		case m.editing() && key.Matches(msg, m.keyMap.Previous):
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

func (m *CustomProvider) handleSubmit() Action {
	if m.needsRefresh {
		m.state = CustomProviderStateVerifying
		return retryCredentialRefresh(m, m.store)
	}
	if m.probe != nil && m.state != CustomProviderStateError {
		return m.submit(CustomProviderStateSaving)
	}
	return m.submit(CustomProviderStateVerifying)
}

func (m *CustomProvider) matchesProbe() bool {
	return m.probe != nil && m.probe.destination.ID == m.providerID() && m.probe.connection == m.connection()
}

func (m *CustomProvider) submit(next CustomProviderState) Action {
	if err := m.validate(); err != nil {
		m.message = err.Error()
		m.messageIsError = true
		if m.state == CustomProviderStateVerified {
			m.state = CustomProviderStateInitial
		}
		return nil
	}
	m.message = ""
	m.messageIsError = false
	if next == CustomProviderStateSaving && !m.matchesProbe() {
		next = CustomProviderStateVerifying
	}
	return ActionChangeCustomProviderState{State: next}
}

// handleSaved reacts to a finished save attempt: success hands control
// back to the caller, and a provider that discovered no models drops
// into asking for one by hand instead of failing outright.
func (m *CustomProvider) handleSaved(msg customProviderSavedMsg) Action {
	if errors.Is(msg.err, config.ErrCustomProviderNeedsModel) && !m.needsModel {
		m.needsModel = true
		m.state = CustomProviderStateInitial
		m.focusInput(customProviderFieldModelID)
		m.message = "Couldn't list models. Enter a model ID to continue."
		m.messageIsError = false
		return nil
	}
	if msg.err != nil {
		m.state = CustomProviderStateInitial
		m.needsRefresh = errors.Is(msg.err, errRefreshProviderSettings)
		if errors.Is(msg.err, config.ErrProviderVerificationRequired) {
			m.probe = nil
		} else if !m.needsModel && m.matchesProbe() && !m.probe.verified {
			m.state = CustomProviderStateError
		}
		return ActionCmd{util.ReportError(msg.err)}
	}
	return ActionSelectProvider{Provider: msg.provider, Configured: true}
}

// Cursor returns the cursor position relative to the dialog.
func (m *CustomProvider) Cursor() *tea.Cursor {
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

// Draw implements [Dialog].
func (m *CustomProvider) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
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

	rows := []string{
		m.headerView(),
		m.fieldView(customProviderFieldName),
		m.fieldView(customProviderFieldBaseURL),
		m.fieldView(customProviderFieldAPIKey),
	}
	if m.needsModel {
		rows = append(rows, m.fieldView(customProviderFieldModelID))
	}
	rows = append(
		rows,
		textStyle.Render("New keys go in shared angela.json. Use $ENV_VAR"),
		textStyle.Render("or predefine api_key in global .angela.json."),
		"",
		helpView,
	)
	content := strings.Join(rows, "\n")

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

func (m *CustomProvider) headerView() string {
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

// dialogTitle reports the form's current stage. A pending validation
// message or the "needs a model id" hint takes over the initial stage's
// title, the same slot the error text later occupies once a probe runs.
func (m *CustomProvider) dialogTitle() string {
	var (
		t           = m.com.Styles
		textStyle   = t.Dialog.TitleText
		errorStyle  = t.Dialog.TitleError
		accentStyle = t.Dialog.TitleAccent
	)
	switch m.state {
	case CustomProviderStateVerifying:
		return textStyle.Render("Checking the endpoint") + accentStyle.Render("...")
	case CustomProviderStateVerified:
		return accentStyle.Render("Endpoint") + textStyle.Render(" looks good.")
	case CustomProviderStateError:
		if m.message == "" {
			return errorStyle.Render("Could not reach the endpoint. Try again?")
		}
	case CustomProviderStateSaving:
		return textStyle.Render("Saving provider") + accentStyle.Render("...")
	}
	if m.message != "" {
		if m.messageIsError {
			return errorStyle.Render(m.message)
		}
		return textStyle.Render(m.message)
	}
	return textStyle.Render("Add a custom ") + accentStyle.Render("OpenAI-compatible") + textStyle.Render(" provider.")
}

// syncInputs applies the dialog state to every field. Only the name
// field carries the verification affordance, and nothing holds focus
// while a probe or save is in flight.
func (m *CustomProvider) syncInputs() {
	t := m.com.Styles

	for i := range m.inputs {
		m.inputs[i].Prompt = "> "
		switch m.state {
		case CustomProviderStateInitial:
			m.inputs[i].SetStyles(t.TextInput)
		case CustomProviderStateVerifying, CustomProviderStateVerified, CustomProviderStateSaving:
			ts := t.TextInput
			ts.Blurred.Prompt = ts.Focused.Prompt
			m.inputs[i].SetStyles(ts)
			m.inputs[i].Blur()
		case CustomProviderStateError:
			ts := t.TextInput
			ts.Focused.Prompt = ts.Focused.Prompt.Foreground(charmtone.Cherry)
			m.inputs[i].SetStyles(ts)
		}
	}

	switch m.state {
	case CustomProviderStateVerifying, CustomProviderStateSaving:
		m.inputs[customProviderFieldName].Prompt = m.spinner.View()
	case CustomProviderStateVerified:
		m.inputs[customProviderFieldName].Prompt = styles.CheckIcon + " "
	case CustomProviderStateError:
		m.inputs[customProviderFieldName].Prompt = styles.LSPErrorIcon + " "
	}

	if m.editing() {
		m.focusInput(m.focused)
	}
}

func (m *CustomProvider) fieldView(i int) string {
	t := m.com.Styles

	labelStyle := t.Dialog.Arguments.InputLabelBlurred
	if i == m.focused && m.editing() {
		labelStyle = t.Dialog.Arguments.InputLabelFocused
	}
	// The input carries its left inset as a margin, which does not reach
	// the label above it. Pad the label by the same amount so the two line
	// up with each other and with the rest of the dialog.
	labelStyle = labelStyle.PaddingLeft(t.Dialog.InputPrompt.GetMarginLeft())

	return labelStyle.Render(customProviderFieldLabels[i]) + "\n" +
		t.Dialog.InputPrompt.Render(m.inputs[i].View()) + "\n"
}

// fieldHeight is the number of lines fieldView emits for one field: the
// label, the input line with the vertical margins InputPrompt frames it
// with, and the blank line separating it from the next field. Cursor steps
// by this per field, so it has to be derived from the style rather than
// guessed — a mismatch parks the cursor on a label.
func (m *CustomProvider) fieldHeight() int {
	const labelLine, inputLine, separatorLine = 1, 1, 1
	return labelLine + inputLine +
		m.com.Styles.Dialog.InputPrompt.GetVerticalFrameSize() + separatorLine
}

// FullHelp returns the full help view.
func (m *CustomProvider) FullHelp() [][]key.Binding {
	return [][]key.Binding{m.ShortHelp()}
}

// ShortHelp returns the short help view.
func (m *CustomProvider) ShortHelp() []key.Binding {
	if m.state == CustomProviderStateError && m.matchesProbe() {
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

// verifyConnection probes the endpoint the same way the API key dialog
// does, before the provider is ever written to disk.
func (m *CustomProvider) verifyConnection() tea.Cmd {
	id, connection, cfg, store := m.providerID(), m.connection(), m.com.Config(), m.store
	return func() tea.Msg {
		start := time.Now()
		destination, err := cfg.GlobalProviderDestination(catwalk.Provider{ID: catwalk.InferenceProvider(id), Type: catwalk.TypeOpenAICompat}, connection.url)
		if err != nil {
			return endpointErrorMsg{err}
		}
		err = destination.TestKey(connection.key, store.Resolver())
		waitForCredentialSpinner(start)
		if errors.Is(err, config.ErrProviderVerificationRequired) {
			return endpointErrorMsg{err}
		}
		return customProviderProbeMsg{connection: connection, destination: *destination, verified: err == nil}
	}
}

type providerConnection struct {
	url string
	key string
}

func (m *CustomProvider) connection() providerConnection {
	return providerConnection{
		url: strings.TrimSpace(m.inputs[customProviderFieldBaseURL].Value()),
		key: m.inputs[customProviderFieldAPIKey].Value(),
	}
}

func (m *CustomProvider) save() tea.Cmd {
	store := m.store
	update := config.CustomProviderUpdate{
		Name:        strings.TrimSpace(m.inputs[customProviderFieldName].Value()),
		BaseURL:     m.probe.connection.url,
		Key:         m.probe.connection.key,
		Destination: m.probe.destination,
	}
	if m.needsModel {
		update.ModelID = strings.TrimSpace(m.inputs[customProviderFieldModelID].Value())
	}

	return func() tea.Msg {
		start := time.Now()
		saved, err := store.CreateCustomProvider(update)
		err = refreshAfterRejection(store, err)
		waitForCredentialSpinner(start)

		if err != nil {
			return customProviderSavedMsg{err: fmt.Errorf("failed to save provider: %w", err)}
		}

		return customProviderSavedMsg{provider: saved.ToProvider()}
	}
}
