package agent

import (
	"context"
	"fmt"
	"log/slog"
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
	if !primary || !enabled || c.skills == nil || !p.UsesSkills() {
		text, err := p.Build(ctx, provider, id, c.cfg)
		return withMCPInstructions(text, c.mcpClients), nil, err
	}
	text, err := p.BuildRouted(ctx, provider, id, c.cfg)
	if err != nil {
		return "", nil, err
	}
	route := &skillRoute{router: c.skills.Router()}
	if remote {
		route.enhance = decisionEnhancer(c.Decide)
	}
	return withMCPInstructions(text, c.mcpClients), route, nil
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

// Start the optional network call while the agent prepares history. A
// buffered result lets an early return cancel the turn without blocking the
// producer. Local-only routing does not start a goroutine.
func (route *skillRoute) start(ctx context.Context, query string) func() string {
	if route == nil || strings.TrimSpace(query) == "" || strings.Contains(query, "<loaded_skill>") {
		return nil
	}
	match := func() string {
		selected, err := route.router.Select(ctx, query, route.enhance)
		if err != nil && ctx.Err() == nil {
			slog.Warn("Skill decision unavailable; using local matches")
		}
		return reminder.SkillMatches(skills.ToPromptXML(selected))
	}
	if route.enhance == nil {
		return match
	}
	ready := make(chan string, 1)
	go func() { ready <- match() }()
	return func() string {
		select {
		case text := <-ready:
			return text
		case <-ctx.Done():
			return ""
		}
	}
}

func (a *sessionAgent) persistSkillMatch(ctx context.Context, sessionID string, match func() string) ([]fantasy.Message, error) {
	if match == nil {
		return nil, nil
	}
	text := match()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	notice, err := a.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: reminder.Wrap(text)}},
	})
	if err != nil {
		return nil, fmt.Errorf("persist skill reminder: %w", err)
	}
	return notice.ToAIMessage(), nil
}
