package model

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/imagegen"
	"github.com/NaturalSelect/angela/internal/stringext"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// transparentToggledMsg carries the persisted transparency setting back
// to Update. The command must not apply it directly: Draw reads
// isTransparent on every frame, so writing it from a command races the
// render loop.
type transparentToggledMsg struct{ on bool }

// toggleTransparentCmd flips the global transparent-background option
// and persists it, reporting the new value for Update to apply.
func (m *UI) toggleTransparentCmd() tea.Cmd {
	return func() tea.Msg {
		cfg := m.com.Config()
		if cfg == nil {
			return util.ReportError(errors.New("configuration not found"))()
		}
		isTransparent := cfg.Options != nil && cfg.Options.TUI.Transparent != nil && *cfg.Options.TUI.Transparent
		newValue := !isTransparent
		if err := m.com.Workspace.SetConfigField(config.ScopeGlobal, "options.tui.transparent", newValue); err != nil {
			return util.ReportError(err)()
		}
		return transparentToggledMsg{on: newValue}
	}
}

// summaryDisplayToggledMsg carries the persisted summary display setting
// back to Update, which owns the chat and is the only place to change it.
type summaryDisplayToggledMsg struct{ show bool }

// toggleSummaryDisplayCmd persists options.tui.show_summary and reports it
// for Update to apply. The caller passes the new value because only Update
// may read the chat's current state.
func (m *UI) toggleSummaryDisplayCmd(show bool) tea.Cmd {
	return func() tea.Msg {
		if err := m.com.Workspace.SetConfigField(config.ScopeGlobal, "options.tui.show_summary", show); err != nil {
			return util.ReportError(err)()
		}
		return summaryDisplayToggledMsg{show: show}
	}
}

type translationToggledMsg struct{}

// NOTE: Apply the runtime override off-thread as it may wait on a reload.
func (m *UI) toggleTranslationCmd(show bool) tea.Cmd {
	ws := m.com.Workspace
	return func() tea.Msg {
		if err := ws.SetTranslationEnabled(show); err != nil {
			return util.NewErrorMsg(err)
		}
		return translationToggledMsg{}
	}
}

// toggleThinkingCmd flips the thinking flag on the active agent
// instance: the session's, or — with no session yet — the landing
// screen's draft, which the first message turns into the session's.
// The flag lives on that instance, so it takes effect from the next
// turn and leaves every other session alone.
func (m *UI) toggleThinkingCmd() tea.Cmd {
	sessionID := m.currentSessionID()
	return m.refreshActiveAgentCmd(func() tea.Msg {
		// The flip happens under the instance's lock rather than here:
		// two clients toggling from the same cached value would both
		// write the same absolute result, and the second flip would
		// not cancel the first.
		edit := config.ActiveAgentEdit{ToggleThink: true}
		active, err := m.com.Workspace.AgentEditActive(context.Background(), sessionID, edit)
		if err != nil {
			return util.ReportError(err)()
		}
		status := "disabled"
		if active.Think {
			status = "enabled"
		}
		return util.NewInfoMsg("Thinking mode " + status)
	})
}

// handleSelectAgent points the active agent at the chosen primary
// agent: the session's instance, or — with no session yet — the
// landing screen's draft, which the first message turns into the
// session's. The switch takes effect from the next turn; a turn
// already streaming keeps the agent it started on.
func (m *UI) handleSelectAgent(msg dialog.ActionSelectAgent) tea.Cmd {
	m.dialog.CloseDialog(dialog.AgentsID)
	if active := m.activeAgent(); active != nil && active.AgentID == msg.AgentID {
		return nil
	}

	agentID := msg.AgentID
	sessionID := m.currentSessionID()
	return m.refreshActiveAgentCmd(func() tea.Msg {
		edit := config.ActiveAgentEdit{Agent: agentID}
		if _, err := m.com.Workspace.AgentEditActive(context.Background(), sessionID, edit); err != nil {
			return util.ReportError(err)()
		}
		return util.NewInfoMsg(agentSetMessage(m.com.Workspace.Config(), agentID))
	})
}

