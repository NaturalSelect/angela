package dialog

import (
	"image"
	"strconv"
	"testing"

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

// configWorkspace is the least workspace the models dialog needs: the
// config it reads, plus a record of any config field it writes.
type configWorkspace struct {
	workspace.Workspace

	cfg           *config.Config
	writes        int
	pruned        []config.SelectedModel
	yoloSkipMerge bool
}

func (w *configWorkspace) Config() *config.Config { return w.cfg }

func (w *configWorkspace) SetConfigField(config.Scope, string, any) error {
	w.writes++
	return nil
}

func (w *configWorkspace) PruneRecentModels(_ config.Scope, _ config.SlotName, stale []config.SelectedModel) error {
	w.pruned = stale
	return nil
}

// IsInSandbox stubs the sandbox check defaultCommands reads to decide
// whether to offer the /sandbox command; none of these dialogs exercise
// sandbox behavior itself.
func (w *configWorkspace) IsInSandbox() bool { return false }

// PermissionYoloSkipMerge stubs the yolo/merge toggle defaultCommands
// reads to label its command; none of these dialogs exercise permission
// behavior itself.
func (w *configWorkspace) PermissionYoloSkipMerge() bool { return w.yoloSkipMerge }

const (
	globalModelID  = "global-model"
	sessionModelID = "session-model"
	testProviderID = "acme"
)

// modelsConfig builds a config with one provider serving both models and
// main pointed at the global one.
func modelsConfig(t *testing.T, recents ...config.SelectedModel) *config.Config {
	t.Helper()

	providers := csync.NewMap[string, config.ProviderConfig]()
	providers.Set(testProviderID, config.ProviderConfig{
		ID:   testProviderID,
		Name: "Acme",
		Models: []config.ProviderModel{
			{Model: catwalk.Model{ID: globalModelID, Name: "Global Model"}},
			{Model: catwalk.Model{ID: sessionModelID, Name: "Session Model"}},
		},
	})

	cfg := &config.Config{
		Providers: providers,
		Slots: map[config.SlotName]config.SlotDefinition{
			config.SlotMain: {Provider: testProviderID, Model: globalModelID},
		},
	}
	if len(recents) > 0 {
		cfg.RecentModels = map[config.SlotName][]config.SelectedModel{
			config.SlotMain: recents,
		}
	}
	return cfg
}

func newModelsDialog(t *testing.T, ws *configWorkspace, active *workspace.ActiveAgent) *Models {
	t.Helper()
	s := styles.CharmtonePantera()
	return NewModels(&common.Common{Workspace: ws, Styles: &s}, ws, false, active)
}

// newOnboardingModelsDialog builds the dialog as the third onboarding
// step opens it: restricted to the provider picked one step earlier.
func newOnboardingModelsDialog(t *testing.T, ws *configWorkspace) *Models {
	t.Helper()
	s := styles.CharmtonePantera()
	m := NewModels(&common.Common{Workspace: ws, Styles: &s}, ws, true, nil)
	m.SetProviders(catalogFor())
	m.RestrictToProvider(testProviderID)
	return m
}

// typeQuery drives the dialog the way the user does, one key at a time,
// so the custom entry is judged by the same path the TUI takes.
func typeQuery(m *Models, query string) {
	for _, r := range query {
		m.HandleMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// catalogFor mirrors the configured provider as the fetched catalog
// would report it.
func catalogFor() []catwalk.Provider {
	return []catwalk.Provider{{
		ID:   testProviderID,
		Name: "Acme",
		Models: []catwalk.Model{
			{ID: globalModelID, Name: "Global Model"},
			{ID: sessionModelID, Name: "Session Model"},
		},
	}}
}

// selectedModelID reports which model the list opens on.
func selectedModelID(t *testing.T, m *Models) string {
	t.Helper()
	item := m.list.SelectedItem()
	require.NotNil(t, item, "the list must have a selection")
	modelItem, ok := item.(*ModelItem)
	require.True(t, ok)
	return modelItem.model.ID
}

// TestTheListOpensOnTheSessionsModel is B4. The dialog used to read the
// global main slot, so a session pinned to another model opened with the
// global one highlighted — confirming it looked like a no-op while it
// silently moved the session off its own model.
func TestTheListOpensOnTheSessionsModel(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	active := &workspace.ActiveAgent{
		ModelCfg: config.SelectedModel{Provider: testProviderID, Model: sessionModelID},
	}
	m := newModelsDialog(t, ws, active)
	m.SetProviders(catalogFor())

	require.Equal(t, sessionModelID, selectedModelID(t, m))
}

func TestTheListFallsBackToTheGlobalModel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		active *workspace.ActiveAgent
		want   string
	}{
		{
			name:   "the agent is not known yet",
			active: nil,
			want:   globalModelID,
		},
		{
			name: "the session picked a different slot",
			active: &workspace.ActiveAgent{
				SessionModel: config.ModelSelection{Slot: config.SlotChore},
				ModelCfg:     config.SelectedModel{Provider: testProviderID, Model: sessionModelID},
			},
			want: sessionModelID,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := &configWorkspace{cfg: modelsConfig(t)}
			m := newModelsDialog(t, ws, tt.active)
			m.SetProviders(catalogFor())

			require.Equal(t, tt.want, selectedModelID(t, m))
		})
	}
}

