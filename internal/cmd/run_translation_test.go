package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestRunEmptyStdin(t *testing.T) {
	for _, source := range []string{"file", "pipe"} {
		for _, translate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/translate=%t", source, translate), func(t *testing.T) {
				isolateSessionEnv(t)
				if source == "pipe" {
					swapStdinPipe(t, "")
				} else {
					file, err := os.CreateTemp(t.TempDir(), "stdin")
					require.NoError(t, err)
					original := os.Stdin
					os.Stdin = file
					t.Cleanup(func() { os.Stdin = original })
				}
				defer os.Stdin.Close()
				input, err := readRunStdin()
				require.NoError(t, err)
				require.NotNil(t, input)
				require.Empty(t, input)
				prompt, attachments := runPrompt("explain", input, translate)
				require.Equal(t, "explain", prompt)
				require.Empty(t, attachments)

				cmd := &cobra.Command{}
				cmd.SetContext(t.Context())
				addTranslationFlag(cmd)
				require.NoError(t, cmd.Flags().Set("translate", fmt.Sprint(translate)))
				output := filepath.Join(t.TempDir(), "answer")
				cmd.Flags().String("output", output, "")
				cmd.Flags().String("cwd", "missing-workspace", "")
				require.EqualError(t, runCmd.RunE(cmd, nil), "no prompt provided")
				require.NoFileExists(t, output)
				require.NoDirExists(t, ".angela")
			})
		}
	}
}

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
