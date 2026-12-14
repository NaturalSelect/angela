package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/prompt"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/skills"
)

// A route belongs to the resolved agent, never the shared workspace.
type skillRoute struct {
	router  *skills.Router
	enhance skills.Enhance
	render  func([]*skills.Skill) (string, error)
}

func routingPolicy(opts *config.SkillRouting, overrides *config.RuntimeOverrides, configured bool) (enabled, remote bool) {
	enabled, remote = configured, configured
	if opts != nil {
		if opts.Enabled != nil {
			enabled = *opts.Enabled
		}
		if opts.UseDecisionModel != nil && !*opts.UseDecisionModel {
			remote = false
		}
	}
	enabled = enabled && !overrides.NoSkillRouting
	return enabled, enabled && remote && !overrides.NoSkillDecision
}

func (c *coordinator) buildSkillPrompt(ctx context.Context, p *prompt.Prompt, model Model, primary bool) (string, *skillRoute, error) {
	provider, id := model.Model.Provider(), model.Model.Model()
	cfg := c.cfg.Config()
	_, _, err := decisionSelection(cfg)
	enabled, remote := routingPolicy(cfg.Options.SkillRouting, c.cfg.Overrides(), err == nil)
	if !primary || !enabled || !p.UsesSkills() {
		text, err := p.Build(ctx, provider, id, c.cfg)
		return withMCPInstructions(text, c.mcpClients), nil, err
	}
	render, err := p.SkillRenderer(ctx, provider, id, c.cfg)
	if err != nil {
		return "", nil, err
	}
	active := c.activeSkills()
	suffix := withMCPInstructions("", c.mcpClients)
	route := &skillRoute{router: skills.NewRouter(active), render: func(visible []*skills.Skill) (string, error) {
		text, err := render(visible)
		return text + suffix, err
	}}
	if remote {
		route.enhance = decisionEnhancer(c.Decide)
	}
	text, err := route.render(active)
	return text, route, err
}

// Use opaque question keys. Only verified choices can reach the reminder;
// skill bodies, tool outputs and conversation history stay off this API.
func decisionEnhancer(decide func(context.Context, fantasy.DecisionCall) (*fantasy.DecisionResponse, error)) skills.Enhance {
	return func(ctx context.Context, query string, catalog []*skills.Skill) ([]string, error) {
		questions := make(map[string]fantasy.Question, len(catalog))
		for i, s := range catalog {
			questions[fmt.Sprintf("s%d", i)] = fantasy.ChoiceQuestion{
				Instructions: fantasy.String(fmt.Sprintf("Does the request directly require this skill, rather than just mention a related term? Name: %q. Description: %q.", s.Name, s.Description)),
				Options:      []fantasy.ChoiceOption{{Name: "skip"}, {Name: "match"}},
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		response, err := decide(ctx, fantasy.DecisionCall{Input: []fantasy.MessagePart{fantasy.TextPart{Text: query}}, Questions: questions})
		if err != nil {
			return nil, err
		}
		if response == nil || len(response.Answers) != len(questions) {
			return nil, fmt.Errorf("incomplete skill decision")
		}
		var names []string
		for i, s := range catalog {
			a, ok := response.Answers[fmt.Sprintf("s%d", i)].(fantasy.ChoiceAnswer)
			if !ok || (a.Choice != "match" && a.Choice != "skip") {
				return nil, fmt.Errorf("invalid skill decision for s%d", i)
			}
			if a.Choice == "match" {
				names = append(names, s.Name)
			}
		}
		return names, nil
	}
}

// Folded follow-ups share a tool loop. Keep the union of their candidates
// local to that loop, not on the immutable resolved agent.
type turnSkills struct {
	*skillRoute
	visible []*skills.Skill
}

// Match real user input once, before persisting it. Explicit skill commands
// already carry their instructions and must not be sent for classification.
func (a *sessionAgent) routeSkills(ctx context.Context, call SessionAgentCall, route *turnSkills) ([]fantasy.Message, string, error) {
	if route.skillRoute == nil || call.internal || call.noticeWake || strings.TrimSpace(call.Prompt) == "" || strings.Contains(call.Prompt, "<loaded_skill>") {
		return nil, "", nil
	}
	selected, err := route.router.Select(ctx, call.Prompt, route.enhance)
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if err != nil {
		slog.Warn("Skill decision unavailable; using local matches")
	}
	for _, s := range selected {
		if !slices.Contains(route.visible, s) {
			route.visible = append(route.visible, s)
		}
	}
	system, err := route.render(route.visible)
	if err != nil {
		return nil, "", err
	}
	names := make([]string, 0, len(selected))
	for _, s := range selected {
		names = append(names, s.Name)
	}
	notice, err := a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: reminder.Wrap(reminder.SkillMatches(names))}},
	})
	if err != nil {
		return nil, "", fmt.Errorf("persist skill reminder: %w", err)
	}
	return notice.ToAIMessage(), system, nil
}
