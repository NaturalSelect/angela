package dialog

import (
	"context"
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
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
)

const (
	apiKeyProviderID      = "acme"
	apiKeyCatalogEndpoint = "https://api.acme.com"
)

type apiKeyWorkspace struct {
	workspace.Workspace

	cfg       *config.Config
	calls     []config.APIKeyUpdate
	id        string
	err       error
	reloadErr error
	reloads   int
}

func (w *apiKeyWorkspace) Config() *config.Config { return w.cfg }

func (w *apiKeyWorkspace) ReloadFromDisk(context.Context) error {
	w.reloads++
	return w.reloadErr
}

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

func setAPIKeyProbe(t *testing.T, d *APIKeyInput, verified bool) {
	t.Helper()
	update, err := d.submission()()
	require.NoError(t, err)
	d.HandleMsg(apiKeyProbeMsg{update: update, verified: verified})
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

			update, err := d.submission()()
			require.NoError(t, err)
			require.Equal(t, tc.want, update.Destination.BaseURL)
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
	verified := apiKeyProbeMsg{verified: true}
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

func runWhileDrawing(d Dialog, cmd tea.Cmd) tea.Msg {
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	for _, width := range []int{80, 60} {
		d.Draw(uv.NewScreenBuffer(width, 24), image.Rect(0, 0, width, 24))
	}
	return <-done
}

func TestAPIKeyOnboardingUsesConfiguredEndpointWithoutKey(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_API_ENDPOINT", "")
	requests := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	endpoint := server.URL + "/v1"
	t.Setenv("REVIEW_ENDPOINT", endpoint)
	project := t.TempDir()
	local := filepath.Join(project, "angela.json")
	require.NoError(t, os.WriteFile(local, []byte(`{"env":{"REVIEW_ENDPOINT":"http://127.0.0.1:0"}}`), 0o600))
	body := `{"providers":{"openai":{"base_url":"$REVIEW_ENDPOINT"}}}`
	require.NoError(t, os.WriteFile(config.GlobalPrivateConfig(), []byte(body), 0o600))
	store, err := config.Load(project, t.TempDir(), false)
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
		if clear {
			rows := NewProviders(com, true)
			rows.SetProviders(catalog)
			for i, item := range rows.items {
				if item.ID() == "openai" {
					rows.list.SetSelected(i)
					break
				}
			}
			action := rows.HandleMsg(tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl}).(ActionSelectProvider)
			require.True(t, action.ReAuthenticate)
			require.Equal(t, provider.Type, action.Provider.Type)
			require.Equal(t, provider.APIEndpoint, action.Provider.APIEndpoint)
			provider = action.Provider
		}
		d, _ := NewAPIKeyInput(com, store, true, provider, ActionSelectModel{})
		require.Equal(t, "$REVIEW_ENDPOINT", d.inputs[apiKeyFieldBaseURL].Value())
		want := endpoint
		d.inputs[apiKeyFieldKey].SetValue("fixture")
		d.HandleMsg(runWhileDrawing(d, d.verifyAPIKey()))
		require.Equal(t, APIKeyInputStateVerified, d.state)
		require.Len(t, requests, 1)
		require.Equal(t, "/v1/models", <-requests)
		if clear {
			d, _ = NewAPIKeyInput(com, store, true, provider, ActionSelectModel{})
			d.inputs[apiKeyFieldKey].SetValue("fixture")
			d.inputs[apiKeyFieldBaseURL].SetValue("")
			setAPIKeyProbe(t, d, true)
			want = "https://api.openai.com/v1"
		} else {
			save := d.saveKeyAndContinue().(ActionCmd).Cmd
			require.NoError(t, os.WriteFile(local, []byte(`{"providers":{"openai":{"base_url":"http://127.0.0.1:0"}}}`), 0o600))
			failed := save().(apiKeySavedMsg)
			require.ErrorContains(t, failed.err, "project or workspace")
			d.HandleMsg(failed)
			require.True(t, d.editing())
			require.Nil(t, d.probe)
			require.NoFileExists(t, config.GlobalConfig())
			require.Zero(t, store.AuthGeneration("openai"))
			require.NoError(t, os.WriteFile(local, []byte(`{}`), 0o600))
			overlay := NewOverlay(d)
			refresh := overlay.Update(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionCmd).Cmd
			require.Nil(t, overlay.Update(runWhileDrawing(d, refresh)))
			require.Equal(t, "$REVIEW_ENDPOINT", d.inputs[apiKeyFieldBaseURL].Value())
			d.HandleMsg(d.verifyAPIKey()())
			require.Equal(t, APIKeyInputStateVerified, d.state)
			require.Equal(t, "/v1/models", <-requests)
		}
		result := d.saveKeyAndContinue().(ActionCmd).Cmd().(apiKeySavedMsg)
		require.NoError(t, result.err)
		require.IsType(t, ActionSelectModel{}, d.HandleMsg(result))
		saved, ok := store.Config().Providers.Get("openai")
		require.True(t, ok)
		require.Equal(t, want, saved.BaseURL)
	}
}

