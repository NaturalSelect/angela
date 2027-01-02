//go:build windows && !amd64

package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

func acceptWindowsSandbox(*cobra.Command) (bool, error) { return false, nil }

func launchWindowsSandbox(*cobra.Command, config.SandboxStartup) (int, error) {
	return 0, fmt.Errorf("Windows sandboxing requires x64: %w", sandbox.ErrNotSupported)
}
