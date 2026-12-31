//go:build !windows

package cmd

func startWorkspaceCommand() {}

func configureStartup() {
	startDebugServer()
}