func TestAPIKeyInputCanEditOrCloseAfterEndpointChanges(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	requests := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	body := fmt.Sprintf(`{"providers":{"openai":{"base_url":%q}}}`, server.URL)
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(body), 0o600))
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	com := common.DefaultCommon(workspace.NewAppWorkspace(nil, store))
	provider := catwalk.Provider{ID: "openai", Type: catwalk.TypeOpenAI}
	d, _ := NewAPIKeyInput(com, store, true, provider, ActionSelectModel{})
	d.inputs[apiKeyFieldKey].SetValue("fixture")
	d.HandleMsg(d.verifyAPIKey()())
	require.NotNil(t, d.probe)
	require.Equal(t, "/models", <-requests)
	changed := fmt.Sprintf(`{"providers":{"openai":{"base_url":%q}}}`, server.URL+"/v2")
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(changed), 0o600))
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	before := store.Config()
	save := d.HandleMsg(enter).(ActionCmd).Cmd
	require.Same(t, before, store.Config())
	result := runWhileDrawing(d, save).(apiKeySavedMsg)
	require.Same(t, before, d.setup, "only the dialog may update its fields")
	require.Equal(t, server.URL, d.inputs[apiKeyFieldBaseURL].Value())
	require.ErrorIs(t, result.err, config.ErrProviderVerificationRequired)
	require.IsType(t, ActionCmd{}, d.HandleMsg(result))
	require.Nil(t, d.probe)
	require.True(t, d.editing())
	require.Equal(t, "fixture", d.inputs[apiKeyFieldKey].Value())
	require.Same(t, store.Config(), d.setup)
	require.Equal(t, server.URL+"/v2", d.inputs[apiKeyFieldBaseURL].Value())
	require.Equal(t, ActionChangeAPIKeyState{State: APIKeyInputStateVerifying}, d.HandleMsg(enter))
	require.IsType(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEsc}))
	require.Zero(t, store.AuthGeneration("openai"))
	require.Empty(t, requests)
	d.HandleMsg(runWhileDrawing(d, d.verifyAPIKey()))
	require.Equal(t, APIKeyInputStateVerified, d.state)
	require.Equal(t, "/v2/models", <-requests)
	require.Nil(t, d.probe.BaseURL, "a refreshed prefill must not be saved as an edit")
	require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.HandleMsg(enter).(ActionCmd).Cmd()))
	require.EqualValues(t, 1, store.AuthGeneration("openai"))
}

