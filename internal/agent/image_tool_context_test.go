package agent

import (
	"encoding/base64"
	"testing"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
)

const imageToolCaption = "Generated image img_1 (64x64, gpt-image-1). To modify it, call ImageEdit with image_ids [\"img_1\"]."

func imageToolTurn() []fantasy.Message {
	png := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))
	media := func(text string) fantasy.ToolResultOutputContentMedia {
		return fantasy.ToolResultOutputContentMedia{Data: png, MediaType: "image/png", Text: text}
	}
	return []fantasy.Message{
		{
			Role: fantasy.MessageRoleAssistant,
			Content: []fantasy.MessagePart{
				fantasy.ToolCallPart{ToolCallID: "gen", ToolName: toolnames.ImageGenerate},
				fantasy.ToolCallPart{ToolCallID: "edit", ToolName: toolnames.ImageEdit},
				fantasy.ToolCallPart{ToolCallID: "read", ToolName: toolnames.Read},
			},
		},
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{ToolCallID: "gen", Output: media(imageToolCaption)},
				fantasy.ToolResultPart{ToolCallID: "edit", Output: media(imageToolCaption)},
				fantasy.ToolResultPart{ToolCallID: "read", Output: media("")},
			},
		},
	}
}

func toolResultOutput(t *testing.T, msg fantasy.Message, idx int) fantasy.ToolResultOutputContent {
	t.Helper()
	part, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](msg.Content[idx])
	require.True(t, ok)
	return part.Output
}

func TestDropImageToolMedia_ReplacesOnlyImageToolMediaWithCaption(t *testing.T) {
	t.Parallel()

	messages := imageToolTurn()
	dropped := dropImageToolMedia(messages)

	require.Len(t, dropped, 2)
	for _, idx := range []int{0, 1} {
		text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](toolResultOutput(t, dropped[1], idx))
		require.True(t, ok, "result %d should be text", idx)
		require.Equal(t, imageToolCaption, text.Text)
	}
	_, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](toolResultOutput(t, dropped[1], 2))
	require.True(t, ok, "a Read result keeps its image")
}

func TestDropImageToolMedia_DoesNotMutateItsInput(t *testing.T) {
	t.Parallel()

	messages := imageToolTurn()
	dropImageToolMedia(messages)

	for idx := range messages[1].Content {
		_, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](toolResultOutput(t, messages[1], idx))
		require.True(t, ok, "result %d should still carry its image", idx)
	}
}

func TestFinalizeStepMessages_ImageToolContext(t *testing.T) {
	t.Parallel()

	// Anthropic sends tool result media untouched, so any change in the
	// result comes from the option and not from the media workaround.
	model := Model{ModelCfg: config.SelectedModel{Provider: "anthropic"}}
	allow := func() bool { return true }
	deny := func() bool { return false }

	tests := []struct {
		name         string
		imageContext func() bool
		wantImage    bool
	}{
		{name: "unset keeps the image", imageContext: nil, wantImage: true},
		{name: "enabled keeps the image", imageContext: allow, wantImage: true},
		{name: "disabled drops the image", imageContext: deny, wantImage: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sa := NewSessionAgent(SessionAgentOptions{ImageToolContext: tt.imageContext}).(*sessionAgent)
			got := sa.finalizeStepMessages(imageToolTurn(), model, "")

			_, hasImage := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](toolResultOutput(t, got[1], 0))
			require.Equal(t, tt.wantImage, hasImage)
		})
	}
}

func TestBuildAgentImageToolContextFollowsConfig(t *testing.T) {
	t.Parallel()

	coord := newModelPrefTestCoordinator(t, nil)
	imageContext := coord.buildAgent(config.AgentCoder, false).(*sessionAgent).imageToolContext
	require.NotNil(t, imageContext)
	require.False(t, imageContext(), "the image stays out of the context by default")

	coord.cfg.Config().Options.ImageToolContext = new(true)
	require.True(t, imageContext(), "a config change lands on the next request")

	coord.cfg.Config().Options.ImageToolContext = new(false)
	require.False(t, imageContext())
}