// TestTheRecentEntryIsHighlightedForTheSession pins the recents group,
// which decides the selection on its own path.
func TestTheRecentEntryIsHighlightedForTheSession(t *testing.T) {
	t.Parallel()

	recent := config.SelectedModel{Provider: testProviderID, Model: sessionModelID}
	ws := &configWorkspace{cfg: modelsConfig(t, recent)}
	active := &workspace.ActiveAgent{
		ModelCfg: config.SelectedModel{Provider: testProviderID, Model: sessionModelID},
	}
	m := newModelsDialog(t, ws, active)
	m.SetProviders(catalogFor())

	require.Equal(t, sessionModelID, selectedModelID(t, m))
	require.Zero(t, ws.writes, "a resolvable recent must not be pruned")
}

func TestNewModelsForAgent_HasDistinctID(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newModelsDialog(t, ws, nil)
	require.Equal(t, ModelsID, m.ID())

	m = NewModelsForAgent(m.com, ws, AgentModelTarget{AgentID: "reviewer"})
	require.Equal(t, AgentModelModelsID, m.ID())
}

func TestNewModelsForAgent_HighlightsResolvedModel(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	active := &workspace.ActiveAgent{
		ModelCfg: config.SelectedModel{Provider: testProviderID, Model: sessionModelID},
	}
	m := newModelsDialog(t, ws, active)
	m.SetProviders(catalogFor())
	require.Equal(t, sessionModelID, selectedModelID(t, m),
		"the ordinary flow highlights the session's own model")

	m = NewModelsForAgent(m.com, ws, AgentModelTarget{AgentID: "reviewer", Model: active.ModelCfg})
	require.Equal(t, sessionModelID, selectedModelID(t, m))
	m.SetProviders(catalogFor())
	require.Equal(t, sessionModelID, selectedModelID(t, m))
}

func TestNewModelsForAgent_SelectEmitsAgentModelAction(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	model, _ := ws.cfg.ModelForSlot(config.SlotMain)
	m := NewModelsForAgent(common.DefaultCommon(ws), ws, AgentModelTarget{AgentID: "reviewer", Model: model})
	m.SetProviders(catalogFor())

	selected, ok := m.list.SelectedItem().(*ModelItem)
	require.True(t, ok, "the list must have a model highlighted to pick")

	action := m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	resp, ok := action.(ActionSelectAgentModel)
	require.True(t, ok)
	require.Equal(t, "reviewer", resp.AgentID)
	require.Equal(t, selected.SelectedModel(), resp.Model)
	require.Equal(t, selected.prov, resp.Provider)
}

