package agent

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/stretchr/testify/require"
)

// editActive applies an edit and keeps only its error, for the tests
// that assert on what was persisted rather than on what came back.
func editActive(t *testing.T, coord *coordinator, sessionID string, edit config.ActiveAgentEdit) error {
	t.Helper()
	_, err := coord.EditActiveAgent(t.Context(), sessionID, edit)
	return err
}

// TestActiveAgentSurvivesARestart is the core assertion of persisting
// the instance: the model the user picked for this session is still
// there after the in-memory store is gone.
func TestActiveAgentSurvivesARestart(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	addReviewerAgent(t, coord)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	require.NoError(t, coord.SwitchAgent(t.Context(), sess.ID, testReviewerAgent))

	// Drop everything held in memory, as a restart would.
	coord.active.forget(sess.ID)

	restored, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, testReviewerAgent, restored.Agent.ID)
	require.Equal(t, "large-model", restored.Model.Model)
}

// TestRestartTakesDefinitionsFromConfigAndModelFromTheSession pins the
// split that makes persisting safe. A session must not carry a frozen
// copy of its prompt and tools across a restart, or editing the config
// would stop reaching sessions that already exist.
func TestRestartTakesDefinitionsFromConfigAndModelFromTheSession(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	addReviewerAgent(t, coord)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	require.NoError(t, coord.SwitchAgent(t.Context(), sess.ID, testReviewerAgent))

	// The user edits the agent's prompt in the config while the session
	// is not loaded, then comes back to it.
	coord.active.forget(sess.ID)
	cfg := coord.cfg.Config()
	reviewer := cfg.Agents[testReviewerAgent]
	reviewer.Prompt = "You are new."
	cfg.Agents[testReviewerAgent] = reviewer

	restored, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "You are new.", restored.Agent.Prompt,
		"the definition must come from the config as it stands now")
	require.Equal(t, "large-model", restored.Model.Model,
		"the model must come from the session's own record")
}

// TestVariantSurvivesARestart covers the preset specifically: it lives
// on the agent definition, which is re-read from config, so it only
// persists if the state carries it explicitly.
func TestVariantSurvivesARestart(t *testing.T) {
	coord := newVariantTestCoordinator(t)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	require.NoError(t, coord.SwitchVariant(t.Context(), sess.ID, "deep"))

	coord.active.forget(sess.ID)

	restored, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, config.VariantStack{"deep"}, restored.EffectiveVariants())
}

// storedActiveAgent reads the raw column a session's pick is persisted in.
func storedActiveAgent(t *testing.T, env fakeEnv, sessionID string) string {
	t.Helper()
	var raw sql.NullString
	require.NoError(t, env.conn.QueryRowContext(t.Context(),
		"SELECT active_agent FROM sessions WHERE id = ?", sessionID).Scan(&raw))
	return raw.String
}

// TestVariantStackSurvivesARestart is the multi-name half of
// TestVariantSurvivesARestart: the order of a picked stack is part of what
// is persisted, since a later name wins every key it shares with an earlier
// one.
func TestVariantStackSurvivesARestart(t *testing.T) {
	coord, env := newModelPrefTestCoordinatorEnv(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"deep": {MaxTokens: ptrTo(int64(32000))},
		"high": {MaxTokens: ptrTo(int64(16000))},
	})

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	for _, tt := range []struct {
		stack     []string
		stored    string
		maxTokens int64
	}{
		{[]string{"deep", "high"}, `"variant":["deep","high"]`, 16000},
		{[]string{"high", "deep"}, `"variant":["high","deep"]`, 32000},
		{[]string{"deep"}, `"variant":"deep"`, 32000},
	} {
		_, err := coord.EditActiveAgent(t.Context(), sess.ID,
			config.ActiveAgentEdit{Variant: variantPick(tt.stack...)})
		require.NoError(t, err)
		require.Contains(t, storedActiveAgent(t, env, sess.ID), tt.stored,
			"several names are written as an array and one name as a bare string")

		coord.active.forget(sess.ID)

		restored, err := coord.activeAgentFor(t.Context(), sess.ID)
		require.NoError(t, err)
		require.Equal(t, config.VariantStack(tt.stack), restored.EffectiveVariants())

		model, err := coord.models().buildModel(t.Context(), restored, false)
		require.NoError(t, err)
		require.Equal(t, config.VariantStack(tt.stack), model.Variants)
		require.Equal(t, tt.maxTokens, model.CatwalkCfg.DefaultMaxTokens,
			"the restored stack must still resolve in the order it was picked")
	}
}

