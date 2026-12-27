package dialog

import (
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/NaturalSelect/angela/internal/workspace"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/stretchr/testify/require"
)

const customProviderCatalogID = "known-co"

type customProviderWorkspace struct {
	workspace.Workspace

	cfg      *config.Config
	calls    []config.CustomProviderUpdate
	survives bool
	setErr   error
}

func (w *customProviderWorkspace) Config() *config.Config { return w.cfg }

func (w *customProviderWorkspace) CreateCustomProvider(update config.CustomProviderUpdate) (config.ProviderConfig, error) {
	w.calls = append(w.calls, update)
	if w.setErr != nil {
		return config.ProviderConfig{}, w.setErr
	}
	if !w.survives {
		return config.ProviderConfig{}, config.ErrCustomProviderNeedsModel
	}
	return config.ProviderConfig{ID: update.Destination.ID}, nil
}

func setCustomProbe(d *CustomProvider, verified bool) {
	d.HandleMsg(customProviderProbeMsg{
		connection:  d.connection(),
		destination: config.ProviderDestination{ID: d.providerID(), Type: catwalk.TypeOpenAICompat, BaseURL: d.connection().url},
		verified:    verified,
	})
}

func newCustomProviderDialog(t *testing.T, ws *customProviderWorkspace, catalog []catwalk.Provider) *CustomProvider {
	t.Helper()
	if ws.cfg == nil {
		ws.cfg = &config.Config{Providers: csync.NewMap[string, config.ProviderConfig]()}
	}
	s := styles.CharmtonePantera()
	d, _ := NewCustomProvider(&common.Common{Workspace: ws, Styles: &s}, ws, true, catalog)
	return d
}

// TestCustomProviderValidationBlocksSubmit pins every local check the
// form runs before it will ever touch the network or the config: none
// of them may let a submit through.
func TestCustomProviderValidationBlocksSubmit(t *testing.T) {
	t.Parallel()

	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	catalog := []catwalk.Provider{{ID: customProviderCatalogID, Name: "Known Co"}}

	configuredCfg := func() *config.Config {
		cfg := &config.Config{Providers: csync.NewMap[string, config.ProviderConfig]()}
		cfg.Providers.Set("taken", config.ProviderConfig{ID: "taken", Name: "Taken"})
		return cfg
	}

	for _, tc := range []struct {
		name    string
		setup   func(d *CustomProvider)
		wantErr string
	}{
		{
			name:    "empty name",
			setup:   func(d *CustomProvider) {},
			wantErr: "name is required",
		},
		{
			name: "name with invalid characters",
			setup: func(d *CustomProvider) {
				d.inputs[customProviderFieldName].SetValue("my.server")
				d.inputs[customProviderFieldBaseURL].SetValue("https://api.example.com")
			},
			wantErr: "must start with a letter or digit",
		},
		{
			name: "collides with a configured provider",
			setup: func(d *CustomProvider) {
				d.inputs[customProviderFieldName].SetValue("taken")
				d.inputs[customProviderFieldBaseURL].SetValue("https://api.example.com")
			},
			wantErr: "already exists",
		},
		{
			name: "collides with the catalog",
			setup: func(d *CustomProvider) {
				d.inputs[customProviderFieldName].SetValue(customProviderCatalogID)
				d.inputs[customProviderFieldBaseURL].SetValue("https://api.example.com")
			},
			wantErr: "already a known provider",
		},
		{
			name: "empty base URL",
			setup: func(d *CustomProvider) {
				d.inputs[customProviderFieldName].SetValue("my-server")
			},
			wantErr: "base URL is required",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ws := &customProviderWorkspace{cfg: configuredCfg()}
			d := newCustomProviderDialog(t, ws, catalog)
			tc.setup(d)

			action := d.HandleMsg(enter)
			require.Nil(t, action, "invalid input must not advance past the form")
			require.Contains(t, d.message, tc.wantErr)
			require.True(t, d.messageIsError)
			require.Empty(t, ws.calls, "validation failure must not touch the config")
		})
	}
}