func TestModelsSelectInherited(t *testing.T) {
	t.Parallel()
	for _, agentID := range []string{"", "reviewer"} {
		t.Run("for "+agentID, func(t *testing.T) {
			t.Parallel()
			ws := &configWorkspace{cfg: modelsConfig(t)}
			var m *Models
			if agentID == "" {
				m = newModelsDialog(t, ws, nil)
			} else {
				m = NewModelsForAgent(common.DefaultCommon(ws), ws, AgentModelTarget{AgentID: agentID})
			}
			typeQuery(m, "inherited")
			item, ok := m.list.SelectedItem().(*ModelItem)
			require.True(t, ok)
			require.True(t, item.inherited)
			require.Empty(t, item.Slot())
			require.Equal(t, "inherited", item.ID())
			m.SetProviders(catalogFor())
			require.Equal(t, []string{"inherited"}, visibleModelIDs(m))
			require.False(t, m.isSelectedConfigured())
			require.Nil(t, m.HandleMsg(tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl}))
			require.Equal(t, ActionSelectInheritedModel{AgentID: agentID}, m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
		})
	}
}

func TestModelsHighlightInheritedForTheSelectedScope(t *testing.T) {
	t.Parallel()
	model := config.SelectedModel{Provider: testProviderID, Model: sessionModelID}
	ws := &configWorkspace{cfg: modelsConfig(t, model)}
	active := &workspace.ActiveAgent{
		ModelCfg:   model,
		AgentPicks: map[string]config.ModelSelection{"reviewer": {Inherited: true}},
	}
	m := newModelsDialog(t, ws, active)
	require.Equal(t, sessionModelID, selectedModelID(t, m))
	m = NewModelsForAgent(m.com, ws, AgentModelTarget{AgentID: "reviewer", Model: model, Inherited: true})
	require.Equal(t, "inherited", selectedModelID(t, m))
	m.SetProviders(catalogFor())
	require.Equal(t, "inherited", selectedModelID(t, m))

	active.SessionModel = config.ModelSelection{Inherited: true}
	m = newModelsDialog(t, ws, active)
	m.SetProviders(catalogFor())
	require.Equal(t, "inherited", selectedModelID(t, m))
	m = NewModelsForAgent(m.com, ws, AgentModelTarget{AgentID: "other", Model: model})
	require.Equal(t, sessionModelID, selectedModelID(t, m))
}

func TestModelsKeepEffectiveInheritanceOnConfirm(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"agent", "tree", "session"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			cfg := modelsConfig(t)
			branch := config.Agent{ID: "branch", Mode: config.AgentModeBranch}
			active := &workspace.ActiveAgent{AgentID: branch.ID, ModelCfg: config.SelectedModel{Provider: testProviderID, Model: sessionModelID}}
			inherit := config.ModelSelection{Inherited: true}
			switch source {
			case "agent":
				branch.Model = inherit
			case "tree":
				active.AgentPicks = map[string]config.ModelSelection{branch.ID: inherit}
			case "session":
				active.SessionModel = inherit
			}
			cfg.Agents = map[string]config.Agent{branch.ID: branch}
			ws := &configWorkspace{cfg: cfg}
			m := newModelsDialog(t, ws, active)
			require.Equal(t, "inherited", selectedModelID(t, m))
			m.SetProviders(catalogFor())
			screen := uv.NewScreenBuffer(90, 24)
			m.Draw(screen, image.Rect(0, 0, 90, 24))
			require.Contains(t, ansi.Strip(screen.Render()), source+": acme/session-model")
			require.Equal(t, ActionClose{}, m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
			active.SessionModel = config.ModelSelection{Provider: testProviderID, Model: sessionModelID}
			require.Equal(t, sessionModelID, selectedModelID(t, newModelsDialog(t, ws, active)))
		})
	}
}