// agentSetMessage names the agent a pick just set, the same way
// variantSetMessage does for a preset. cfg is nil in tests that never
// stub Config(), so it is treated the same as an agent with no
// configured display name.
func agentSetMessage(cfg *config.Config, agentID string) string {
	return "Agent set to " + agentDisplayName(cfg, agentID)
}

func agentDisplayName(cfg *config.Config, agentID string) string {
	if cfg == nil {
		return agentID
	}
	return cmp.Or(cfg.Agents[agentID].Name, agentID)
}

type modelEditTarget struct {
	sessionID  string
	generation uint64
}

type modelEditResultMsg struct {
	modelEditTarget
	toast  util.InfoMsg
	notice string
}

func (m *UI) modelEditTarget() modelEditTarget {
	target := modelEditTarget{sessionID: m.currentSessionID()}
	if m.control.applying != nil {
		target.generation = m.control.generation
	}
	return target
}

// NOTE: Host errors can include credentials. Share only explicit summaries.
func (target modelEditTarget) result(toast util.InfoMsg, notice string) tea.Msg {
	if target.generation == 0 {
		return toast
	}
	return modelEditResultMsg{modelEditTarget: target, toast: toast, notice: notice}
}

func (target modelEditTarget) failed(err error) tea.Msg {
	return target.result(util.NewErrorMsg(err), "Could not confirm the model change. Check the host.")
}

// handleSelectVariants points the active agent's model at a variant
// stack: the session's instance, or — with no session yet — the landing
// screen's draft, which the first message turns into the session's. Either way
// the stack lives on that instance and takes effect from the next
// turn, never touching the global config.
func (m *UI) handleSelectVariants(variants config.VariantStack) tea.Cmd {
	m.dialog.CloseDialog(dialog.StackVariantsID)
	m.dialog.CloseDialog(dialog.VariantsID)
	active := m.activeAgent()
	if active != nil && active.Variants.Equal(variants) {
		return nil
	}
	if active == nil {
		return util.ReportWarn("The agent is still starting up.")
	}

	target := m.modelEditTarget()
	ws := m.com.Workspace
	return m.refreshActiveAgentCmd(func() tea.Msg {
		edit := config.ActiveAgentEdit{Variant: &variants}
		if _, err := ws.AgentEditActive(context.Background(), target.sessionID, edit); err != nil {
			return target.failed(err)
		}
		return target.result(util.NewInfoMsg(variantSetMessage(variants)), "Model parameters saved for the next turn.")
	})
}

// variantSetMessage names what the user just selected. The baseline has
// no name of its own, so it is described rather than quoted.
func variantSetMessage(variants config.VariantStack) string {
	switch len(variants) {
	case 0:
		return "Using the model's baseline parameters"
	case 1:
		return "Variant set to " + variants[0]
	}
	return "Variants set to " + variants.String()
}

// cycleVariant steps the reasoning level of the stack in effect,
// wrapping through none. Cycling is what makes a variant cheap to reach
// mid-task, so it deliberately skips the dialog.
func (m *UI) cycleVariant() tea.Cmd {
	active := m.activeAgent()
	if active == nil {
		return util.ReportWarn("The agent is still starting up.")
	}
	if len(active.CatwalkCfg.VariantNames()) == 0 {
		return util.ReportWarn("This model offers no variants.")
	}
	return m.handleSelectVariants(nextVariantStack(active.CatwalkCfg, active.Variants))
}

// nextVariantStack is the stack ctrl+e moves to. On a model with
// reasoning levels only the level rotates, so the other variants of
// the stack survive the keypress. Without levels there is nothing to
// separate, and the keypress steps through the single variants.
func nextVariantStack(model config.ProviderModel, stack config.VariantStack) config.VariantStack {
	levels := model.ReasoningLevels
	if len(levels) == 0 {
		choices := append([]string{""}, model.VariantNames()...)
		current := max(0, slices.Index(choices, stack.String()))
		return config.VariantStack{choices[(current+1)%len(choices)]}.Normalize()
	}

	isLevel := func(name string) bool { return slices.Contains(levels, name) }
	current := ""
	for _, name := range stack {
		if isLevel(name) {
			current = name
		}
	}
	choices := append([]string{""}, levels...)
	next := choices[(slices.Index(choices, current)+1)%len(choices)]

	// NOTE: The new level goes last so it outranks every other variant
	// of the stack and the keypress always shows an effect.
	out := slices.DeleteFunc(slices.Clone(stack), isLevel)
	if next != "" {
		out = append(out, next)
	}
	return out
}

