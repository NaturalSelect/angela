package cmd

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/localgit"
	"github.com/NaturalSelect/angela/internal/stagedcommit"
)

func init() {
	commitCmd.Flags().Int("max-diff-runes", 0, "Maximum characters (runes) of the staged diff sent to the model; overrides options.commit_diff_runes (default 48000)")
}

// commitDiffRunesFlag returns the value of --max-diff-runes, or nil when the
// flag was not passed or the command does not define it, so
// options.commit_diff_runes applies.
func commitDiffRunesFlag(cmd *cobra.Command) *int {
	if !cmd.Flags().Changed("max-diff-runes") {
		return nil
	}
	v, _ := cmd.Flags().GetInt("max-diff-runes")
	return &v
}

var commitCmd = &cobra.Command{
	Use:   "commit",
	Short: "Commit staged changes with a generated message",
	Long: `Generate a commit message for the staged changes and commit them, without
opening the interactive UI. This is the command-line counterpart of /commit:
the commit is signed off, repository git hooks are skipped, and nothing
happens unless changes are staged.`,
	Example: `# Stage some changes, then commit them with a generated message
git add internal/cmd
angela commit

# Send more of a large diff to the model
angela commit --max-diff-runes 100000`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()

		if n := commitDiffRunesFlag(cmd); n != nil && *n < 1 {
			return fmt.Errorf("--max-diff-runes must be positive, got %d", *n)
		}

		// NOTE: Resolved to an absolute path before setup because
		// ResolveCwd changes the process directory, which would
		// invalidate a relative --cwd for every later use.
		cwdFlag, _ := cmd.Flags().GetString("cwd")
		repoDir, err := filepath.Abs(cwdFlag)
		if err != nil {
			return fmt.Errorf("failed to resolve working directory: %w", err)
		}

		repo := localgit.New(repoDir)
		diff, err := repo.StagedDiff(ctx)
		if errors.Is(err, stagedcommit.ErrNotRepository) {
			return fmt.Errorf("%s is not inside a git repository", repoDir)
		}
		if err != nil {
			return err
		}

		ws, cleanup, err := setupLocalWorkspace(cmd)
		if err != nil {
			return err
		}
		defer cleanup()

		if !ws.Config().IsConfigured() {
			return fmt.Errorf("no providers configured - please run 'angela' to set up a provider interactively")
		}

		message, err := ws.AgentGenerateCommitMessage(ctx, "", diff)
		if err != nil {
			return fmt.Errorf("failed to generate commit message: %w", err)
		}

		return repo.CommitStagedTo(ctx, message, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}