func TestAPIKeySaveAnywayRequiresTheFailedSubmission(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("TEST_PROBE_GRANT", "")
	requests := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path + " " + r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	project := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		body := fmt.Sprintf(`{"providers":{"openai":{"base_url":%q}}}`, server.URL+path)
		require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(body), 0o600))
		env := fmt.Sprintf(`{"env":{"TEST_PROBE_GRANT":%q}}`, value)
		require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(env), 0o600))
	}
	write("/default", "first-grant")
	store, err := config.Load(project, t.TempDir(), false)
	require.NoError(t, err)
	ws := workspace.NewAppWorkspace(nil, store)
	provider := catwalk.Provider{ID: "openai", Type: catwalk.TypeOpenAI}
	d, _ := NewAPIKeyInput(common.DefaultCommon(ws), ws, true, provider, ActionSelectModel{})
	const template = "$TEST_PROBE_GRANT"
	url := server.URL + "/entered"
	d.inputs[apiKeyFieldBaseURL].SetValue(url)
	ctrlY := tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}
	overlay := NewOverlay(d)
	verify := func() {
		t.Helper()
		batch := overlay.Update(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionCmd).Cmd().(tea.BatchMsg)
		require.Nil(t, overlay.Update(runWhileDrawing(d, batch[1])))
	}
	d.inputs[apiKeyFieldKey].SetValue("$")
	verify()
	require.ErrorIs(t, d.endpointErr, config.ErrProviderVerificationRequired)
	require.NotContains(t, helpKeys(d.ShortHelp()), "ctrl+y")
	require.Nil(t, d.HandleMsg(ctrlY))
	require.Empty(t, requests)

	d.inputs[apiKeyFieldKey].SetValue(template)
	probe := func(want string) {
		t.Helper()
		verify()
		require.Equal(t, APIKeyInputStateError, d.state)
		require.Contains(t, helpKeys(d.ShortHelp()), "ctrl+y")
		require.Len(t, requests, 1)
		require.Equal(t, "/entered/models Bearer "+want, <-requests)
	}
	probe("first-grant")
	for _, field := range []int{apiKeyFieldKey, apiKeyFieldBaseURL} {
		d.focusInput(field)
		original := d.inputs[field].Value()
		d.HandleMsg(tea.PasteMsg{Content: "changed"})
		require.Contains(t, d.dialogTitle(), "Enter your")
		require.NotContains(t, helpKeys(d.ShortHelp()), "ctrl+y")
		require.Nil(t, d.HandleMsg(ctrlY))
		require.Equal(t, ActionChangeAPIKeyState{State: APIKeyInputStateVerifying}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
		d.inputs[field].SetValue(original)
	}

	// NOTE: The same template now selects a different credential.
	write("/changed", "second-grant")
	save := d.HandleMsg(ctrlY).(ActionCmd).Cmd
	failed := runWhileDrawing(d, save).(apiKeySavedMsg)
	require.ErrorIs(t, failed.err, config.ErrProviderVerificationRequired)
	require.IsType(t, ActionCmd{}, d.HandleMsg(failed))
	require.Zero(t, store.AuthGeneration("openai"))
	require.Empty(t, requests)
	require.Equal(t, APIKeyInputStateInitial, d.state)
	require.Nil(t, d.HandleMsg(ctrlY))
	require.Equal(t, template, d.inputs[apiKeyFieldKey].Value())
	require.Equal(t, url, d.inputs[apiKeyFieldBaseURL].Value())
	require.Equal(t, server.URL+"/changed", d.customBaseURL())
	probe("second-grant")
	require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.HandleMsg(ctrlY).(ActionCmd).Cmd()))
	require.EqualValues(t, 1, store.AuthGeneration("openai"))
	body, err := os.ReadFile(config.GlobalConfig())
	require.NoError(t, err)
	require.Contains(t, string(body), template)
	require.Contains(t, string(body), url)
	require.NotContains(t, string(body), "second-grant")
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
	ws := &apiKeyWorkspace{}
	d := newAPIKeyDialogIn(t, ws, true)
	d.inputs[apiKeyFieldKey].SetValue("fixture")
	setAPIKeyProbe(t, d, false)
	ws.cfg = store.Config()
	require.ErrorContains(t, d.checkEndpoint(), "project or workspace")
	cmd := d.HandleMsg(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}).(ActionCmd)
	cmd.Cmd()
	require.Empty(t, ws.calls)
	require.IsType(t, ActionCmd{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
}

func TestCredentialDialogsShowUnresolvedEndpoint(t *testing.T) {
	t.Parallel()
	ctrlY := tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}
	ws := &apiKeyWorkspace{}
	keys := newAPIKeyDialogIn(t, ws, true)
	keys.inputs[apiKeyFieldBaseURL].SetValue("$MISSING_PROVIDER_ENDPOINT")
	keys.HandleMsg(runWhileDrawing(keys, keys.verifyAPIKey()))
	rows, _ := drawAPIKeyOnboarding(t, keys)
	require.Contains(t, strings.Join(rows, "\n"), "cannot resolve base_url")
	require.NotContains(t, helpKeys(keys.ShortHelp()), "ctrl+y")
	require.Nil(t, keys.HandleMsg(ctrlY))
	require.Empty(t, ws.calls)

	custom := newCustomProviderDialog(t, &customProviderWorkspace{}, nil)
	custom.inputs[customProviderFieldName].SetValue("local")
	custom.inputs[customProviderFieldBaseURL].SetValue("$MISSING_PROVIDER_ENDPOINT")
	custom.HandleMsg(runWhileDrawing(custom, custom.verifyConnection()))
	require.Contains(t, custom.dialogTitle(), "cannot resolve base_url")
	require.NotContains(t, helpKeys(custom.ShortHelp()), "ctrl+y")
	require.Nil(t, custom.HandleMsg(ctrlY))
}