func TestModelsShowInheritedOnFirstDraw(t *testing.T) {
	t.Parallel()
	ws := &configWorkspace{cfg: modelsConfig(t)}
	assertVisible := func(m *Models) {
		t.Helper()
		screen := uv.NewScreenBuffer(80, 24)
		m.Draw(screen, image.Rect(0, 0, 80, 24))
		view := ansi.Strip(screen.Render())
		require.Contains(t, view, "Inherit")
		require.Contains(t, view, "inherited")
		require.Equal(t, "inherited", selectedModelID(t, m))
	}

	assertVisible(newModelsDialog(t, ws, &workspace.ActiveAgent{
		SessionModel: config.ModelSelection{Inherited: true},
	}))

	m := NewModelsForAgent(common.DefaultCommon(ws), ws, AgentModelTarget{AgentID: "reviewer", Inherited: true})
	m.SetProviders(longModelCatalog())
	assertVisible(m)
}

func longModelCatalog() []catwalk.Provider {
	catalog := catalogFor()
	for i := range defaultDialogHeight {
		id := "model-" + strconv.Itoa(i)
		catalog[0].Models = append(catalog[0].Models, catwalk.Model{ID: id, Name: id})
	}
	return catalog
}

func TestModelsScrollAfterChangesOnly(t *testing.T) {
	t.Parallel()
	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newModelsDialog(t, ws, &workspace.ActiveAgent{SessionModel: config.ModelSelection{Inherited: true}})
	draw := func(height int) {
		screen := uv.NewScreenBuffer(80, height)
		m.Draw(screen, image.Rect(0, 0, 80, height))
	}
	m.SetProviders(longModelCatalog())
	draw(4)
	require.Zero(t, m.list.Height())
	draw(24)
	require.True(t, m.list.SelectedItemInView())
	require.Equal(t, "inherited", selectedModelID(t, m))

	// NOTE: A redraw alone must not scroll back to the selected row.
	m.list.ScrollToTop()
	draw(24)
	require.True(t, m.list.AtTop())
	m.SetProviders(longModelCatalog())
	draw(24)
	require.True(t, m.list.SelectedItemInView(), "a new catalog must reveal the selection")
	draw(16)
	require.True(t, m.list.SelectedItemInView(), "a resize must reveal the selection")

	m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	draw(16)
	require.Equal(t, globalModelID, selectedModelID(t, m))
	require.True(t, m.list.SelectedItemInView())
	m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	draw(16)
	require.Equal(t, "inherited", selectedModelID(t, m))
	require.True(t, m.list.SelectedItemInView())
	typeQuery(m, "session")
	draw(16)
	require.True(t, m.list.AtTop())
	require.Equal(t, sessionModelID, selectedModelID(t, m))
}