// openVariantsDialog opens the variant picker for the active agent's
// model: the session's, or — with no session yet — the landing
// screen's draft, the same instance handleSelectVariants applies the
// pick through.
func (m *UI) openVariantsDialog() tea.Cmd {
	if m.dialog.ContainsDialog(dialog.VariantsID) {
		m.dialog.BringToFront(dialog.VariantsID)
		return nil
	}
	active := m.activeAgent()
	if active == nil {
		return util.ReportWarn("The agent is still starting up.")
	}
	if len(active.CatwalkCfg.VariantNames()) == 0 {
		return util.ReportWarn("This model offers no variants.")
	}

	variantsDialog, err := dialog.NewVariants(m.com, active.CatwalkCfg, active.Variants)
	if err != nil {
		return util.ReportError(err)
	}

	m.dialog.OpenDialog(variantsDialog)
	return nil
}

// modelSwitchedMsg reports that a session-scoped model switch landed,
// carrying what Update needs to show the toast and, when the new
// model offers presets, follow up with the picker. The dialog opens
// only from here, once the switch is confirmed durable: opening it
// eagerly would let a pick race the edit and then get silently reset
// by the edit's own arrival, since a real model move always drops
// whatever preset was picked before it.
type modelSwitchedMsg struct {
	sessionID string
	toast     tea.Msg
	model     config.ProviderModel
	current   config.VariantStack
}

