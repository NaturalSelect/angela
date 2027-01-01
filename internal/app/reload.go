package app

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/skills"
)

// ReloadReport describes what a reload picked up.
type ReloadReport struct {
	ConfigPaths []string
	Skills      skills.ReloadDiff
	// SkillsReloaded is false when the app has no skills manager or the
	// manager could not rediscover skills.
	SkillsReloaded bool
	MCPServers     int
	Warnings       []string
}

// String renders the report as a short multi-line summary for the user and
// the model.
func (r ReloadReport) String() string {
	var b strings.Builder
	b.WriteString("Reloaded from disk.\n")
	fmt.Fprintf(&b, "Config files: %d\n", len(r.ConfigPaths))
	if r.SkillsReloaded {
		fmt.Fprintf(&b, "Skills: %d active (was %d)", r.Skills.After, r.Skills.Before)
		if len(r.Skills.Added) > 0 {
			fmt.Fprintf(&b, ", added %s", strings.Join(r.Skills.Added, ", "))
		}
		if len(r.Skills.Removed) > 0 {
			fmt.Fprintf(&b, ", removed %s", strings.Join(r.Skills.Removed, ", "))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "MCP servers configured: %d\n", r.MCPServers)
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "Warning: %s\n", w)
	}
	b.WriteString("Not reloaded: permission rules, LSP server definitions (use LSPRestart), TUI startup options. Changes apply from the next turn.")
	return b.String()
}

// Reload re-reads the configuration from disk, rediscovers skills, refreshes
// the sub-agent dispatch table and reconciles MCP servers against the new
// config. A configuration that fails to load aborts the reload and leaves
// every other piece of state as it was.
func (app *App) Reload(ctx context.Context) (ReloadReport, error) {
	app.reloadMu.Lock()
	defer app.reloadMu.Unlock()

	release, err := app.Admit()
	if err != nil {
		return ReloadReport{}, err
	}
	defer release()
	if err := app.config.ReloadFromDisk(ctx); err != nil {
		return ReloadReport{}, err
	}
	if app.Worker != nil {
		if err := app.configureWorker(ctx, app.Worker); err != nil {
			app.Worker.RejectSettings(err)
			return ReloadReport{}, fmt.Errorf("execution blocked after configuration update: %w", err)
		}
	}
	return app.refreshServices(ctx), nil
}

// NOTE: A credential save can publish the entire config. Reading it again
// would rerun command substitutions and invalidate the checked candidate.
func (app *App) ReconcileConfig() {
	app.reloadMu.Lock()
	defer app.reloadMu.Unlock()
	if app.Worker != nil {
		if err := app.configureWorker(app.globalCtx, app.Worker); err != nil {
			app.Worker.RejectSettings(err)
			slog.Error("Failed to update execution settings", "error", err)
			return
		}
	}
	app.refreshServices(app.globalCtx)
}

func (app *App) refreshServices(ctx context.Context) ReloadReport {
	report := ReloadReport{
		ConfigPaths: app.config.LoadedPaths(),
		MCPServers:  len(app.config.Config().MCP),
	}

	for _, warning := range append(app.config.Warnings(), app.config.TranslationPolicy().Warning) {
		if warning != "" && !slices.Contains(report.Warnings, warning) {
			report.Warnings = append(report.Warnings, warning)
		}
	}

	if app.Skills != nil {
		diff, err := app.Skills.Reload()
		if err != nil {
			slog.Warn("Failed to reload skills", "error", err)
			report.Warnings = append(report.Warnings, fmt.Sprintf("skills were not reloaded: %v", err))
		} else {
			report.Skills = diff
			report.SkillsReloaded = true
		}
	}

	if app.AgentCoordinator != nil {
		if err := app.AgentCoordinator.UpdateModels(ctx); err != nil {
			slog.Warn("Failed to refresh agents after reload", "error", err)
			report.Warnings = append(report.Warnings, fmt.Sprintf("agents were not refreshed: %v", err))
		}
	}

	// NOTE: MCP sessions live as long as the context they are started with,
	// so this must be the app context and not the caller's.
	app.MCPClients.Reinitialize(app.globalCtx, app.config)

	return report
}

// reloadForTool adapts Reload to the signature the AngelaReload tool expects.
func (app *App) reloadForTool(ctx context.Context) (string, error) {
	report, err := app.Reload(ctx)
	if err != nil {
		return "", err
	}
	summary := report.String()
	n := notify.Notification{Type: notify.TypeConfigReloaded}
	if len(report.Warnings) > 0 {
		n.Message = summary
	}
	app.agentNotifications.Publish(pubsub.UpdatedEvent, n)
	return summary, nil
}