func TestModelsImageInheritanceNamesTheDefault(t *testing.T) {
	t.Parallel()
	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := NewModelsForAgent(common.DefaultCommon(ws), ws, AgentModelTarget{AgentID: config.AgentImage, Inherited: true})
	m.SetProviders(catalogFor())
	screen := uv.NewScreenBuffer(80, 24)
	m.Draw(screen, image.Rect(0, 0, 80, 24))
	require.Contains(t, ansi.Strip(screen.Render()), "OpenAI image default")
	require.Equal(t, ActionSelectInheritedModel{AgentID: config.AgentImage}, m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
}

func TestOnboardingDoesNotOfferInherited(t *testing.T) {
	t.Parallel()
	ws := &configWorkspace{cfg: modelsConfig(t)}
	s := styles.CharmtonePantera()
	m := NewModels(&common.Common{Workspace: ws, Styles: &s}, ws, true, nil)
	m.SetProviders(catalogFor())
	require.NotContains(t, visibleModelIDs(m), "inherited")
}

// TestOpeningTheDialogLoadsNoCatalog is B5. Listing providers can block
// for as long as a catalog refresh takes, and construction runs on the
// Update goroutine.
func TestOpeningTheDialogLoadsNoCatalog(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newModelsDialog(t, ws, nil)

	require.Empty(t, m.providers, "the catalog must arrive through InitialCmd")
	require.False(t, m.catalogLoaded)
	require.NotNil(t, m.InitialCmd(), "the dialog must ask for the catalog")
	// The configured provider still shows, so the dialog is usable
	// before the catalog lands.
	require.Positive(t, m.list.Len())
}

// TestRecentsSurviveAnUnloadedCatalog is the safety half of B5: with no
// catalog yet, nothing resolves, and pruning against that would wipe
// every recent entry the user has.
func TestRecentsSurviveAnUnloadedCatalog(t *testing.T) {
	t.Parallel()

	recents := []config.SelectedModel{
		{Provider: testProviderID, Model: sessionModelID},
		{Provider: "gone", Model: "vanished"},
	}
	ws := &configWorkspace{cfg: modelsConfig(t, recents...)}
	m := newModelsDialog(t, ws, nil)

	require.Nil(t, m.staleRecents, "recents must not be judged against an empty catalog")
	require.Nil(t, m.pruneRecentsCmd())
}

// TestEveryRecentGoingStaleStillClearsTheConfig is B9. A fully stale
// list is the one case where every entry needs removing; it used to be
// indistinguishable from "nothing changed", so the dead list stayed in
// the config file forever.
func TestEveryRecentGoingStaleStillClearsTheConfig(t *testing.T) {
	t.Parallel()

	recents := []config.SelectedModel{
		{Provider: "gone", Model: "vanished"},
		{Provider: "also-gone", Model: "also-vanished"},
	}
	ws := &configWorkspace{cfg: modelsConfig(t, recents...)}
	m := newModelsDialog(t, ws, nil)

	cmd := m.SetProviders(catalogFor())
	require.NotNil(t, cmd, "a fully stale list must still be pruned")
	require.Equal(t, recents, m.staleRecents, "every entry is stale")

	cmd()
	require.Equal(t, recents, ws.pruned)
}

// TestAnUnresolvableRecentIsPrunedOnceTheCatalogLands pins that pruning
// still happens — just not before there is something to judge against.
func TestAnUnresolvableRecentIsPrunedOnceTheCatalogLands(t *testing.T) {
	t.Parallel()

	recents := []config.SelectedModel{
		{Provider: testProviderID, Model: sessionModelID},
		{Provider: "gone", Model: "vanished"},
	}
	ws := &configWorkspace{cfg: modelsConfig(t, recents...)}
	m := newModelsDialog(t, ws, nil)

	cmd := m.SetProviders(catalogFor())
	require.NotNil(t, cmd, "the unresolvable entry must be pruned")
	cmd()
	require.Equal(t, []config.SelectedModel{{Provider: "gone", Model: "vanished"}}, ws.pruned,
		"only the dead entry may be named, never the surviving list")
}

// TestPruningNamesTheDeadEntriesNotTheSurvivors is B6. Pruning used to
// overwrite the whole recent-models field with a list computed when the
// catalog landed, so a model picked in that window was erased. Naming
// the dead entries lets the store filter the live list instead.
func TestPruningNamesTheDeadEntriesNotTheSurvivors(t *testing.T) {
	t.Parallel()

	dead := config.SelectedModel{Provider: "gone", Model: "vanished"}
	recents := []config.SelectedModel{
		{Provider: testProviderID, Model: sessionModelID},
		dead,
	}
	ws := &configWorkspace{cfg: modelsConfig(t, recents...)}
	m := newModelsDialog(t, ws, nil)

	cmd := m.SetProviders(catalogFor())
	require.NotNil(t, cmd)
	cmd()

	require.Equal(t, []config.SelectedModel{dead}, ws.pruned)
	require.Zero(t, ws.writes, "pruning must not go through a whole-field write")
}

// visibleModelIDs reports the model rows currently in the list, skipping
// group headers and spacers.
func visibleModelIDs(m *Models) []string {
	var ids []string
	for i := range m.list.List.Len() {
		if item, ok := m.list.ItemAt(i).(*ModelItem); ok {
			ids = append(ids, item.model.ID)
		}
	}
	return ids
}

// TestTheCatalogLandingKeepsTheTypedFilter is B5. The catalog is fetched
// asynchronously, so it can arrive after the user has started typing;
// installing it used to rebuild the list unfiltered, flashing every
// model back on screen until the next keystroke.
func TestTheCatalogLandingKeepsTheTypedFilter(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newModelsDialog(t, ws, nil)

	m.list.SetFilter("session")
	require.Equal(t, []string{sessionModelID}, visibleModelIDs(m),
		"the filter must narrow the list before the catalog lands")

	m.SetProviders(catalogFor())
	require.Equal(t, []string{sessionModelID}, visibleModelIDs(m),
		"the catalog landing must not drop the typed filter")
}

func TestModelsCatalogKeepsNavigatedSelection(t *testing.T) {
	t.Parallel()
	for _, query := range []string{"model", ""} {
		t.Run("filter="+query, func(t *testing.T) {
			t.Parallel()
			m := newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, nil)
			typeQuery(m, query)
			require.Equal(t, globalModelID, selectedModelID(t, m))
			m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown})
			require.Equal(t, sessionModelID, selectedModelID(t, m))

			// NOTE: Model IDs can repeat across providers.
			catalog := twoProviderCatalog()
			catalog[1].Models[0].ID = sessionModelID
			m.SetProviders([]catwalk.Provider{catalog[1], catalog[0]})
			action, ok := m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionSelectModel)
			require.True(t, ok)
			require.Equal(t, config.SelectedModel{Provider: testProviderID, Model: sessionModelID}, action.Model)
		})
	}
}

