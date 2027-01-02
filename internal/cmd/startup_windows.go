package cmd

import (
	"fmt"
	"os"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/config"
)

func configureStartup() {
	rootCmd.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		if cmd.Flags().Lookup("sandbox") == nil {
			_ = godotenv.Load()
			startDebugServer()
		}
	}
	// NOTE: RunE is after Cobra validation but before reading stdin, opening
	// --output, or evaluating any project settings.
	for _, command := range []*cobra.Command{rootCmd, runCmd, agentCreateCmd} {
		run := command.RunE
		command.RunE = func(cmd *cobra.Command, args []string) error {
			if cmd == rootCmd {
				startDebugServer()
				return run(cmd, args)
			}
			if err := routeWindowsSandbox(cmd); err != nil {
				return fmt.Errorf("failed to start Windows sandbox: %w", err)
			}
			startWorkspaceCommand()
			return run(cmd, args)
		}
	}
}

func startWorkspaceCommand() {
	config.LoadProjectEnv()
	startDebugServer()
}

func routeWindowsSandbox(cmd *cobra.Command) error {
	received, err := acceptWindowsSandbox(cmd)
	if err != nil || received {
		return err
	}
	cwd, _ := cmd.Flags().GetString("cwd")
	startup, err := config.ReadSandboxStartupAt(cwd)
	if err != nil {
		return err
	}
	enabled, err := sandboxEnabledFromFlags(cmd, startup.Enabled)
	if err != nil || !enabled {
		return err
	}
	code, err := launchWindowsSandbox(cmd, startup)
	if err != nil {
		return err
	}
	// NOTE: The confined process has already rendered any command error.
	os.Exit(code)
	return nil
}
