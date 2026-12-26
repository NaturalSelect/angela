package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// newAgentTestCmd builds a standalone command carrying only the flags
// agentListCmd's RunE reads directly, the same way newModelsTestCmd
// does for modelsCmd.
func newAgentTestCmd(t *testing.T, cwd, dataDir string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.Flags().String("cwd", cwd, "")
	cmd.Flags().String("data-dir", dataDir, "")
	cmd.Flags().Bool("debug", false, "")
	return cmd
}

func TestAgentListCmd_ListsBuiltinAndCustomAgents(t *testing.T) {
	isolateSessionEnv(t)
	cwd, err := os.Getwd()
	require.NoError(t, err)

	body := `{
  "slots": {
    "shared": {"provider": "acme", "model": "large-model"},
    "快速": {"provider": "acme", "model": "small-model"},
    "inherited": {"provider": "acme", "model": "small-model"}
  },
  "agents": {
    "myagent": {
      "description": "Custom test agent for listing",
      "mode": "subagent",
      "model": {"slot": "main"}
    },
    "reviewer": {"model": {"slot": "shared"}},
    "quick": {"description":"Fast review", "model":{"slot":"快速"}},
    "follower": {"model": {"inherited": true}},
    "literal": {"model": {"slot": "inherited"}},
    "preset": {"model": {"variant": ["fast"]}}
  }
}`
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "angela.json"), []byte(body), 0o644))

	cmd := newAgentTestCmd(t, cwd, t.TempDir())
	getOutput := swapStdoutPipe(t)

	err = agentListCmd.RunE(cmd, nil)
	require.NoError(t, err)

	out := getOutput()
	require.Contains(t, out, "ID")
	require.Contains(t, out, "MODE")
	require.Contains(t, out, "MODEL")
	require.Contains(t, out, "DESCRIPTION")
	require.Contains(t, out, "coder")
	require.Contains(t, out, "primary")
	require.Regexp(t, `myagent\s+subagent\s+main\s+Custom test agent for listing`, out)
	require.Regexp(t, `reviewer\s+subagent\s+shared\s`, out)
	require.Regexp(t, `follower\s+subagent\s+inherited\s`, out)
	require.Regexp(t, `literal\s+subagent\s+slot:inherited\s`, out)
	require.Regexp(t, `preset\s+subagent\s+main\s`, out)
	require.Regexp(t, `quick\s+subagent\s+快速\s+Fast review`, out)
	column := func(description string) int {
		prefix, _, found := strings.Cut(out, description)
		require.True(t, found)
		return ansi.StringWidth(prefix[strings.LastIndexByte(prefix, '\n')+1:])
	}
	require.Equal(t, column("DESCRIPTION"), column("Custom test agent for listing"))
	require.Equal(t, column("DESCRIPTION"), column("Fast review"))
}

// TestAgentListCmd_ResolveCwdErrorPropagates covers the ResolveCwd
// error path: an explicit --cwd flag pointing at a non-existent
// directory must fail the command before any config loading is
// attempted.
func TestAgentListCmd_ResolveCwdErrorPropagates(t *testing.T) {
	isolateSessionEnv(t)
	cmd := newAgentTestCmd(t, filepath.Join(t.TempDir(), "does-not-exist"), t.TempDir())

	err := agentListCmd.RunE(cmd, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to change directory")
}

// TestAgentListCmd_PropagatesConfigLoadError covers the error return
// from config.Init: a malformed angela.json must fail the command
// rather than being silently ignored.
func TestAgentListCmd_PropagatesConfigLoadError(t *testing.T) {
	isolateSessionEnv(t)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "angela.json"), []byte("{not valid json"), 0o644))

	cmd := newAgentTestCmd(t, cwd, t.TempDir())

	err = agentListCmd.RunE(cmd, nil)
	require.Error(t, err)
}