func TestModelsCatalogSelectsSessionModelWhenAvailable(t *testing.T) {
	t.Parallel()
	active := &workspace.ActiveAgent{ModelCfg: config.SelectedModel{Provider: otherProviderID, Model: otherModelID}}
	m := newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, active)
	m.SetProviders(twoProviderCatalog())
	require.Equal(t, otherModelID, selectedModelID(t, m))
	m.SetProviders(catalogFor())
	require.Equal(t, globalModelID, selectedModelID(t, m), "the old row index now points to inheritance")
}

func TestModelsCatalogKeepsNavigatedInheritance(t *testing.T) {
	t.Parallel()
	m := newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, nil)
	m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	require.Equal(t, "inherited", selectedModelID(t, m))
	m.SetProviders(twoProviderCatalog())
	require.Equal(t, ActionSelectInheritedModel{}, m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}))
}

func TestModelsCatalogFallsBackWhenSelectionNoLongerMatches(t *testing.T) {
	t.Parallel()
	m := newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, nil)
	m.SetProviders(twoProviderCatalog())
	typeQuery(m, "model")
	m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	require.Equal(t, otherModelID, selectedModelID(t, m))

	catalog := twoProviderCatalog()
	catalog[1].Models[0].Name = "Other"
	m.SetProviders(catalog)
	require.Equal(t, []string{globalModelID, sessionModelID}, visibleModelIDs(m))
	require.Equal(t, globalModelID, selectedModelID(t, m))
}

func TestModelsFilterEditSelectsFirstMatch(t *testing.T) {
	t.Parallel()
	m := newModelsDialog(t, &configWorkspace{cfg: modelsConfig(t)}, nil)
	typeQuery(m, "mode")
	m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	require.Equal(t, sessionModelID, selectedModelID(t, m))
	typeQuery(m, "l")
	require.Equal(t, globalModelID, selectedModelID(t, m))
}