func TestAPIKeyInputExplainsMissingCatalogEndpoint(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	body := `{"providers":{"acme":{"base_url":"https://example.test","models":[{"id":"manual"}]}}}`
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(body), 0o600))
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	d := newAPIKeyDialog(t, &apiKeyWorkspace{cfg: store.Config()})
	d.provider.APIEndpoint = ""
	d.inputs[apiKeyFieldBaseURL].SetValue("")
	d.HandleMsg(d.verifyAPIKey()())
	require.Contains(t, d.dialogTitle(), "no catalog endpoint")
	require.NotContains(t, helpKeys(d.ShortHelp()), "ctrl+y")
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

func TestAPIKeyInputRejectsMissingKeyBeforeVerification(t *testing.T) {
	t.Parallel()
	ws := &apiKeyWorkspace{}
	d := newAPIKeyDialog(t, ws)
	d.provider.ID = catwalk.InferenceProviderMiniMax
	for _, value := range []string{"", "   "} {
		d.inputs[apiKeyFieldKey].SetValue(value)
		action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.IsType(t, ActionCmd{}, action)
		require.Equal(t, util.NewErrorMsg(errors.New("enter an API key")), action.(ActionCmd).Cmd())
		require.Equal(t, APIKeyInputStateInitial, d.state)
		require.Nil(t, d.probe)
		require.Empty(t, ws.calls)
	}
}

func TestAPIKeyInputEnterSubmitsFromEitherField(t *testing.T) {
	t.Parallel()

	// The base URL is optional, so enter must submit wherever the cursor
	// sits rather than walking the user through every field.
	for _, field := range []int{apiKeyFieldKey, apiKeyFieldBaseURL} {
		d := newAPIKeyDialog(t, &apiKeyWorkspace{})
		d.inputs[apiKeyFieldKey].SetValue("fixture")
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

func TestAPIKeyRefreshFailureRetriesBeforeProbing(t *testing.T) {
	t.Parallel()
	ws := &apiKeyWorkspace{err: config.ErrProviderVerificationRequired, reloadErr: errors.New("reload failed")}
	d := newAPIKeyDialog(t, ws)
	d.inputs[apiKeyFieldKey].SetValue("fixture")
	setAPIKeyProbe(t, d, true)
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	save := d.HandleMsg(enter).(ActionCmd).Cmd
	require.Zero(t, ws.reloads)
	result := save().(apiKeySavedMsg)
	require.ErrorIs(t, result.err, ws.reloadErr)
	require.IsType(t, ActionCmd{}, d.HandleMsg(result))
	ws.reloadErr = nil
	refresh := d.HandleMsg(enter).(ActionCmd).Cmd
	require.Equal(t, 1, ws.reloads)
	require.Nil(t, d.HandleMsg(enter))
	ws.cfg = apiKeyConfig("https://new.example.test")
	other := newAPIKeyDialog(t, ws)
	overlay := NewOverlay(d, other)
	require.Nil(t, overlay.Update(refresh()))
	require.Equal(t, APIKeyInputStateVerifying, d.state)
	overlay.CloseFrontDialog()
	require.Nil(t, overlay.Update(overlay.TakePending()))
	require.Equal(t, 2, ws.reloads)
	require.Equal(t, "https://new.example.test", d.inputs[apiKeyFieldBaseURL].Value())
	require.Equal(t, "fixture", d.inputs[apiKeyFieldKey].Value())
	require.Equal(t, ActionChangeAPIKeyState{State: APIKeyInputStateVerifying}, d.HandleMsg(enter))
}

func TestAPIKeyInputWaitsForSave(t *testing.T) {
	t.Parallel()

	ws := &apiKeyWorkspace{}
	d := newAPIKeyDialog(t, ws)
	d.provider.ID = "acme.test"
	d.inputs[apiKeyFieldKey].SetValue("fixture")
	d.inputs[apiKeyFieldBaseURL].SetValue("https://relay.example.com")
	setAPIKeyProbe(t, d, true)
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
	require.Zero(t, ws.reloads, "a transient write error keeps the probe for retry")
	require.IsType(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEsc}))
	ws.err = nil
	result = d.HandleMsg(enter).(ActionCmd).Cmd()
	require.Nil(t, newAPIKeyDialog(t, ws).HandleMsg(result))
	require.IsType(t, ActionSelectModel{}, d.HandleMsg(result))
}

