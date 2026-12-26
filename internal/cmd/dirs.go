package cmd

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/exp/charmtone"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/config"
)

var dirsCmd = &cobra.Command{
	Use:   "dirs",
	Short: "Show config file paths in merge order",
	Long: `Show system and global config paths, including the shared and private
files, followed by project files discovered up to the project root.`,
	Example: `angela dirs`,
	Run: func(cmd *cobra.Command, args []string) {
		entries := collectDirs(cmd)
		if term.IsTerminal(os.Stdout.Fd()) {
			printDirs(cmd, entries)
			return
		}
		for _, e := range entries {
			fmt.Fprintln(cmd.OutOrStdout(), e)
		}
	},
}

func collectDirs(cmd *cobra.Command) []string {
	cwd, err := ResolveCwd(cmd)
	if err != nil {
		return []string{config.GlobalConfig(), config.GlobalPrivateConfig()}
	}
	// NOTE: Platforms without a system config use an empty path.
	return slices.DeleteFunc(config.ProjectConfigs(cwd), func(p string) bool { return p == "" })
}

func printDirs(cmd *cobra.Command, dirs []string) {
	labelStyle := lipgloss.NewStyle().Bold(true).Foreground(charmtone.Charple)
	out := cmd.OutOrStdout()
	labels := make([]string, len(dirs))
	longest := 0
	for i, path := range dirs {
		switch {
		case path == config.GlobalConfig():
			labels[i] = "Global (shared):"
		case path == config.GlobalPrivateConfig():
			labels[i] = "Global (private):"
		case i == 0:
			labels[i] = "System:"
		default:
			labels[i] = "Project:"
		}
		longest = max(longest, len(labels[i]))
	}

	for i, d := range dirs {
		fmt.Fprintln(out, labelStyle.Render(labels[i])+strings.Repeat(" ", longest-len(labels[i])), d)
	}
	fmt.Fprintln(out, lipgloss.NewStyle().Foreground(charmtone.Squid).Render("Configs merge from top to bottom"))
}
