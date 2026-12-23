package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunPromptTranslation(t *testing.T) {
	t.Parallel()
	input := []byte("file contents\n")
	prompt, attachments := runPrompt("解释", input, true)
	require.Equal(t, "解释", prompt)
	require.Len(t, attachments, 1)
	require.True(t, attachments[0].IsText())
	require.Equal(t, input, attachments[0].Content)
	prompt, attachments = runPrompt("", input, true)
	require.Equal(t, string(input), prompt)
	require.Empty(t, attachments)
	prompt, attachments = runPrompt("解释", input, false)
	require.Equal(t, string(input)+"\n\n解释", prompt)
	require.Empty(t, attachments)
}