// TestPersistedSingleVariantFromBeforeStacksStillReadsBack pins that a row
// written when a pick was one string reads back as a stack, and that the
// empty string is still the explicit baseline rather than an absent pick.
func TestPersistedSingleVariantFromBeforeStacksStillReadsBack(t *testing.T) {
	for _, tt := range []struct {
		name string
		raw  string
		want config.VariantStack
	}{
		{"a name", `{"agent":"coder","session_model":{"variant":"high"}}`, config.VariantStack{"high"}},
		{"the baseline", `{"agent":"coder","session_model":{"variant":""}}`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			coord, env := newModelPrefTestCoordinatorEnv(t, nil)
			setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
				"deep": {MaxTokens: ptrTo(int64(32000))},
				"high": {MaxTokens: ptrTo(int64(16000))},
			})
			// The config's own default must lose to the stored pick, and
			// to the stored baseline.
			setCoderVariant(t, coord, "deep")

			sess, err := coord.sessions.Create(t.Context(), "session")
			require.NoError(t, err)
			_, err = env.conn.ExecContext(t.Context(),
				"UPDATE sessions SET active_agent = ? WHERE id = ?", tt.raw, sess.ID)
			require.NoError(t, err)
			coord.active.forget(sess.ID)

			record, err := coord.sessions.Get(t.Context(), sess.ID)
			require.NoError(t, err)
			require.NotNil(t, record.ActiveAgent.SessionModel.Variant,
				"an old pick, even the baseline, must read back as a pick")

			restored, err := coord.activeAgentFor(t.Context(), sess.ID)
			require.NoError(t, err)
			require.NotNil(t, restored.VariantPick)
			if tt.want == nil {
				require.Empty(t, restored.EffectiveVariants())
			} else {
				require.Equal(t, tt.want, restored.EffectiveVariants())
			}
		})
	}
}

// TestClearingTheVariantSurvivesARestart is the other half: backing out
// of a preset is an edit too, and a restart must not resurrect it.
func TestClearingTheVariantSurvivesARestart(t *testing.T) {
	coord := newVariantTestCoordinator(t)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	require.NoError(t, coord.SwitchVariant(t.Context(), sess.ID, "deep"))
	require.NoError(t, coord.SwitchVariant(t.Context(), sess.ID, ""))

	coord.active.forget(sess.ID)

	restored, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Empty(t, restored.EffectiveVariants())
}

// TestAnUnpickedVariantKeepsFollowingTheConfig is the A1 regression.
// Agent.Variant also carries config-derived defaults, so persisting it
// on an edit that never touched the preset would freeze it — the user
// would then change the default in the config and find that sessions
// which merely switched model never picked it up.
func TestAnUnpickedVariantKeepsFollowingTheConfig(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"deep": {MaxTokens: ptrTo(int64(32000))},
		"high": {MaxTokens: ptrTo(int64(16000))},
	})
	setCoderVariant(t, coord, "high")

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	// An edit that is not about the preset at all.
	require.NoError(t, editActive(t, coord, sess.ID, config.ActiveAgentEdit{
		Think: ptrTo(true),
	}))

	record, err := coord.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Nil(t, record.ActiveAgent.SessionModel.Variant,
		"an edit that touched no preset must record no preset pick")

	// The user now changes the configured default and comes back.
	setCoderVariant(t, coord, "deep")
	coord.active.forget(sess.ID)

	restored, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, config.VariantStack{"deep"}, restored.EffectiveVariants(),
		"a preset the user never picked must follow the config")
}

// TestAPickedVariantOutranksTheConfig is the converse, and the reason
// the pick is recorded separately at all.
func TestAPickedVariantOutranksTheConfig(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	setChoreVariants(t, coord, map[string]config.SelectedModelOverride{
		"deep": {MaxTokens: ptrTo(int64(32000))},
		"high": {MaxTokens: ptrTo(int64(16000))},
	})
	setCoderVariant(t, coord, "high")

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	require.NoError(t, coord.SwitchVariant(t.Context(), sess.ID, "deep"))

	coord.active.forget(sess.ID)

	restored, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, config.VariantStack{"deep"}, restored.EffectiveVariants(),
		"a preset the user picked must survive a config change")
}

// TestAFreshSessionKeepsFollowingTheConfiguredModel pins that reading a
// session does not pin its model. A session that never chose anything
// must pick up a change to the configured default.
func TestAFreshSessionKeepsFollowingTheConfiguredModel(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	before, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "small-model", before.Model.Model)

	cfg := coord.cfg.Config()
	cfg.Slots[config.SlotChore] = config.SlotDefinition{Provider: "mock", Model: "large-model"}

	after, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "large-model", after.Model.Model,
		"a session that never picked a model must follow the config")
}

