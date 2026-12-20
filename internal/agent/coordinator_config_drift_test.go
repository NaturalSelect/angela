package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// TestTurnKeepsItsModelWhenConfigChangesMidRun pins the invariant that
// makes per-session agents possible at all: once a turn has resolved
// the agent it runs on, nothing that happens afterwards may change the
// model that turn is using.
//
// Before resolution became a value, the coordinator held a single
// shared SessionAgent and UpdateModels rewrote its model in place with
// whatever config.AgentCoder resolved to. A config edit — or simply a
// second session starting — therefore swapped the model underneath a
// turn already streaming. The gate below reproduces exactly that
// window: the run is parked inside Stream while the config changes.
func TestTurnKeepsItsModelWhenConfigChangesMidRun(t *testing.T) {
	env := testEnv(t)
	coord := newModelPrefTestCoordinator(t, nil)

	gated := &gatedStreamModel{
		text:    "done",
		gate:    make(chan struct{}),
		entered: make(chan struct{}),
	}
	resolved := resolveCoder(t, coord)
	require.Equal(t, "small-model", resolved.Model.ModelCfg.Model,
		"sanity check: this turn resolved the chore model")
	// Swap in the gated stream so the turn parks mid-flight, keeping
	// the rest of the resolved value (the chore model config) intact.
	resolved.Model.Model = gated

	sa := NewSessionAgent(SessionAgentOptions{
		IsYolo:   true,
		Sessions: env.sessions,
		Messages: env.messages,
	})

	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = sa.Run(t.Context(), SessionAgentCall{
			SessionID: sess.ID,
			Agent:     resolved,
			Prompt:    "hello",
		})
	}()

	// The turn is now parked inside Stream. Move the coder onto the
	// main model and refresh the coordinator, the way a live config
	// reload would.
	<-gated.entered
	mainCfg := coord.cfg.Config().Agents[config.AgentCoder]
	mainCfg.Slot = config.SlotMain
	coord.cfg.Config().Agents[config.AgentCoder] = mainCfg
	require.NoError(t, coord.UpdateModels(context.Background()))

	close(gated.gate)
	<-done

	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotEmpty(t, msgs)

	var assistantModel string
	for _, m := range msgs {
		if m.Role == "assistant" {
			assistantModel = m.Model
		}
	}
	require.Equal(t, "small-model", assistantModel,
		"the turn recorded a model it never ran on: resolution leaked between turns")

	// The next turn does pick up the change — resolution is per turn,
	// not frozen for the life of the coordinator.
	require.Equal(t, "large-model", resolveCoder(t, coord).Model.ModelCfg.Model)
}

// TestConcurrentResolutionIsRacefree runs two resolutions against the
// same coordinator at once. Under -race this catches an unsynchronized
// hand-off that in-place mutation of a shared agent would create.
func TestConcurrentResolutionIsRacefree(t *testing.T) {
	coord := newModelPrefTestCoordinator(t, nil)

	choreActive := instantiate(t, coord, config.AgentCoder)
	mainActive := choreActive
	mainActive.Slot = config.SlotMain
	var ok bool
	mainActive.Model, ok = coord.cfg.Config().ModelForSlot(mainActive.Slot)
	require.True(t, ok)

	var wg sync.WaitGroup
	models := make([]string, 2)
	for i, active := range []config.ActiveAgent{choreActive, mainActive} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, err := coord.models().buildModel(context.Background(), active, false)
			if err != nil {
				t.Error(err)
				return
			}
			models[i] = m.ModelCfg.Model
		}()
	}
	wg.Wait()

	require.Equal(t, "small-model", models[0])
	require.Equal(t, "large-model", models[1])
}

func TestQueuedTurnRefreshesProviderSettingsAfterModelSwitch(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	coord := newModelPrefTestCoordinator(t, nil)
	coord.interactive = true
	cfg := coord.cfg.Config()
	compact := cfg.Agents[config.AgentCompact]
	compact.Slot = config.SlotInherited
	cfg.Agents[config.AgentCompact] = compact

	model := config.ProviderModel{Model: catwalk.Model{ID: "next-model", ContextWindow: 200_000, DefaultMaxTokens: 512}}
	model.Options.Temperature = ptrTo(0.75)
	cfg.Providers.Set("next", config.ProviderConfig{
		ID: "next", Type: catwalk.TypeAnthropic, BaseURL: "http://127.0.0.1:9", APIKey: "test-key",
		APIKeyTemplate: "$NEXT_KEY", Models: []config.ProviderModel{model},
	})

	sessionID := newVariantSession(t, coord)
	sa := coord.rootExecutor.(*sessionAgent)
	sa.activeRequests.Set(sessionID, &activeCancel{cancel: func() {}})
	sa.generateTitle = nil
	done := coord.Submit(WithRunID(ctx, "follow-up"), nil, sessionID, "queued prompt")
	require.Eventually(t, func() bool { return sa.QueuedPrompts(sessionID) == 1 }, 5*time.Second, time.Millisecond)

	_, err := coord.EditActiveAgent(ctx, sessionID, config.ActiveAgentEdit{Model: &config.SelectedModel{Provider: "next", Model: model.ID}})
	require.NoError(t, err)
	owner, _ := sa.activeRequests.Get(sessionID)
	handoff := sa.dequeueNext(ctx, SessionAgentCall{SessionID: sessionID}, owner, false)
	require.NotNil(t, handoff)
	queued := &handoff.next
	require.Equal(t, "small-model", queued.Agent.Model.ModelCfg.Model)
	require.NotEqual(t, model.DefaultMaxTokens, queued.MaxOutputTokens)
	require.Contains(t, queued.ProviderOptions, "openai")
	require.Nil(t, queued.OnAuthRefresh)
	require.Equal(t, "small-model", queued.Compact.Model.ModelCfg.Model)
	require.Nil(t, queued.SummarizeOnAuthRefresh)

	transport := newMockLanguageModel(t)
	transport.EXPECT().Stream(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
		require.Equal(t, &model.DefaultMaxTokens, call.MaxOutputTokens)
		require.Equal(t, model.Options.Temperature, call.Temperature)
		require.Contains(t, call.ProviderOptions, "anthropic")
		require.NotContains(t, call.ProviderOptions, "openai")
		return streamOf([]string{"new provider"}, fantasy.FinishReasonStop), nil
	})
	resolve := queued.Resolve
	queued.Resolve = func(ctx context.Context, call SessionAgentCall) (SessionAgentCall, error) {
		got, err := resolve(ctx, call)
		require.NoError(t, err)
		require.Equal(t, model.ID, got.Agent.Model.ModelCfg.Model)
		require.NotNil(t, got.OnAuthRefresh)
		require.Equal(t, model.ID, got.Compact.Model.ModelCfg.Model)
		require.Contains(t, got.SummarizeProviderOptions, "anthropic")
		require.NotNil(t, got.SummarizeOnAuthRefresh)
		got.Agent.Model.Model = transport
		return got, nil
	}
	_, err = sa.runDequeued(ctx, handoff)
	require.NoError(t, err)
	select {
	case result := <-done:
		require.NoError(t, result.Err)
		require.Equal(t, "follow-up", result.RunID)
		require.Equal(t, "new provider", result.Result.Response.Content.Text())
	default:
		t.Fatal("dequeued turn did not complete its submission")
	}
}