const (
	otherProviderID = "globex"
	otherModelID    = "globex-model"
)

// twoProviderCatalog adds a second provider, so restricting the list has
// something to exclude.
func twoProviderCatalog() []catwalk.Provider {
	return append(catalogFor(), catwalk.Provider{
		ID:     otherProviderID,
		Name:   "Globex",
		Models: []catwalk.Model{{ID: otherModelID, Name: "Globex Model"}},
	})
}

// TestRestrictToProviderHidesEveryOtherProvider pins the third
// onboarding step: the provider is already settled by then, so listing
// the others invites the user to contradict their own earlier choice.
func TestRestrictToProviderHidesEveryOtherProvider(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newModelsDialog(t, ws, nil)
	m.SetProviders(twoProviderCatalog())

	require.Equal(t, []string{globalModelID, sessionModelID, otherModelID, "inherited"}, visibleModelIDs(m),
		"an unrestricted list keeps every provider")

	m.RestrictToProvider(testProviderID)
	require.Equal(t, []string{globalModelID, sessionModelID}, visibleModelIDs(m))
}

// TestRestrictToProviderDropsRecents covers the leak the group would
// otherwise open: recents span providers, so they smuggle rows past the
// restriction.
func TestRestrictToProviderDropsRecents(t *testing.T) {
	t.Parallel()

	recent := config.SelectedModel{Provider: otherProviderID, Model: otherModelID}
	ws := &configWorkspace{cfg: modelsConfig(t, recent)}
	m := newModelsDialog(t, ws, nil)
	m.SetProviders(twoProviderCatalog())

	require.Contains(t, visibleModelIDs(m), otherModelID)

	m.RestrictToProvider(testProviderID)
	require.Equal(t, []string{globalModelID, sessionModelID}, visibleModelIDs(m),
		"a recent from another provider must not survive the restriction")
}

// TestARestrictedListNeverPrunesRecents follows the onboarding order:
// the restriction is applied before the catalog lands. Judging recents
// against a one-provider view would call every other provider's entry
// dead and delete it.
func TestARestrictedListNeverPrunesRecents(t *testing.T) {
	t.Parallel()

	recent := config.SelectedModel{Provider: otherProviderID, Model: otherModelID}
	ws := &configWorkspace{cfg: modelsConfig(t, recent)}
	m := newModelsDialog(t, ws, nil)
	m.RestrictToProvider(testProviderID)

	require.Nil(t, m.SetProviders(twoProviderCatalog()), "a restricted view must not prune")
	require.Nil(t, m.staleRecents)
	require.Empty(t, ws.pruned)
}

const typedModelID = "acme-experimental-2"

// TestATypedModelIDBecomesSelectable is the whole point of the custom
// entry: the catalog is never complete, and a filter that matches
// nothing used to leave the user with no selection and no way forward.
func TestATypedModelIDBecomesSelectable(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newOnboardingModelsDialog(t, ws)

	typeQuery(m, typedModelID)

	require.Equal(t, []string{typedModelID}, visibleModelIDs(m))
	require.Equal(t, typedModelID, selectedModelID(t, m))
}

// TestConfirmingATypedModelCarriesItsID checks the pick that leaves the
// dialog, not just the row that is drawn.
func TestConfirmingATypedModelCarriesItsID(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newOnboardingModelsDialog(t, ws)

	typeQuery(m, typedModelID)
	action, ok := m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionSelectModel)

	require.True(t, ok, "confirming a typed model must emit a pick")
	require.Equal(t, typedModelID, action.Model.Model)
	require.Equal(t, testProviderID, action.Model.Provider)
}

// TestATypedQueryThatMatchesIsNotOfferedAsCustom keeps a real catalog
// row from being shadowed by an identical hand-typed one.
func TestATypedQueryThatMatchesIsNotOfferedAsCustom(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newOnboardingModelsDialog(t, ws)

	typeQuery(m, "Global Model")

	require.Equal(t, []string{globalModelID}, visibleModelIDs(m))
	require.Nil(t, m.list.Custom())
}