func requireAPIKeyUpdate(t *testing.T, ws *apiKeyWorkspace, override *string, endpoint string) {
	t.Helper()
	require.Len(t, ws.calls, 1)
	update := ws.calls[0]
	require.Equal(t, "sk-test", update.Key)
	require.Equal(t, override, update.BaseURL)
	require.Equal(t, &config.ProviderDestination{
		ID: apiKeyProviderID, Type: catwalk.TypeAnthropic, BaseURL: endpoint,
	}, update.Destination)
}

func TestAPIKeyInputPersistsKeyAndURLTogether(t *testing.T) {
	t.Parallel()

	t.Run("custom base URL is written with the key", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{}
		d := newAPIKeyDialog(t, ws)
		d.inputs[apiKeyFieldKey].SetValue("sk-test")
		d.inputs[apiKeyFieldBaseURL].SetValue("https://relay.example.com")

		setAPIKeyProbe(t, d, true)
		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.saveKeyAndContinue().(ActionCmd).Cmd()))
		requireAPIKeyUpdate(t, ws, new("https://relay.example.com"), "https://relay.example.com")
	})

	t.Run("empty base URL writes nothing", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{}
		d := newAPIKeyDialog(t, ws)
		d.inputs[apiKeyFieldKey].SetValue("sk-test")

		setAPIKeyProbe(t, d, true)
		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.saveKeyAndContinue().(ActionCmd).Cmd()))
		requireAPIKeyUpdate(t, ws, nil, apiKeyCatalogEndpoint)
	})

	t.Run("cleared override is removed", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{cfg: apiKeyConfig("https://relay.example.com")}
		d := newAPIKeyDialog(t, ws)
		d.inputs[apiKeyFieldKey].SetValue("sk-test")
		d.inputs[apiKeyFieldBaseURL].SetValue("")

		setAPIKeyProbe(t, d, true)
		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.saveKeyAndContinue().(ActionCmd).Cmd()))
		requireAPIKeyUpdate(t, ws, new(""), apiKeyCatalogEndpoint)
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
		d.HandleMsg(ActionChangeAPIKeyState{State: APIKeyInputStateError})
		require.Nil(t, d.HandleMsg(ctrlY))
		require.NotContains(t, helpKeys(d.ShortHelp()), "ctrl+y")
		require.Empty(t, ws.calls)
	})

	t.Run("saves after a failed check", func(t *testing.T) {
		t.Parallel()

		ws := &apiKeyWorkspace{}
		d := newAPIKeyDialog(t, ws)
		d.inputs[apiKeyFieldKey].SetValue("sk-test")
		d.inputs[apiKeyFieldBaseURL].SetValue("https://relay.example.com")
		setAPIKeyProbe(t, d, false)

		require.IsType(t, ActionSelectModel{}, d.HandleMsg(d.HandleMsg(ctrlY).(ActionCmd).Cmd()))
		requireAPIKeyUpdate(t, ws, new("https://relay.example.com"), "https://relay.example.com")
	})

	t.Run("advertised only in the error state", func(t *testing.T) {
		t.Parallel()

		d := newAPIKeyDialog(t, &apiKeyWorkspace{})
		require.NotContains(t, helpKeys(d.ShortHelp()), "ctrl+y")

		setAPIKeyProbe(t, d, false)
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