func TestCustomProviderRevalidatesFailedProbe(t *testing.T) {
	t.Parallel()
	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyEnter}, {Code: 'y', Mod: tea.ModCtrl}} {
		t.Run(key.String(), func(t *testing.T) {
			t.Parallel()
			ws := &customProviderWorkspace{}
			d := newCustomProviderDialog(t, ws, []catwalk.Provider{{ID: "known"}})
			ws.cfg.Providers.Set("taken", config.ProviderConfig{ID: "taken"})
			d.inputs[customProviderFieldName].SetValue("new")
			d.inputs[customProviderFieldBaseURL].SetValue("https://example.test")
			setCustomProbe(d, false)
			for _, field := range []int{customProviderFieldAPIKey, customProviderFieldBaseURL} {
				original := d.inputs[field].Value()
				d.inputs[field].SetValue(original + "-changed")
				require.NotContains(t, helpKeys(d.ShortHelp()), "ctrl+y")
				require.Equal(t, ActionChangeCustomProviderState{CustomProviderStateVerifying}, d.HandleMsg(key))
				d.inputs[field].SetValue(original)
			}
			for _, id := range []string{"known", "taken", "bad.name"} {
				d.inputs[customProviderFieldName].SetValue(id)
				require.Nil(t, d.HandleMsg(key))
				require.True(t, d.messageIsError)
				require.Contains(t, d.dialogTitle(), d.message)
			}
			d.inputs[customProviderFieldName].SetValue("new")
			d.inputs[customProviderFieldBaseURL].SetValue("")
			require.Nil(t, d.HandleMsg(key))
			require.Contains(t, d.message, "base URL is required")
			d.inputs[customProviderFieldBaseURL].SetValue("https://example.test")
			d.needsModel = true
			require.Nil(t, d.HandleMsg(key))
			require.Contains(t, d.message, "model ID is required")
			d.inputs[customProviderFieldModelID].SetValue("model")
			want := CustomProviderStateVerifying
			if key.Mod == tea.ModCtrl {
				want = CustomProviderStateSaving
			}
			require.Equal(t, ActionChangeCustomProviderState{want}, d.HandleMsg(key))
			require.Empty(t, ws.calls)
		})
	}
}