// handleSelectModel performs the model selection after any provider
// pre-checks have completed.
func (m *UI) handleSelectModel(msg dialog.ActionSelectModel) tea.Cmd {
	var cmds []tea.Cmd

	// The onboarding credential step carries no model — the provider
	// dialog had none to hand it. Arriving here from that step means
	// auth just succeeded, so move on to the model list rather than
	// persisting a blank pick and starting the agent on it.
	if m.state == uiOnboarding && m.onboarding.step == onboardingStepAuth {
		return m.openOnboardingStep(onboardingStepModel)
	}

	cfg := m.com.Config()
	if cfg == nil {
		return util.ReportError(errors.New("configuration not found"))
	}

	isOnboarding := m.state == uiOnboarding
	if m.control.applying != nil {
		if msg.ReAuthenticate || dialog.RemoteModelUnavailableReason(cfg, "", msg.Model) != "" {
			return nil
		}
	} else if _, configured := cfg.Providers.Get(msg.Model.Provider); !configured || msg.ReAuthenticate {
		// NOTE: Successful Copilot import replays this action with fresh config.
		m.dialog.CloseDialog(dialog.ModelsID)
		if msg.ReAuthenticate && !isOnboarding {
			return m.openAuthenticationDialog(msg.Provider, dialog.ActionReAuthenticated{})
		}
		msg.ReAuthenticate = false
		return m.openAuthenticationDialog(msg.Provider, msg)
	}

	// The onboarding pick is not final: its parameters, and for a
	// hand-typed model its very existence in the catalog, are settled by
	// the configuration step. This sits after the credential branch so
	// an unconfigured provider still authenticates first and re-enters
	// here once it succeeds.
	if isOnboarding && m.onboarding.step == onboardingStepModel {
		m.onboarding.model = msg.Model
		m.onboarding.catwalkModel = config.ProviderModel{}
		if catwalkModel := cfg.GetModel(msg.Model.Provider, msg.Model.Model); catwalkModel != nil {
			m.onboarding.catwalkModel = *catwalkModel
		}
		return m.openOnboardingStep(onboardingStepModelConfig)
	}

	modelType := stringext.Capitalize(string(msg.ModelType))
	modelName := msg.Model.Model
	if catwalkModel := cfg.GetModel(msg.Model.Provider, msg.Model.Model); catwalkModel != nil && catwalkModel.Name != "" {
		modelName = catwalkModel.Name
	}
	changed := util.NewInfoMsg(fmt.Sprintf("%s model changed to %s", modelType, modelName))

	// NOTE: Only onboarding writes the global default.
	if isOnboarding {
		cmds = append(cmds, m.refreshActiveAgentCmd(
			m.applyOnboardingPickCmd(msg.ModelType, msg.Model, util.CmdHandler(changed)),
		))
	} else {
		target := m.modelEditTarget()
		ws := m.com.Workspace
		editCmd := func() tea.Msg {
			edit := config.ActiveAgentEdit{Model: &msg.Model}
			active, err := ws.AgentEditActive(context.Background(), target.sessionID, edit)
			if err != nil {
				return target.failed(err)
			}
			toast := changed
			notice := "Model selected for the next turn."
			if !active.SessionModel.HasSource() &&
				active.ModelCfg.Provider == msg.Model.Provider && active.ModelCfg.Model == msg.Model.Model {
				source := "the agent's configuration"
				tree := active.AgentPicks[active.AgentID]
				if tree.Provider == msg.Model.Provider && tree.Model == msg.Model.Model {
					source = "the session tree"
				}
				name := cmp.Or(active.CatwalkCfg.Name, active.ModelCfg.Model)
				toast = util.NewInfoMsg(fmt.Sprintf("Already using %s. This session still follows %s", name, source))
				notice = "Already using this model. This session still follows " + source + "."
			}
			return modelSwitchedMsg{
				sessionID: target.sessionID,
				toast:     target.result(toast, notice),
				model:     active.CatwalkCfg,
				current:   active.Variants,
			}
		}
		cmds = append(cmds, m.refreshActiveAgentCmd(tea.Sequence(
			m.recordRecentModelCmd(msg.ModelType, msg.Model),
			editCmd,
		)))
	}

	m.dialog.CloseDialog(dialog.APIKeyInputID)
	m.dialog.CloseDialog(dialog.OAuthID)
	m.dialog.CloseDialog(dialog.ModelsID)

	if isOnboarding {
		m.setState(uiLanding, uiFocusEditor)
	}

	return tea.Batch(cmds...)
}

// handleConfigureModel finishes onboarding once the model's parameters
// are settled: it registers the model, persists the pick, and starts the
// agent on it.
func (m *UI) handleConfigureModel(msg dialog.ActionConfigureModel) tea.Cmd {
	m.closeOnboardingDialogs()
	m.setState(uiLanding, uiFocusEditor)

	done := func() tea.Msg {
		name := cmp.Or(msg.Catwalk.Name, msg.Model.Model)
		return util.NewInfoMsg(fmt.Sprintf("%s model changed to %s",
			stringext.Capitalize(string(msg.ModelType)), name))
	}
	return m.refreshActiveAgentCmd(m.applyOnboardingModelCmd(msg, done))
}

// applyOnboardingModelCmd registers the model under its provider, saves
// it as the preference, and starts the agent.
//
// The steps live in one command because each depends on the one before
// having succeeded, and their order is load-bearing: a model absent from
// the provider's list does not resolve, so registering it last would
// leave both the preference write and the agent start falling back to
// the default model.
func (m *UI) applyOnboardingModelCmd(msg dialog.ActionConfigureModel, done func() tea.Msg) tea.Cmd {
	return func() tea.Msg {
		if err := m.com.Workspace.UpsertProviderModel(config.ScopeGlobal, msg.Model.Provider, msg.Catwalk); err != nil {
			return util.ReportError(err)()
		}
		if err := m.com.Workspace.UpdatePreferredModel(config.ScopeGlobal, msg.ModelType, msg.Model); err != nil {
			return util.ReportError(err)()
		}
		if err := m.com.Workspace.InitCoderAgent(context.TODO()); err != nil {
			return util.ReportError(err)()
		}
		return done()
	}
}

