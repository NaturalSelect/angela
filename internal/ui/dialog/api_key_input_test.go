package dialog

import (
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/NaturalSelect/angela/internal/workspace"
)

const (
	apiKeyProviderID      = "acme"
	apiKeyCatalogEndpoint = "https://api.acme.com"
)

type apiKeyWorkspace struct {
	workspace.Workspace

	cfg   *config.Config
	calls []config.APIKeyUpdate
	id    string
	err   error
}

func (w *apiKeyWorkspace) Config() *config.Config { return w.cfg }

func (w *apiKeyWorkspace) SetProviderAPIKey(_ config.Scope, providerID string, apiKey any) error {
	w.calls = append(w.calls, apiKey.(config.APIKeyUpdate))
	w.id = providerID
	return w.err
}

// apiKeyConfig mirrors what configureProviders leaves behind: built-in
// providers always carry a BaseURL, equal to the catalog endpoint unless
// the user overrode it.
func apiKeyConfig(baseURL string) *config.Config {
	providers := csync.NewMap[string, config.ProviderConfig]()
	if baseURL != "" {
		providers.Set(apiKeyProviderID, config.ProviderConfig{
			ID:      apiKeyProviderID,
			Name:    "Acme",
			BaseURL: baseURL,
		})
	}
	return &config.Config{Providers: providers}
}

func newAPIKeyDialog(t *testing.T, ws *apiKeyWorkspace) *APIKeyInput {
	t.Helper()
	return newAPIKeyDialogIn(t, ws, false)
}

func newAPIKeyDialogIn(t *testing.T, ws *apiKeyWorkspace, onboarding bool) *APIKeyInput {
	t.Helper()
	if ws.cfg == nil {
		ws.cfg = apiKeyConfig("")
	}
	s := styles.CharmtonePantera()
	provider := catwalk.Provider{
		ID:          apiKeyProviderID,
		Name:        "Acme",
		Type:        catwalk.TypeAnthropic,
		APIEndpoint: apiKeyCatalogEndpoint,
	}
	d, _ := NewAPIKeyInput(
		&common.Common{Workspace: ws, Styles: &s},
		ws,
		onboarding,
		provider,
		ActionSelectModel{Provider: provider, ModelType: config.SlotMain},
	)
	return d
}

// drawAPIKeyOnboarding renders the onboarding form and returns its rows as
// plain text, along with the cursor the dialog placed.
func drawAPIKeyOnboarding(t *testing.T, d *APIKeyInput) ([]string, *tea.Cursor) {
	t.Helper()

	const w, h = 80, 24
	scr := uv.NewScreenBuffer(w, h)
	cur := d.Draw(scr, image.Rect(0, 0, w, h))

	rows := strings.Split(scr.Render(), "\n")
	for i, row := range rows {
		rows[i] = strings.TrimRight(ansi.Strip(row), " ")
	}
	return rows, cur
}

func indentOf(row string) int {
	return len(row) - len(strings.TrimLeft(row, " "))
}

// The terminal cursor has to land inside the focused field's input. The
// offset per field is derived from the input's style, and when it drifts
// from what the form actually emits the cursor parks on the next field's
// label instead.
func TestAPIKeyInputOnboardingCursorLandsInTheFocusedInput(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		field       int
		placeholder string
	}{
		{"api key", apiKeyFieldKey, "Enter your API key..."},
		{"base url", apiKeyFieldBaseURL, apiKeyCatalogEndpoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newAPIKeyDialogIn(t, &apiKeyWorkspace{}, true)
			d.focusInput(tc.field)

			rows, cur := drawAPIKeyOnboarding(t, d)
			require.NotNil(t, cur)
			require.Less(t, cur.Y, len(rows))

			row := rows[cur.Y]
			require.NotEqual(t, apiKeyFieldLabels[tc.field], strings.TrimSpace(row),
				"the cursor sits on the field label instead of its input")
			require.Contains(t, row, tc.placeholder,
				"the cursor row is not the focused field's input")
			require.Equal(t, strings.Index(row, tc.placeholder), cur.X,
				"the cursor is not at the first column of the input text")
		})
	}
}