func TestCustomProviderKeepsVerifiedDestination(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("CUSTOM_PROVIDER_ENDPOINT", "")
	var requests, secondRequests atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"data":[{"id":"first"}]}`)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondRequests.Add(1)
		fmt.Fprint(w, `{"data":[{"id":"second"}]}`)
	}))
	defer second.Close()
	writeEndpoint := func(endpoint string) string {
		t.Helper()
		data := fmt.Sprintf(`{"env":{"CUSTOM_PROVIDER_ENDPOINT":%q}}`, endpoint)
		require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(data), 0o600))
		return data
	}
	writeEndpoint(first.URL)
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	com := common.DefaultCommon(workspace.NewAppWorkspace(nil, store))
	d, _ := NewCustomProvider(com, store, true, nil)
	d.inputs[customProviderFieldName].SetValue("local")
	d.inputs[customProviderFieldBaseURL].SetValue("$CUSTOM_PROVIDER_ENDPOINT")
	d.inputs[customProviderFieldAPIKey].SetValue("$")
	d.HandleMsg(runWhileDrawing(d, d.verifyConnection()))
	require.Contains(t, d.dialogTitle(), "cannot resolve the submitted key")
	require.NotContains(t, helpKeys(d.ShortHelp()), "ctrl+y")
	require.Nil(t, d.HandleMsg(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}))
	require.Zero(t, requests.Load())

	d.inputs[customProviderFieldAPIKey].SetValue("fixture")
	require.Equal(t, ActionChangeCustomProviderState{CustomProviderStateVerifying}, d.handleSubmit())
	d.HandleMsg(runWhileDrawing(d, d.verifyConnection()))
	require.Equal(t, CustomProviderStateVerified, d.state)
	require.EqualValues(t, 1, requests.Load())
	changed := writeEndpoint(second.URL)
	result := runWhileDrawing(d, d.save()).(customProviderSavedMsg)
	require.ErrorContains(t, result.err, "endpoint for local changed")
	d.HandleMsg(result)
	require.Zero(t, secondRequests.Load())
	require.Zero(t, store.AuthGeneration("local"))
	got, err := os.ReadFile(config.GlobalConfig())
	require.NoError(t, err)
	require.Equal(t, changed, string(got))
	require.Equal(t, ActionChangeCustomProviderState{CustomProviderStateVerifying}, d.handleSubmit())

	require.Equal(t, "$CUSTOM_PROVIDER_ENDPOINT", d.inputs[customProviderFieldBaseURL].Value())
	require.Equal(t, "fixture", d.inputs[customProviderFieldAPIKey].Value())
	d.HandleMsg(runWhileDrawing(d, d.verifyConnection()))
	saved := runWhileDrawing(d, d.save()).(customProviderSavedMsg)
	require.NoError(t, saved.err)
	require.Equal(t, "second", saved.provider.Models[0].ID)
	require.EqualValues(t, 1, requests.Load())
	require.EqualValues(t, 2, secondRequests.Load())
	require.EqualValues(t, 1, store.AuthGeneration("local"))
	require.Equal(t, "$CUSTOM_PROVIDER_ENDPOINT", store.Config().ProviderSetup("local").BaseURL)
}

func TestCustomProviderClosingManualModelLeavesNoStub(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer server.Close()
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	com := common.DefaultCommon(workspace.NewAppWorkspace(nil, store))
	open := func() *CustomProvider {
		t.Helper()
		d, _ := NewCustomProvider(com, store, true, nil)
		d.inputs[customProviderFieldName].SetValue("local")
		d.inputs[customProviderFieldBaseURL].SetValue(server.URL)
		require.NoError(t, d.validate())
		d.HandleMsg(d.verifyConnection()())
		require.Equal(t, CustomProviderStateVerified, d.state)
		require.Nil(t, d.HandleMsg(d.save()()))
		require.True(t, d.needsModel)
		return d
	}
	d := open()
	require.IsType(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEsc}))
	require.NoFileExists(t, config.GlobalConfig())
	require.NoFileExists(t, config.GlobalPrivateConfig())
	require.False(t, store.Config().ProviderSetup("local").Reserved)
	d = open()
	d.inputs[customProviderFieldModelID].SetValue("manual")
	require.Equal(t, ActionChangeCustomProviderState{CustomProviderStateSaving}, d.handleSubmit())
	require.IsType(t, ActionSelectProvider{}, d.HandleMsg(d.save()()))
	require.NotNil(t, store.Config().GetModel("local", "manual"))
	require.Zero(t, store.AuthGeneration("local"))
	require.ErrorContains(t, d.validate(), "already exists")
}

func TestCustomProviderReservesIncompleteEntriesBeforeProbe(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	project := t.TempDir()
	global := `{"providers":{"named":{"name":"Taken"},"disabled":{"disable":false}}}`
	local := `{"providers":{"partial":{"models":[{"id":"manual"}]}}}`
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(global), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := config.Load(project, t.TempDir(), false)
	require.NoError(t, err)
	com := common.DefaultCommon(workspace.NewAppWorkspace(nil, store))
	d, _ := NewCustomProvider(com, store, true, nil)
	d.inputs[customProviderFieldBaseURL].SetValue("https://other.invalid")
	for _, id := range []string{"named", "disabled", "partial"} {
		_, ok := store.Config().Providers.Get(id)
		require.False(t, ok)
		d.inputs[customProviderFieldName].SetValue(id)
		require.Nil(t, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
		require.Contains(t, d.message, "already exists")
	}
}

func TestCustomProviderReservesFailedDiscoveryAndKeepsKeyPrivate(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "0")
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	var probes atomic.Int32
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer old.Close()
	body := fmt.Sprintf(`{"providers":{"taken":{"base_url":%q,"api_key":"old-key"},"private":{"api_key":""},"stub":{"api_key":"preset"}}}`, old.URL)
	require.NoError(t, os.WriteFile(config.GlobalPrivateConfig(), []byte(body), 0o600))
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	require.Positive(t, probes.Load())
	_, ok := store.Config().Providers.Get("taken")
	require.False(t, ok)
	com := common.DefaultCommon(workspace.NewAppWorkspace(nil, store))
	d, _ := NewCustomProvider(com, store, true, nil)
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	d.inputs[customProviderFieldBaseURL].SetValue("https://other.invalid")
	d.inputs[customProviderFieldName].SetValue("taken")
	require.Nil(t, d.HandleMsg(enter))
	require.Contains(t, d.message, "already exists")
	d.inputs[customProviderFieldName].SetValue("stub")
	require.Nil(t, d.HandleMsg(enter))
	require.Contains(t, d.message, "re-enter")
	d.inputs[customProviderFieldName].SetValue("private")
	d.inputs[customProviderFieldAPIKey].SetValue("new-key")
	d.needsModel = true
	d.inputs[customProviderFieldModelID].SetValue("manual")
	require.NoError(t, d.validate())
	d.inputs[customProviderFieldBaseURL].SetValue(old.URL)
	d.HandleMsg(runWhileDrawing(d, d.verifyConnection()))
	require.Equal(t, CustomProviderStateError, d.state)
	require.Contains(t, helpKeys(d.ShortHelp()), "ctrl+y")
	require.Equal(t, ActionChangeCustomProviderState{CustomProviderStateSaving}, d.HandleMsg(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}))
	require.IsType(t, ActionSelectProvider{}, d.HandleMsg(runWhileDrawing(d, d.save())))
	shared, err := os.ReadFile(config.GlobalConfig())
	require.NoError(t, err)
	require.NotContains(t, string(shared), "new-key")
	private, err := os.ReadFile(config.GlobalPrivateConfig())
	require.NoError(t, err)
	require.Contains(t, string(private), "new-key")
	require.Contains(t, string(private), old.URL)
}

// TestCustomProviderValidSubmitStartsVerification pins that a valid
// form probes the endpoint before writing anything, the same order the
// API key dialog uses.
func TestCustomProviderValidSubmitStartsVerification(t *testing.T) {
	t.Parallel()

	ws := &customProviderWorkspace{}
	d := newCustomProviderDialog(t, ws, nil)
	d.inputs[customProviderFieldName].SetValue("my-server")
	d.inputs[customProviderFieldBaseURL].SetValue("https://api.example.com")

	action := d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})

	require.Equal(t, ActionChangeCustomProviderState{State: CustomProviderStateVerifying}, action)
	require.Empty(t, ws.calls, "verification happens before anything is written")
}

func TestCustomProviderSavesProbedConnection(t *testing.T) {
	t.Parallel()

	ws := &customProviderWorkspace{survives: true}
	d := newCustomProviderDialog(t, ws, nil)
	d.inputs[customProviderFieldName].SetValue("My Server")
	d.inputs[customProviderFieldBaseURL].SetValue("https://api.example.com")
	d.inputs[customProviderFieldAPIKey].SetValue("sk-test")
	setCustomProbe(d, true)

	msg := d.save()()

	require.Equal(t, []config.CustomProviderUpdate{{
		Name: "My Server", BaseURL: "https://api.example.com", Key: "sk-test",
		Destination: config.ProviderDestination{ID: "my-server", Type: catwalk.TypeOpenAICompat, BaseURL: "https://api.example.com"},
	}}, ws.calls)

	saved, ok := msg.(customProviderSavedMsg)
	require.True(t, ok)
	require.NoError(t, saved.err)

	action := d.HandleMsg(msg)
	got, ok := action.(ActionSelectProvider)
	require.True(t, ok)
	require.True(t, got.Configured)
	require.Equal(t, catwalk.InferenceProvider("my-server"), got.Provider.ID)
}

// TestCustomProviderMissingModelsAsksForOneThenRetries covers the
// fallback for an endpoint that cannot be auto-discovered: the config
// loader drops any custom provider with zero models, so the form has
// to ask for one by hand instead of reporting a plain save failure.
func TestCustomProviderMissingModelsAsksForOneThenRetries(t *testing.T) {
	t.Parallel()

	enter := tea.KeyPressMsg{Code: tea.KeyEnter}

	ws := &customProviderWorkspace{}
	d := newCustomProviderDialog(t, ws, nil)
	d.inputs[customProviderFieldName].SetValue("my-server")
	d.inputs[customProviderFieldBaseURL].SetValue("https://api.example.com")

	setCustomProbe(d, true)
	msg := d.save()()
	require.Len(t, ws.calls, 1)
	require.Empty(t, ws.calls[0].Key)
	require.Empty(t, ws.calls[0].ModelID)

	action := d.HandleMsg(msg)
	require.Nil(t, action)
	require.Equal(t, CustomProviderStateInitial, d.state)
	require.True(t, d.needsModel)
	require.Equal(t, customProviderFieldModelID, d.focused, "focus moves to the field the user must now fill in")
	require.False(t, d.messageIsError)
	require.Contains(t, d.message, "Enter a model ID")

	// Submitting without a model id is rejected locally, without a
	// second write.
	action = d.HandleMsg(enter)
	require.Nil(t, action)
	require.Contains(t, d.message, "model ID is required")
	require.Len(t, ws.calls, 1, "a local validation failure never reaches the config")

	// A filled-in model id skips straight to saving: the endpoint was
	// already probed once, so re-verifying an unchanged URL would only
	// delay the retry.
	d.inputs[customProviderFieldModelID].SetValue("llama-3.1-70b")
	action = d.HandleMsg(enter)
	require.Equal(t, ActionChangeCustomProviderState{State: CustomProviderStateSaving}, action)

	msg2 := d.save()()
	require.Len(t, ws.calls, 2)
	require.Equal(t, "llama-3.1-70b", ws.calls[1].ModelID)
	saved2, ok := msg2.(customProviderSavedMsg)
	require.True(t, ok)
	require.ErrorIs(t, saved2.err, config.ErrCustomProviderNeedsModel)

	action = d.HandleMsg(msg2)
	cmdAction, ok := action.(ActionCmd)
	require.True(t, ok, "a repeated failure is reported instead of asking a third time")
	require.NotNil(t, cmdAction.Cmd)
}

func TestCustomProviderRetryChecksChangedCredentials(t *testing.T) {
	t.Parallel()
	ws := &customProviderWorkspace{}
	d := newCustomProviderDialog(t, ws, nil)
	d.inputs[customProviderFieldName].SetValue("My Server")
	d.inputs[customProviderFieldBaseURL].SetValue("https://first.example.test")
	d.inputs[customProviderFieldAPIKey].SetValue("fixture")
	setCustomProbe(d, true)
	require.Nil(t, d.HandleMsg(d.save()()))
	d.inputs[customProviderFieldModelID].SetValue("manual")
	d.inputs[customProviderFieldAPIKey].SetValue("")
	verify := ActionChangeCustomProviderState{State: CustomProviderStateVerifying}
	require.Equal(t, verify, d.handleSubmit())
	d.inputs[customProviderFieldAPIKey].SetValue("fixture")
	d.inputs[customProviderFieldBaseURL].SetValue("https://second.example.test")
	require.Equal(t, verify, d.handleSubmit())
	d.inputs[customProviderFieldAPIKey].SetValue("")
	require.Equal(t, verify, d.handleSubmit())
	ws.survives = true
	setCustomProbe(d, true)
	require.IsType(t, ActionSelectProvider{}, d.HandleMsg(d.save()()))
	require.Len(t, ws.calls, 2)
	require.Empty(t, ws.calls[1].Key)
	require.Equal(t, "https://second.example.test", ws.calls[1].BaseURL)
}

func TestCustomProviderSaveErrorIsReported(t *testing.T) {
	t.Parallel()

	ws := &customProviderWorkspace{setErr: errors.New("disk full")}
	d := newCustomProviderDialog(t, ws, nil)
	d.inputs[customProviderFieldName].SetValue("my-server")
	d.inputs[customProviderFieldBaseURL].SetValue("https://api.example.com")

	setCustomProbe(d, true)
	msg := d.save()()
	saved, ok := msg.(customProviderSavedMsg)
	require.True(t, ok)
	require.Error(t, saved.err)

	action := d.HandleMsg(msg)
	cmdAction, ok := action.(ActionCmd)
	require.True(t, ok)
	require.NotNil(t, cmdAction.Cmd)
	require.Equal(t, CustomProviderStateInitial, d.state)
	require.Equal(t, ActionChangeCustomProviderState{CustomProviderStateSaving}, d.handleSubmit())
	d.inputs[customProviderFieldAPIKey].SetValue("replacement")
	require.Equal(t, ActionChangeCustomProviderState{CustomProviderStateVerifying}, d.handleSubmit())
	require.IsType(t, ActionClose{}, d.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEsc}))
}

// TestCustomProviderCursorAccountsForWideRunes verifies that the
// focused field's screen cursor lands past double-width runes (CJK
// text) by their real display width, not by rune count.
func TestCustomProviderCursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	const w, h = 80, 24

	dASCII := newCustomProviderDialog(t, &customProviderWorkspace{}, nil)
	for _, r := range "abc" {
		dASCII.HandleMsg(keyMsg(r))
	}
	scrASCII := uv.NewScreenBuffer(w, h)
	curASCII := dASCII.Draw(scrASCII, image.Rect(0, 0, w, h))
	require.NotNil(t, curASCII)

	dCJK := newCustomProviderDialog(t, &customProviderWorkspace{}, nil)
	dCJK.HandleMsg(tea.PasteMsg{Content: "不好呀"})
	scrCJK := uv.NewScreenBuffer(w, h)
	curCJK := dCJK.Draw(scrCJK, image.Rect(0, 0, w, h))
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}
