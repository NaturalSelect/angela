package config

import "log/slog"

type ActiveAgent struct {
	Agent Agent
	// NOTE: Model includes the effective presets, never a live slot reference.
	Model SelectedModel

	SessionModel ModelSelection
	AgentPicks   map[string]ModelSelection
	Think        bool
	ThinkPick    *bool
}

func clonePicks(picks map[string]ModelSelection) map[string]ModelSelection {
	if len(picks) == 0 {
		return nil
	}
	out := make(map[string]ModelSelection, len(picks))
	for agentID, pick := range picks {
		out[agentID] = pick.clone()
	}
	return out
}

// NOTE: Persist only user choices so config changes reach existing sessions.
type ActiveAgentState struct {
	Agent        string                    `json:"agent,omitempty"`
	SessionModel ModelSelection            `json:"session_selection,omitzero"`
	AgentPicks   map[string]ModelSelection `json:"agent_selections,omitempty"`
	Think        *bool                     `json:"think,omitempty"`
}

func (s ActiveAgentState) IsZero() bool {
	return s.Agent == ""
}

func (c *Config) InstantiateAgent(agentID string) (ActiveAgent, bool) {
	return c.InstantiateWith(agentID, nil)
}

func (c *Config) InstantiateWith(agentID string, picks map[string]ModelSelection) (ActiveAgent, bool) {
	return c.InstantiateLayered(agentID, ModelSelection{}, picks, ActiveAgent{})
}

func (c *Config) InstantiateUnder(agentID string, parent ActiveAgent) (ActiveAgent, bool) {
	return c.InstantiateLayered(agentID, ModelSelection{}, parent.AgentPicks, parent)
}

func (c *Config) SelectionFor(agent Agent, picks map[string]ModelSelection, local ModelSelection) ModelSelection {
	selection := agent.Model
	for _, pick := range [...]ModelSelection{picks[agent.ID], local} {
		if pick.NamesModel() {
			// NOTE: Skip unavailable picks without forgetting them on reload.
			model := SelectedModel{Provider: pick.Provider, Model: pick.Model}
			if err := c.ValidateAgentModelOverride(agent.ID, model); err != nil {
				slog.Warn("Ignoring a model pick that no longer resolves", "agent", agent.ID, "error", err)
				continue
			}
		}
		selection = selection.overlaidBy(pick)
	}
	return selection
}

func (c *Config) InstantiateLayered(
	agentID string,
	local ModelSelection,
	picks map[string]ModelSelection,
	dispatcher ActiveAgent,
) (ActiveAgent, bool) {
	agent, ok := c.Agents[agentID]
	if !ok {
		return ActiveAgent{}, false
	}
	selection := c.SelectionFor(agent, picks, local)
	active := ActiveAgent{Agent: agent, SessionModel: local, AgentPicks: picks}
	if selection.Inherited && dispatcher.Model.Provider != "" && dispatcher.Model.Model != "" {
		active.Model = selection.applyVariant(dispatcher.Model)
		// NOTE: An explicit dispatcher choice outranks the preset default.
		if dispatcher.ThinkPick != nil || selection.Variant == nil {
			active.Think = dispatcher.Think
			return active.Clone(), true
		}
	} else {
		active.Model = c.configuredModel(agentID, selection)
	}
	active.Think = c.effectiveThink(active.Model)
	return active.Clone(), true
}

func (c *Config) configuredModel(agentID string, selection ModelSelection) SelectedModel {
	if selection.Inherited {
		selection = c.Agents[AgentCoder].Model.overlaidBy(ModelSelection{Variant: selection.Variant})
	}
	if model, ok := c.ModelForSelection(selection); ok {
		return model
	}
	if selection.Slot != "" {
		slog.Warn("Unknown model config name; falling back to main",
			"agent", agentID, "model", selection.Slot, "fallback", SlotMain)
	}
	model, _ := c.ModelForSlot(SlotMain)
	return selection.applyVariant(model)
}

func (c *Config) effectiveThink(model SelectedModel) bool {
	catalog := c.GetModel(model.Provider, model.Model)
	if catalog == nil {
		return false
	}
	effective, _ := catalog.WithVariants(model.Variant)
	return effective.Think
}

type ActiveAgentEdit struct {
	Agent string         `json:"agent,omitempty"`
	Model *SelectedModel `json:"model,omitempty"`

	// NOTE: Inherit takes precedence over Model, unlike clearing a pick.
	Inherit bool          `json:"inherit,omitempty"`
	Variant *VariantStack `json:"variant,omitempty"`
	Think   *bool         `json:"think,omitempty"`

	// NOTE: Toggle under the session lock so concurrent flips cannot race.
	ToggleThink bool `json:"toggle_think,omitempty"`

	// NOTE: Tree-wide picks live on the root, even when edited by a child.
	ForAgent          string `json:"for_agent,omitempty"`
	ClearAgentPicks   bool   `json:"clear_agent_picks,omitempty"`
	ClearSessionModel bool   `json:"clear_session_model,omitempty"`
}

func (e ActiveAgentEdit) TreeWide() bool {
	return e.ForAgent != "" || e.ClearAgentPicks
}

func (e ActiveAgentEdit) SessionWide() bool {
	return e.Agent != "" || e.Think != nil || e.ToggleThink || e.ClearSessionModel ||
		(e.ForAgent == "" && e.EditsModelPick())
}

func (e ActiveAgentEdit) EditsModelPick() bool {
	return e.Inherit || e.Model != nil || e.Variant != nil
}

func (e ActiveAgentEdit) IsZero() bool {
	return !e.TreeWide() && !e.SessionWide()
}

func (c *Config) CompactAgentIDFor(host Agent) string {
	if host.CompactAgent == "" {
		return AgentCompact
	}
	target, ok := c.Agents[host.CompactAgent]
	if !ok || target.Mode != AgentModeCompact {
		slog.Debug("Host agent's compact_agent does not resolve; falling back to the built-in compact agent",
			"host", host.ID, "compact_agent", host.CompactAgent)
		return AgentCompact
	}
	return host.CompactAgent
}

func (a ActiveAgent) Clone() ActiveAgent {
	a.Agent = a.Agent.clone()
	a.Model = a.Model.clone()
	a.AgentPicks = clonePicks(a.AgentPicks)
	a.SessionModel = a.SessionModel.clone()
	a.ThinkPick = clonePtr(a.ThinkPick)
	return a
}

func (a ActiveAgent) State() ActiveAgentState {
	return ActiveAgentState{
		Agent:        a.Agent.ID,
		SessionModel: a.SessionModel.clone(),
		AgentPicks:   clonePicks(a.AgentPicks),
		Think:        clonePtr(a.ThinkPick),
	}
}

func (c *Config) Restore(state ActiveAgentState) (ActiveAgent, bool) {
	active, ok := c.InstantiateLayered(state.Agent, state.SessionModel, state.AgentPicks, ActiveAgent{})
	if !ok {
		return ActiveAgent{}, false
	}
	if state.Think != nil {
		pick := *state.Think
		active.Think = pick
		active.ThinkPick = &pick
	}
	return active, true
}