// Every block in the form is inset by one column. The labels carry no inset
// of their own — the input's comes from a margin, which does not reach them
// — so a label rendered flush left makes the whole form look ragged.
func TestAPIKeyInputLabelsAlignWithTheirInputs(t *testing.T) {
	t.Parallel()

	d := newAPIKeyDialogIn(t, &apiKeyWorkspace{}, true)
	rows, _ := drawAPIKeyOnboarding(t, d)

	for _, label := range apiKeyFieldLabels {
		labelRow := -1
		for i, row := range rows {
			if strings.TrimSpace(row) == label {
				labelRow = i
				break
			}
		}
		require.NotEqual(t, -1, labelRow, "label %q was not rendered", label)

		inputRow := -1
		for i := labelRow + 1; i < len(rows); i++ {
			if strings.Contains(rows[i], "> ") {
				inputRow = i
				break
			}
		}
		require.NotEqual(t, -1, inputRow, "label %q has no input below it", label)

		require.Equal(t, indentOf(rows[inputRow]), indentOf(rows[labelRow]),
			"label %q is not aligned with its input", label)
	}
}

func TestAPIKeyInputBaseURLFallsBackToCatalog(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		typed string
		want  string
	}{
		{"left empty", "", apiKeyCatalogEndpoint},
		{"only whitespace", "   ", apiKeyCatalogEndpoint},
		{"custom relay", "https://relay.example.com", "https://relay.example.com"},
		{"padded custom relay", "  https://relay.example.com  ", "https://relay.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newAPIKeyDialog(t, &apiKeyWorkspace{})
			d.inputs[apiKeyFieldBaseURL].SetValue(tc.typed)

			require.Equal(t, tc.want, d.baseURL())
		})
	}
}

// TestAPIKeyInputCursorAccountsForWideRunes verifies that the focused
// field's screen cursor lands past double-width runes (CJK text) by
// their real display width, not by rune count.
func TestAPIKeyInputCursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	dASCII := newAPIKeyDialogIn(t, &apiKeyWorkspace{}, true)
	for _, r := range "abc" {
		dASCII.HandleMsg(keyMsg(r))
	}
	_, curASCII := drawAPIKeyOnboarding(t, dASCII)
	require.NotNil(t, curASCII)

	dCJK := newAPIKeyDialogIn(t, &apiKeyWorkspace{}, true)
	dCJK.HandleMsg(tea.PasteMsg{Content: "不好呀"})
	_, curCJK := drawAPIKeyOnboarding(t, dCJK)
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}

func TestAPIKeyInputPrefillsOnlyCustomBaseURL(t *testing.T) {
	t.Parallel()

	t.Run("catalog default is not prefilled", func(t *testing.T) {
		t.Parallel()

		d := newAPIKeyDialog(t, &apiKeyWorkspace{cfg: apiKeyConfig(apiKeyCatalogEndpoint)})
		require.Empty(t, d.inputs[apiKeyFieldBaseURL].Value())
	})

	t.Run("override is prefilled", func(t *testing.T) {
		t.Parallel()

		d := newAPIKeyDialog(t, &apiKeyWorkspace{cfg: apiKeyConfig("https://relay.example.com")})
		require.Equal(t, "https://relay.example.com", d.inputs[apiKeyFieldBaseURL].Value())
	})

	t.Run("unconfigured provider is not prefilled", func(t *testing.T) {
		t.Parallel()

		d := newAPIKeyDialog(t, &apiKeyWorkspace{})
		require.Empty(t, d.inputs[apiKeyFieldBaseURL].Value())
	})
}

func TestAPIKeyResultStaysWithOriginalDialog(t *testing.T) {
	t.Parallel()
	ws := &apiKeyWorkspace{}
	owner := newAPIKeyDialog(t, ws)
	other := newAPIKeyDialog(t, ws)
	overlay := NewOverlay(owner, other)
	verified := ActionChangeAPIKeyState{State: APIKeyInputStateVerified}
	result := credentialCommand(owner, func() tea.Msg { return verified })()
	require.Nil(t, overlay.Update(result))
	require.Nil(t, overlay.TakePending())
	overlay.CloseFrontDialog()
	require.Equal(t, verified, overlay.TakePending())
	require.Nil(t, overlay.TakePending())

	overlay.CloseFrontDialog()
	overlay.OpenDialog(other)
	require.Nil(t, overlay.Update(result))
	require.Nil(t, overlay.TakePending())
	require.Equal(t, APIKeyInputStateInitial, other.state)
}