// TestEditingAModelStopsFollowingTheConfig is the converse: once the
// user picks, the config no longer overrides them.
func TestEditingAModelStopsFollowingTheConfig(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	picked := config.SelectedModel{Provider: "mock", Model: "large-model"}
	require.NoError(t, editActive(t, coord, sess.ID, config.ActiveAgentEdit{
		Model: &picked,
	}))

	cfg := coord.cfg.Config()
	cfg.Slots[config.SlotChore] = config.SlotDefinition{Provider: "mock", Model: "small-model"}

	active, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "large-model", active.Model.Model,
		"a model the user picked must survive a config change")
}

// TestEditKeepsTheAgentsSlotWhenTheCallerOmitsIt covers an API client
// that sends only a provider and model. The slot is what
// InstantiateFor matches on to decide whether an internal agent
// inherits this model, so losing it would quietly send compaction back
// to the global default.
func TestEditKeepsTheAgentsSlotWhenTheCallerOmitsIt(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	before, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)

	picked := config.SelectedModel{Provider: "mock", Model: "large-model"}
	require.NoError(t, editActive(t, coord, sess.ID, config.ActiveAgentEdit{
		Model: &picked,
	}))

	active, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, "large-model", active.Model.Model)
	require.Equal(t, before.Slot, active.Slot,
		"an omitted slot must keep the one the agent runs on")
}

// TestEditActiveAgentMovesEverythingAtOnce covers the combined edit the
// merged route exists for.
func TestEditActiveAgentMovesEverythingAtOnce(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	addReviewerAgent(t, coord)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	think := true
	require.NoError(t, editActive(t, coord, sess.ID, config.ActiveAgentEdit{
		Agent: testReviewerAgent,
		Think: &think,
	}))

	active, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, testReviewerAgent, active.Agent.ID)
	require.True(t, active.Think)

	require.False(t, coord.cfg.Config().GetModelForSlot(config.SlotMain).Think,
		"the thinking flag must land on the session, never on the global config")
}

// TestAZeroEditChangesNothing keeps an empty request from writing a
// trail message or touching the record.
func TestAZeroEditChangesNothing(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	require.NoError(t, editActive(t, coord, sess.ID, config.ActiveAgentEdit{}))

	msgs, err := coord.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Empty(t, msgs)
}

// TestEditActiveAgentRejectsSubagents keeps a session from being
// pointed at an agent that only exists to be dispatched.
func TestEditActiveAgentRejectsSubagents(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	cfg := coord.cfg.Config()
	cfg.Agents["helper"] = config.Agent{
		ID:   "helper",
		Mode: config.AgentModeSubagent,
		Slot: config.SlotChore,
	}

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	err = editActive(t, coord, sess.ID, config.ActiveAgentEdit{Agent: "helper"})
	require.ErrorIs(t, err, ErrAgentNotAvailable)
}

// TestEditingADeletedSessionFails pins half of A3: the write matched no
// row and reported success anyway, so the caller was told its edit
// landed while nothing was persisted.
func TestEditingADeletedSessionFails(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	addReviewerAgent(t, coord)

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	require.NoError(t, coord.SwitchAgent(t.Context(), sess.ID, testReviewerAgent))
	require.NoError(t, coord.sessions.Delete(t.Context(), sess.ID))

	err = coord.SwitchAgent(t.Context(), sess.ID, config.AgentCoder)
	require.ErrorIs(t, err, session.ErrSessionNotFound)

	_, err = coord.activeAgentFor(t.Context(), sess.ID)
	require.Error(t, err, "the rejected write must not leave the session cached")
}

// TestDeletingASessionForgetsItsAgent pins the other half: nothing
// evicted the cache, so a session that had been read before it was
// deleted went on being answered for from memory — a ghost agent on a
// row that no longer exists, and on a long-lived server an entry that
// is never reclaimed.
func TestDeletingASessionForgetsItsAgent(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)
	addReviewerAgent(t, coord)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go coord.forgetDeletedSessions(ctx, coord.sessions.Subscribe(ctx))

	sess, err := coord.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	require.NoError(t, coord.SwitchAgent(t.Context(), sess.ID, testReviewerAgent))

	cached, err := coord.activeAgentFor(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Equal(t, testReviewerAgent, cached.Agent.ID, "precondition: the session is cached")

	require.NoError(t, coord.sessions.Delete(t.Context(), sess.ID))

	require.Eventually(t, func() bool {
		_, err := coord.activeAgentFor(t.Context(), sess.ID)
		return err != nil
	}, 2*time.Second, 5*time.Millisecond,
		"a deleted session must stop being answered for")
}
