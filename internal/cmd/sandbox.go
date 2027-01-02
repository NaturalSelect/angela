package cmd

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

// sandboxFlagNames lists the --sandbox-* refinement flags, i.e. every
// sandbox flag except the --sandbox switch itself.
var sandboxFlagNames = []string{"sandbox-rw", "sandbox-ro", "sandbox-deny", "sandbox-no-network"}

// addSandboxFlags registers the --sandbox flag and its refinements on
// cmd.
func addSandboxFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("sandbox", config.DefaultSandboxEnabled, "Restrict the execution worker or fixed-policy process with Landlock on Linux, Seatbelt on macOS or startup-only PSEC on supported Windows x64 hosts. ACP requires mid-process entry. Use --sandbox=false to override the configured default")
	cmd.Flags().StringSlice("sandbox-rw", nil, "Additional read-write directory for --sandbox, on top of the default set (repeatable)")
	cmd.Flags().StringSlice("sandbox-ro", nil, "Additional read-only directory for --sandbox, on top of the default set (repeatable)")
	cmd.Flags().StringArray("sandbox-deny", nil, "Deny access to another existing file or directory in addition to the default SSH and GPG exclusions (repeatable)")
	cmd.Flags().Bool("sandbox-no-network", false, "Block network access for sandboxed shell children, not ! commands or provider requests (Linux only; use --no-docker-sandbox in containers). Rejected on macOS and Windows")
	cmd.Flags().Bool("no-docker-sandbox", false, "Do not treat an existing Docker/OCI container as sufficient sandboxing; apply Landlock restriction as well, both under --sandbox and for the /sandbox command")
	cmd.Flags().Bool("sandbox-allow-docker-socket", false, "Grant detected Docker/Podman daemon sockets on Unix. This lets containers mount any host path. Rejected by the Windows sandbox")
}

func sandboxEnabledFromFlags(cmd *cobra.Command, enabled bool) (bool, error) {
	if cmd.Flags().Lookup("sandbox") == nil {
		return false, nil
	}
	if override := optionalBoolFlag(cmd, "sandbox"); override != nil {
		enabled = *override
	}
	if !enabled {
		for _, name := range sandboxFlagNames {
			if cmd.Flags().Changed(name) {
				return false, fmt.Errorf("--%s requires --sandbox", name)
			}
		}
	}
	return enabled, nil
}

func sandboxConfigFromFlags(cmd *cobra.Command, workingDir, dataDir string, enabled bool, permissions *config.Permissions, grants sandbox.ContainerGrants) (sandbox.Config, bool, error) {
	enabled, err := sandboxEnabledFromFlags(cmd, enabled)
	if err != nil || !enabled {
		return sandbox.Config{}, false, err
	}

	cfg := sandbox.DefaultConfig(workingDir, dataDir, filepath.Dir(config.GlobalConfig())).WithContainerGrants(grants)
	return applySandboxFlags(cfg, cmd, workingDir, permissions), true, nil
}

// NOTE: Literal files must stay separate from directory grants.
func applySandboxFlags(cfg sandbox.Config, cmd *cobra.Command, workingDir string, permissions *config.Permissions) sandbox.Config {
	rw, _ := cmd.Flags().GetStringSlice("sandbox-rw")
	ro, _ := cmd.Flags().GetStringSlice("sandbox-ro")
	deny, _ := cmd.Flags().GetStringArray("sandbox-deny")
	noNetwork, _ := cmd.Flags().GetBool("sandbox-no-network")

	cfg.ReadWrite = sandbox.DedupePaths(append(cfg.ReadWrite, rw...))
	cfg.ReadOnly = sandbox.DedupePaths(append(cfg.ReadOnly, ro...))
	// GetStringArray reports a single --sandbox-deny= as an empty slice.
	// Keep it for validation instead of silently dropping the exclusion.
	if len(deny) == 0 && cmd.Flags().Changed("sandbox-deny") {
		deny = []string{""}
	}
	cfg.Deny = slices.Concat(cfg.Deny, deny)
	if noNetwork {
		cfg.AllowNetwork = false
	}
	if permissions != nil {
		permissions.AddSandboxPaths(&cfg, workingDir)
	}
	return cfg
}

// Warn about grants that ruleSet.existing drops for missing paths.
// Missing exclusions instead fail validation in sandbox.PreparePolicy.
func warnMissingSandboxPaths(cfg sandbox.Config) {
	for _, p := range slices.Concat(cfg.ReadWrite, cfg.ReadOnly, cfg.ReadWriteFiles, cfg.ReadOnlyFiles, cfg.UnixSockets) {
		if _, err := os.Stat(p); err != nil {
			slog.Warn("Sandbox path does not exist, restriction will not apply to it", "path", p)
		}
	}
}