func TestAPIKeyOnboardingUsesConfiguredEndpointWithoutKey(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("OPENAI_API_KEY", "")
	requests := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	endpoint := server.URL + "/v1"
	body := fmt.Sprintf(`{"providers":{"openai":{"base_url":%q}}}`, endpoint)
	require.NoError(t, os.WriteFile(config.GlobalPrivateConfig(), []byte(body), 0o600))
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	_, ok := store.Config().Providers.Get("openai")
	require.False(t, ok)
	com := common.DefaultCommon(workspace.NewAppWorkspace(nil, store))
	catalog, err := config.Providers(store.Config())
	require.NoError(t, err)
	var provider catwalk.Provider
	for _, p := range catalog {
		if p.ID == "openai" {
			provider = p
			break
		}
	}
	require.NotEmpty(t, provider.APIEndpoint)
	for _, clear := range []bool{false, true} {
		d, _ := NewAPIKeyInput(com, store, true, provider, ActionSelectModel{})
		require.Equal(t, endpoint, d.baseURL())
		d.inputs[apiKeyFieldKey].SetValue("fixture")
		if clear {
			d.inputs[apiKeyFieldBaseURL].SetValue("")
			require.Equal(t, provider.APIEndpoint, d.baseURL())
		} else {
			require.Equal(t, ActionChangeAPIKeyState{APIKeyInputStateVerified}, d.verifyAPIKey())
			require.Len(t, requests, 1)
			require.Equal(t, "/v1/models", <-requests)
		}
		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.saveKeyAndContinue().(ActionCmd).Cmd()))
		saved, ok := store.Config().Providers.Get("openai")
		require.True(t, ok)
		require.Equal(t, d.baseURL(), saved.BaseURL)
	}
}

