package agent

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// TestRequestAgentWatchesItsStreamForSilence pins that a request agent
// starts the idle clock on its stream. The clock hands the provider a
// request context of its own and cancels it once the stream ends, which
// is how the test tells a watched stream from an unwatched one.
func TestRequestAgentWatchesItsStreamForSilence(t *testing.T) {
	t.Parallel()

	var requestCtx context.Context
	model := newMockLanguageModel(t)
	model.EXPECT().Stream(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
			requestCtx = ctx
			return streamOf([]string{"hi"}, fantasy.FinishReasonStop), nil
		})

	agent := newRequestAgent(sideQuestionAgent(model), nil)
	_, err := agent.Stream(t.Context(), fantasy.AgentStreamCall{Prompt: "hi"})
	require.NoError(t, err)

	require.NotNil(t, requestCtx)
	require.Error(t, requestCtx.Err(), "the stream was not watched for silence")
}