// applyOnboardingPickCmd persists the model onboarding just picked as
// the initial global default and starts the agent on it. Onboarding
// is the only path left that ever writes to the on-disk config: it
// runs before any session or resolved config exists yet to edit in
// memory, so bootstrapping the config by writing it is the only
// option. The steps live in one command because each depends on the
// one before having succeeded: tea.Sequence would run them all even
// after a failure, and tea.Batch would run them concurrently.
func (m *UI) applyOnboardingPickCmd(
	name config.SlotName,
	model config.SelectedModel,
	done func() tea.Msg,
) tea.Cmd {
	return func() tea.Msg {
		if err := m.com.Workspace.UpdatePreferredModel(config.ScopeGlobal, name, model); err != nil {
			return util.ReportError(err)()
		}
		if err := m.com.Workspace.InitCoderAgent(context.TODO()); err != nil {
			return util.ReportError(err)()
		}
		return done()
	}
}

// recordRecentModelCmd records a model in the global "recently used"
// list. The pick itself may be session-scoped, but recents feed the
// dialog for every session: recording changes no session's resolution,
// and omitting it would hide the model the user just picked.
func (m *UI) recordRecentModelCmd(name config.SlotName, model config.SelectedModel) tea.Cmd {
	ws := m.com.Workspace
	return func() tea.Msg {
		if err := ws.RecordRecentModel(config.ScopeGlobal, name, model); err != nil {
			return util.ReportError(err)()
		}
		return nil
	}
}

// NOTE: Session overrides only affect the target through inheritance.
func agentModelDialogTarget(cfg *config.Config, agentID string, host *workspace.ActiveAgent) (dialog.AgentModelTarget, bool) {
	agent, ok := cfg.Agents[agentID]
	if !ok || !dialog.IsAgentModelTarget(agent) {
		return dialog.AgentModelTarget{}, false
	}
	var dispatcher config.ActiveAgent
	if host != nil {
		dispatcher.Model = host.ModelCfg
		dispatcher.Think = host.Think
		dispatcher.AgentPicks = host.AgentPicks
	}
	selection := cfg.SelectionFor(agent, dispatcher.AgentPicks, config.ModelSelection{})
	if agentID == config.AgentImage {
		// NOTE: Image tools use their built-in default, never a chat model.
		model, configured := cfg.ModelForSelection(selection)
		if !configured {
			model = config.SelectedModel{Provider: string(catwalk.InferenceProviderOpenAI), Model: imagegen.DefaultModel}
		}
		return dialog.AgentModelTarget{AgentID: agentID, Model: model, Inherited: !configured}, true
	}

	active, ok := cfg.InstantiateUnder(agentID, dispatcher)
	return dialog.AgentModelTarget{AgentID: agentID, Model: active.Model, Inherited: selection.Inherited}, ok
}

// handleSelectAgentModelTarget continues the "Switch Agent Model"
// command once the target agent is picked: it opens the model dialog
// scoped to that agent, highlighting the model the agent runs today
// rather than whatever the current session happens to run.
func (m *UI) handleSelectAgentModelTarget(msg dialog.ActionSelectAgentModelTarget) tea.Cmd {
	m.dialog.CloseDialog(dialog.AgentModelAgentsID)

	cfg := m.com.Config()
	if cfg == nil {
		return util.ReportError(errors.New("configuration not found"))
	}
	target, ok := agentModelDialogTarget(cfg, msg.AgentID, m.activeAgent())
	if !ok {
		return util.ReportError(fmt.Errorf("agent not found: %s", msg.AgentID))
	}

	modelsDialog := dialog.NewModelsForAgent(m.com, m.com.Workspace, target)
	m.dialog.OpenDialog(modelsDialog)
	return modelsDialog.InitialCmd()
}

