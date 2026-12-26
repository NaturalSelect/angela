package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/config"
)

func init() {
	configCmd.AddCommand(configValidateCmd)
	rootCmd.AddCommand(configCmd)
}

var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Inspect and validate configuration",
}

var configValidateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Load all configuration layers and report errors and warnings",
	Long: `Load the effective configuration the same way angela itself does —
merging system, shared and private global, project and workspace files — and
report what happened:

  - hard errors that would stop angela from starting
  - warnings for configuration that loaded but was ignored or adjusted,
    such as an agent override dropped for an unrecognized field

A warning does not fail the command; angela would start anyway, just not
with the setting the warning refers to. Warnings go to stderr. This command
checks the global .gitignore for OAuth protection without changing it.

Loading configuration can have side effects also seen when running
"angela models" or "angela agent list": it may fetch the provider catalog
from Catwalk (unless ANGELA_DISABLE_PROVIDER_AUTO_UPDATE is set).`,
	Example: `# Validate the effective configuration
angela config validate`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cwd, err := ResolveCwd(cmd)
		if err != nil {
			return err
		}

		dataDir, _ := cmd.Flags().GetString("data-dir")
		debug, _ := cmd.Flags().GetBool("debug")

		// NOTE: Some diagnostics are still only reported through slog.
		collector := &warnCollector{}
		prev := slog.Default()
		slog.SetDefault(slog.New(collector))
		defer slog.SetDefault(prev)

		store, err := config.Init(cwd, dataDir, debug)
		if err != nil {
			printWarnings(cmd.ErrOrStderr(), collector.messages())
			return err
		}

		paths := store.LoadedPaths()
		for _, p := range paths {
			fmt.Fprintln(cmd.OutOrStdout(), "loaded:", p)
		}

		warnings := append(collector.messages(), store.Warnings()...)
		if err := store.CheckOAuthProtection(); err != nil {
			warnings = append(warnings, err.Error())
		}
		count := printWarnings(cmd.ErrOrStderr(), warnings)
		fmt.Fprintf(cmd.OutOrStdout(), "ok: %d file(s) loaded, %d warning(s)\n", len(paths), count)
		return nil
	},
}

func printWarnings(w io.Writer, warnings []string) int {
	seen := make(map[string]bool, len(warnings))
	for _, warning := range warnings {
		if warning == "" || seen[warning] {
			continue
		}
		seen[warning] = true
		fmt.Fprintln(w, "warning:", warning)
	}
	return len(seen)
}

// warnCollector is a slog.Handler that captures warning-and-above log
// records instead of letting them reach Execute's discard handler, so
// configValidateCmd can print them instead of silently losing them.
type warnCollector struct {
	mu  sync.Mutex
	msg []string
}

func (c *warnCollector) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (c *warnCollector) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn && r.Message == config.UnusedSlotWarning {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		// NOTE: Do not expose credential attributes in validation output.
		switch strings.ToLower(a.Key) {
		case "api_key", "oauth", "oauth_token", "access_token", "refresh_token", "oauth_client_secret", "authorization":
			return true
		}
		fmt.Fprintf(&sb, " %s=%v", a.Key, a.Value.Any())
		return true
	})

	c.mu.Lock()
	c.msg = append(c.msg, sb.String())
	c.mu.Unlock()
	return nil
}

func (c *warnCollector) WithAttrs(_ []slog.Attr) slog.Handler { return c }

func (c *warnCollector) WithGroup(_ string) slog.Handler { return c }

func (c *warnCollector) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.msg...)
}
