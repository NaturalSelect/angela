//go:build !windows

package cmd

import (
	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
)

func startWorkspaceCommand() {}

func configureStartup() {
	rootCmd.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		if cmd.Flags().Lookup("sandbox") == nil {
			_ = godotenv.Load()
		}
	}
	startDebugServer()
}
