package agent

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/skills"
)

func TestSkillRoutingPolicy(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                        string
		opts                        *config.SkillRouting
		flags                       config.RuntimeOverrides
		configured, enabled, remote bool
	}{
		{"legacy", nil, config.RuntimeOverrides{}, false, false, false},
		{"offline", &config.SkillRouting{Enabled: new(true)}, config.RuntimeOverrides{}, false, true, false},
		{"auto", nil, config.RuntimeOverrides{}, true, true, true},
		{"no remote", &config.SkillRouting{UseDecisionModel: new(false)}, config.RuntimeOverrides{}, true, true, false},
		{"opt out", &config.SkillRouting{Enabled: new(false)}, config.RuntimeOverrides{}, true, false, false},
		{"cli local", nil, config.RuntimeOverrides{NoSkillDecision: true}, true, true, false},
		{"cli off", &config.SkillRouting{Enabled: new(true)}, config.RuntimeOverrides{NoSkillRouting: true}, true, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			enabled, remote := routingPolicy(tt.opts, &tt.flags, tt.configured)
			require.Equal(t, tt.enabled, enabled)
			require.Equal(t, tt.remote, remote)
		})
	}
}

func TestSkillDecisionValidation(t *testing.T) {
	t.Parallel()
	catalog := []*skills.Skill{{Name: "jq", Description: "filter JSON", Instructions: "private body"}}
	for _, tt := range []struct {
		choice       string
		valid, match bool
	}{{"skip", true, false}, {"match", true, true}, {"unknown", false, false}} {
		t.Run(tt.choice, func(t *testing.T) {
			enhance := decisionEnhancer(func(ctx context.Context, call fantasy.DecisionCall) (*fantasy.DecisionResponse, error) {
				_, bounded := ctx.Deadline()
				require.True(t, bounded)
				require.Equal(t, []fantasy.MessagePart{fantasy.TextPart{Text: "request"}}, call.Input)
				require.Len(t, call.Questions, 1)
				q := call.Questions["s0"].(fantasy.ChoiceQuestion)
				require.NotContains(t, string(q.Instructions.(fantasy.String)), "private body")
				return &fantasy.DecisionResponse{Answers: map[string]fantasy.Answer{"s0": fantasy.ChoiceAnswer{Choice: tt.choice}}}, nil
			})
			got, err := enhance(t.Context(), "request", catalog)
			require.Equal(t, tt.valid, err == nil)
			if tt.match {
				require.Equal(t, []string{"jq"}, got)
			} else {
				require.Empty(t, got)
			}
		})
	}
}

func TestRunSkillRouting(t *testing.T) {
	t.Parallel()
	e := newNoticeAgentEnv(t)
	sess, err := e.env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	model := newMockLanguageModel(t)
	var sent fantasy.Call
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
		sent = call
		return streamOf([]string{"ok"}, fantasy.FinishReasonStop), nil
	})
	agent := largeWindowAgent(model)
	agent.SystemPrompt = "all skills"
	var queries []string
	agent.skillRoute = &skillRoute{
		router: skills.NewRouter([]*skills.Skill{{Name: "jq"}, {Name: "other"}}),
		render: func(s []*skills.Skill) (string, error) { return "system:" + skills.ToPromptXML(s), nil },
		enhance: func(_ context.Context, q string, _ []*skills.Skill) ([]string, error) {
			queries = append(queries, q)
			if q == "query" {
				return []string{"jq"}, nil
			}
			return nil, nil
		},
	}
	e.sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "query"})
	_, err = e.sa.Run(t.Context(), SessionAgentCall{Agent: agent, SessionID: sess.ID, Prompt: "hello"})
	require.NoError(t, err)
	require.Equal(t, []string{"hello", "query"}, queries)
	require.Equal(t, []string{reminder.Wrap(reminder.SkillMatches(nil)), "hello", reminder.Wrap(foldedPromptStatement), reminder.Wrap(reminder.SkillMatches([]string{"jq"})), "query"}, userTexts(sent.Prompt))
	text := sent.Prompt[0].Content[0].(fantasy.TextPart).Text
	require.Contains(t, text, "<name>jq</name>")
	require.NotContains(t, text, "other")
	require.Equal(t, "all skills", agent.SystemPrompt)
}