// TestAnExactModelIDStillReachesTheModel covers the seam between the two
// mechanisms: the list filters on model names, so typing an exact ID
// matches no row. The custom entry is what keeps that from being a dead
// end, and the pick it emits carries the real ID.
func TestAnExactModelIDStillReachesTheModel(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newOnboardingModelsDialog(t, ws)

	typeQuery(m, globalModelID)

	require.Equal(t, []string{globalModelID}, visibleModelIDs(m))
	action, ok := m.HandleMsg(tea.KeyPressMsg{Code: tea.KeyEnter}).(ActionSelectModel)
	require.True(t, ok)
	require.Equal(t, globalModelID, action.Model.Model)
}

// TestTheCustomEntryIsOnboardingOnly guards the reason it is gated:
// nothing outside onboarding registers the model under its provider, and
// an unregistered model does not survive a config reload.
func TestTheCustomEntryIsOnboardingOnly(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newModelsDialog(t, ws, nil)
	m.SetProviders(catalogFor())
	m.RestrictToProvider(testProviderID)

	typeQuery(m, typedModelID)

	require.Nil(t, m.list.Custom())
	require.Empty(t, visibleModelIDs(m))
}

// TestTheCatalogLandingRetiresACustomEntry covers the async seam: the
// catalog arrives after the user has typed, and may well offer the very
// model the custom entry was standing in for.
func TestTheCatalogLandingRetiresACustomEntry(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	s := styles.CharmtonePantera()
	m := NewModels(&common.Common{Workspace: ws, Styles: &s}, ws, true, nil)
	m.RestrictToProvider(testProviderID)

	typeQuery(m, "Late Model")
	require.NotNil(t, m.list.Custom(), "an unmatched query stands in until the catalog lands")

	m.SetProviders([]catwalk.Provider{{
		ID:     testProviderID,
		Name:   "Acme",
		Models: []catwalk.Model{{ID: otherModelID, Name: "Late Model"}},
	}})

	require.Nil(t, m.list.Custom(), "the catalog entry supersedes the stand-in")
	require.Equal(t, []string{otherModelID}, visibleModelIDs(m))
}

// TestTheCustomEntryActuallyDraws closes the gap between "the item is in
// the list" and "the user can see it": the custom row is appended after
// every group, where the list's height and scroll geometry decide
// whether it lands on screen at all.
func TestTheCustomEntryActuallyDraws(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}
	m := newOnboardingModelsDialog(t, ws)
	typeQuery(m, typedModelID)

	const w, h = 80, 24
	scr := uv.NewScreenBuffer(w, h)
	m.Draw(scr, image.Rect(0, 0, w, h))

	view := ansi.Strip(scr.Render())
	require.Contains(t, view, typedModelID, "the typed model must be visible")
	require.Contains(t, view, customModelGroupTitle, "the custom group header must be visible")
}

// TestModelsCursorAccountsForWideRunes verifies the filter input's
// screen cursor lands past double-width runes (CJK text) by their
// real display width, not by rune count.
func TestModelsCursorAccountsForWideRunes(t *testing.T) {
	t.Parallel()

	ws := &configWorkspace{cfg: modelsConfig(t)}

	mASCII := newModelsDialog(t, ws, nil)
	for _, r := range "abc" {
		mASCII.HandleMsg(keyMsg(r))
	}
	curASCII := mASCII.Cursor()
	require.NotNil(t, curASCII)

	mCJK := newModelsDialog(t, ws, nil)
	for _, r := range "不好呀" {
		mCJK.HandleMsg(keyMsg(r))
	}
	curCJK := mCJK.Cursor()
	require.NotNil(t, curCJK)

	require.Equal(t, curASCII.X+3, curCJK.X,
		"three double-width runes should land the cursor 3 columns further right than three single-width runes")
}