// handleSelectAgentModel continues the "Switch Agent Model" command
// once a model is picked. An unconfigured provider is left to the
// ordinary Switch Model flow instead of routed into onboarding's
// authentication dialogs here, which report a plain ActionSelectModel
// on success and would lose the agent this pick is for. A model that
// offers variants opens the variant dialog next; one that doesn't
// applies the override immediately on the baseline.
func (m *UI) handleSelectAgentModel(msg dialog.ActionSelectAgentModel) tea.Cmd {
	cfg := m.com.Config()
	if m.control.applying != nil && dialog.RemoteModelUnavailableReason(cfg, msg.AgentID, msg.Model) != "" {
		return nil
	}
	m.dialog.CloseDialog(dialog.AgentModelModelsID)
	if cfg == nil {
		return util.ReportError(errors.New("configuration not found"))
	}
	if msg.AgentID == config.AgentImage {
		if _, err := agent.ImageModelProvider(cfg, msg.Model.Provider); err != nil {
			return util.ReportError(err)
		}
	} else if _, ok := cfg.Providers.Get(msg.Model.Provider); !ok {
		return util.ReportWarn("Configure this provider first via Switch Model (ctrl+l).")
	}

	catwalkModel := cfg.GetModel(msg.Model.Provider, msg.Model.Model)
	if catwalkModel == nil || len(catwalkModel.VariantNames()) == 0 {
		return m.applyAgentModelCmd(msg.AgentID, msg.Model, nil)
	}

	// NOTE: Only a repeat of the tree's own pick keeps its presets.
	var current config.VariantStack
	pick := m.sessionAgentPicks()[msg.AgentID]
	if pick.Provider == msg.Model.Provider && pick.Model == msg.Model.Model && pick.Variant != nil {
		current = *pick.Variant
	}

	variantsDialog, err := dialog.NewVariants(m.com, *catwalkModel, current)
	if err != nil {
		return util.ReportError(err)
	}
	variantsDialog.ForAgentModel(msg.AgentID, msg.Model)

	m.dialog.OpenDialog(variantsDialog)
	return nil
}

// subAgentModelLockedHint is what a sub-agent's transcript answers to a
// shortcut that would edit a model of its own.
const subAgentModelLockedHint = "This sub-agent's model follows its session tree. Use Switch Agent Model to change it."

// sessionAgentPicks returns the per-agent pick table the current session
// tree shares, or nil when no agent state has been loaded yet.
func (m *UI) sessionAgentPicks() map[string]config.ModelSelection {
	if active := m.activeAgent(); active != nil {
		return active.AgentPicks
	}
	return nil
}

const sessionModelOverrideHint = ". This session keeps its own model (Reset Session Model to follow it)"

func (m *UI) selectInheritedModelCmd(agentID string) tea.Cmd {
	target := m.modelEditTarget()
	ws := m.com.Workspace
	return m.refreshActiveAgentCmd(func() tea.Msg {
		edit := config.ActiveAgentEdit{ForAgent: agentID, Inherit: true}
		after, err := ws.AgentEditActive(context.Background(), target.sessionID, edit)
		if err != nil {
			return target.failed(err)
		}
		if agentID == "" {
			name := cmp.Or(after.CatwalkCfg.Name, after.ModelCfg.Model)
			return target.result(util.NewInfoMsg(fmt.Sprintf("Session model set to inherited (%s)", name)), "Session model set to inherited.")
		}
		if agentID == config.AgentImage {
			return target.result(util.NewInfoMsg("Image model set to the built-in OpenAI default for this session tree"), "Image model reset for this session tree.")
		}
		text := agentDisplayName(ws.Config(), agentID) + " now inherits its model in this session tree"
		if after.AgentID == agentID && after.SessionModel.HasSource() && !after.SessionModel.Inherited {
			text += sessionModelOverrideHint
		}
		return target.result(util.NewInfoMsg(text), text)
	})
}