func TestAPIKeyGlobalSaveRejectsLocalEndpoint(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	project := t.TempDir()
	body := `{"providers":{"acme":{"base_url":"https://project.invalid","discover_models":false}}}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(body), 0o600))
	store, err := config.Load(project, t.TempDir(), false)
	require.NoError(t, err)
	ws := &apiKeyWorkspace{cfg: store.Config()}
	d := newAPIKeyDialogIn(t, ws, true)
	require.ErrorContains(t, d.checkEndpoint(), "project or workspace")
	d.inputs[apiKeyFieldBaseURL].SetValue("")
	require.IsType(t, ActionCmd{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
	d.state = APIKeyInputStateError
	cmd := d.HandleMsg(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}).(ActionCmd)
	cmd.Cmd()
	require.Empty(t, ws.calls)
}

func TestAPIKeyInputFocusWrapsBetweenFields(t *testing.T) {
	t.Parallel()

	tab := tea.KeyPressMsg{Code: tea.KeyTab}
	shiftTab := tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}

	d := newAPIKeyDialog(t, &apiKeyWorkspace{})
	require.Equal(t, apiKeyFieldKey, d.focused)

	d.HandleMsg(tab)
	require.Equal(t, apiKeyFieldBaseURL, d.focused)

	d.HandleMsg(tab)
	require.Equal(t, apiKeyFieldKey, d.focused, "tab past the last field wraps to the first")

	d.HandleMsg(shiftTab)
	require.Equal(t, apiKeyFieldBaseURL, d.focused, "shift+tab before the first field wraps to the last")
}

func TestAPIKeyInputEnterSubmitsFromEitherField(t *testing.T) {
	t.Parallel()

	// The base URL is optional, so enter must submit wherever the cursor
	// sits rather than walking the user through every field.
	for _, field := range []int{apiKeyFieldKey, apiKeyFieldBaseURL} {
		d := newAPIKeyDialog(t, &apiKeyWorkspace{})
		d.focusInput(field)

		action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

		require.Equal(t, ActionChangeAPIKeyState{State: APIKeyInputStateVerifying}, action)
	}
}

func TestGlobalConfigSaveHints(t *testing.T) {
	t.Parallel()

	keys := newAPIKeyDialogIn(t, &apiKeyWorkspace{}, true)
	custom := newCustomProviderDialog(t, &customProviderWorkspace{}, nil)
	keys.inputs[apiKeyFieldKey].SetValue("fixture-credential")
	custom.inputs[customProviderFieldAPIKey].SetValue("fixture-credential")
	for _, tc := range []struct {
		dialog Dialog
		hint   string
	}{
		{keys, "api_key in global .angela.json first"},
		{custom, "$ENV_VAR"},
		{newModelConfigDialog(t, config.ProviderModel{}), "stay in their file"},
	} {
		scr := uv.NewScreenBuffer(90, 40)
		tc.dialog.Draw(scr, image.Rect(0, 0, 90, 40))
		view := ansi.Strip(scr.Render())
		require.Contains(t, view, "shared angela.json")
		require.Contains(t, view, tc.hint)
		require.NotContains(t, view, "fixture-credential")
	}
}

func TestAPIKeyInputWaitsForSave(t *testing.T) {
	t.Parallel()

	ws := &apiKeyWorkspace{}
	d := newAPIKeyDialog(t, ws)
	d.provider.ID = "acme.test"
	d.inputs[apiKeyFieldKey].SetValue("fixture")
	d.inputs[apiKeyFieldBaseURL].SetValue("https://relay.example.com")
	d.state = APIKeyInputStateVerified
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	save := d.HandleMsg(enter).(ActionCmd)
	require.Empty(t, ws.calls)
	require.Nil(t, d.HandleMsg(enter))
	ws.err = errors.New("write failed")
	result := save.Cmd()
	require.Equal(t, "acme.test", ws.id)
	require.Len(t, ws.calls, 1)
	require.IsType(t, ActionCmd{}, d.HandleMsg(result))
	require.Equal(t, APIKeyInputStateVerified, d.state)
	ws.err = nil
	result = d.HandleMsg(enter).(ActionCmd).Cmd()
	require.Nil(t, newAPIKeyDialog(t, ws).HandleMsg(result))
	require.IsType(t, ActionSelectModel{}, d.HandleMsg(result))
}

func TestAPIKeyInputPersistsKeyAndURLTogether(t *testing.T) {
	t.Parallel()

	t.Run("custom base URL is written with the key", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{}
		d := newAPIKeyDialog(t, ws)
		d.inputs[apiKeyFieldKey].SetValue("sk-test")
		d.inputs[apiKeyFieldBaseURL].SetValue("https://relay.example.com")

		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.saveKeyAndContinue().(ActionCmd).Cmd()))
		require.Equal(t, []config.APIKeyUpdate{{Key: "sk-test", BaseURL: new("https://relay.example.com")}}, ws.calls)
	})

	t.Run("empty base URL writes nothing", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{}
		d := newAPIKeyDialog(t, ws)
		d.inputs[apiKeyFieldKey].SetValue("sk-test")

		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.saveKeyAndContinue().(ActionCmd).Cmd()))
		require.Equal(t, []config.APIKeyUpdate{{Key: "sk-test"}}, ws.calls,
			"an untouched base URL must not overwrite the catalog default with an empty string")
	})

	t.Run("cleared override is removed", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{cfg: apiKeyConfig("https://relay.example.com")}
		d := newAPIKeyDialog(t, ws)
		d.inputs[apiKeyFieldKey].SetValue("sk-test")
		d.inputs[apiKeyFieldBaseURL].SetValue("")

		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.saveKeyAndContinue().(ActionCmd).Cmd()))
		require.Equal(t, []config.APIKeyUpdate{{Key: "sk-test", BaseURL: new("")}}, ws.calls)
	})
}

func TestAPIKeyInputSaveAnywayOnlyEscapesTheErrorState(t *testing.T) {
	t.Parallel()

	ctrlY := tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}

	t.Run("ignored while editing", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{}
		d := newAPIKeyDialog(t, ws)

		d.HandleMsg(ctrlY)
		require.Empty(t, ws.calls)
	})

	t.Run("saves after a failed check", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{}
		d := newAPIKeyDialog(t, ws)
		d.inputs[apiKeyFieldKey].SetValue("sk-test")
		d.inputs[apiKeyFieldBaseURL].SetValue("https://relay.example.com")
		d.state = APIKeyInputStateError

		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.HandleMsg(ctrlY).(ActionCmd).Cmd()))
		require.Equal(t, []config.APIKeyUpdate{{Key: "sk-test", BaseURL: new("https://relay.example.com")}}, ws.calls)
	})

	t.Run("advertised only in the error state", func(t *testing.T) {
		t.Parallel()

		d := newAPIKeyDialog(t, &apiKeyWorkspace{})
		require.NotContains(t, helpKeys(d.ShortHelp()), "ctrl+y")

		d.state = APIKeyInputStateError
		require.Contains(t, helpKeys(d.ShortHelp()), "ctrl+y")
	})
}

func helpKeys(bindings []key.Binding) []string {
	keys := make([]string, 0, len(bindings))
	for _, b := range bindings {
		keys = append(keys, b.Help().Key)
	}
	return keys
}