// applyAgentModelCmd picks model+variants for agentID in the current
// session tree: every session under the same root, the subagents it
// dispatches and the internal calls it hosts resolve that agent to it
// from the next turn on. The pick is written into the root session's
// persisted agent state, so it survives a restart, and never reaches any
// config file or any other session tree. A turn already streaming keeps
// the instance it started on. A session's own model, set by Switch
// Model, still outranks it.
func (m *UI) applyAgentModelCmd(agentID string, model config.SelectedModel, variants config.VariantStack) tea.Cmd {
	target := m.modelEditTarget()
	ws := m.com.Workspace
	cfg := m.com.Config()
	agentName := agentDisplayName(cfg, agentID)
	modelName := model.Model
	if cfg != nil {
		if catwalkModel := cfg.GetModel(model.Provider, model.Model); catwalkModel != nil && catwalkModel.Name != "" {
			modelName = catwalkModel.Name
		}
	}
	variantSuffix := ""
	if len(variants) > 0 {
		variantSuffix = " (" + variants.String() + ")"
	}

	applyCmd := func() tea.Msg {
		edit := config.ActiveAgentEdit{ForAgent: agentID, Model: &model, Variant: &variants}
		after, err := ws.AgentEditActive(context.Background(), target.sessionID, edit)
		if err != nil {
			return target.failed(err)
		}
		text := fmt.Sprintf("%s now runs %s%s in this session tree", agentName, modelName, variantSuffix)
		notice := agentName + " model saved for this session tree."
		// The session's own model sits above the tree's pick, so the
		// agent this session runs would not move until that is reset.
		if after.AgentID == agentID && after.SessionModel.HasSource() &&
			(after.ModelCfg.Provider != model.Provider || after.ModelCfg.Model != model.Model) {
			text += sessionModelOverrideHint
			notice += " This session keeps its own model."
		}
		return target.result(util.NewInfoMsg(text), notice)
	}

	return m.refreshActiveAgentCmd(tea.Sequence(
		m.recordRecentModelCmd(config.SlotMain, model),
		applyCmd,
	))
}

// clearSessionModelCmd drops the current session's own model, preset and
// thinking pick. A turn already streaming keeps running on the model it
// started with; the next one follows the layers below.
func (m *UI) clearSessionModelCmd() tea.Cmd {
	target := m.modelEditTarget()
	ws := m.com.Workspace
	return m.refreshActiveAgentCmd(func() tea.Msg {
		edit := config.ActiveAgentEdit{ClearSessionModel: true}
		if _, err := ws.AgentEditActive(context.Background(), target.sessionID, edit); err != nil {
			return target.failed(err)
		}
		return target.result(util.NewInfoMsg("Session model reset"), "Session model reset.")
	})
}

// clearAgentPicksCmd drops every per-agent pick the current session tree
// holds, whichever session in it is on screen. A turn already streaming
// keeps running on the model it started with; only the next
// instantiation of each agent reverts to its configured model.
func (m *UI) clearAgentPicksCmd() tea.Cmd {
	target := m.modelEditTarget()
	ws := m.com.Workspace
	return m.refreshActiveAgentCmd(func() tea.Msg {
		edit := config.ActiveAgentEdit{ClearAgentPicks: true}
		if _, err := ws.AgentEditActive(context.Background(), target.sessionID, edit); err != nil {
			return target.failed(err)
		}
		return target.result(util.NewInfoMsg("Agent model picks reset for this session tree"), "Agent models reset for this session tree.")
	})
}

func (m *UI) openAuthenticationDialog(provider catwalk.Provider, onSuccess dialog.Action) tea.Cmd {
	var (
		dlg dialog.Dialog
		cmd tea.Cmd

		isOnboarding = m.state == uiOnboarding
	)

	switch provider.ID {
	case catwalk.InferenceProviderCopilot:
		dlg, cmd = dialog.NewOAuthCopilot(m.com, m.com.Workspace, isOnboarding, provider, onSuccess)
	default:
		dlg, cmd = dialog.NewAPIKeyInput(m.com, m.com.Workspace, isOnboarding, provider, onSuccess)
	}

	if m.dialog.ContainsDialog(dlg.ID()) {
		m.dialog.BringToFront(dlg.ID())
		return nil
	}

	m.dialog.OpenDialogWithGrace(dlg)
	return cmd
}
