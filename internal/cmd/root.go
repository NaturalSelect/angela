package cmd

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	fang "charm.land/fang/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/charmtone"
	xstrings "github.com/charmbracelet/x/exp/strings"
	"github.com/charmbracelet/x/term"
	"github.com/pkg/browser"
	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/event"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/localgit"
	angelalog "github.com/NaturalSelect/angela/internal/log"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/projects"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/logo"
	ui "github.com/NaturalSelect/angela/internal/ui/model"
	"github.com/NaturalSelect/angela/internal/ui/styles"
	"github.com/NaturalSelect/angela/internal/version"
	"github.com/NaturalSelect/angela/internal/workspace"
)

func init() {
	rootCmd.PersistentFlags().StringP("cwd", "c", "", "Current working directory")
	rootCmd.PersistentFlags().StringP("data-dir", "D", "", "Custom angela data directory")
	rootCmd.PersistentFlags().BoolP("debug", "d", false, "Debug")
	rootCmd.PersistentFlags().Bool("data-masking", false, "Force sensitive text masking for all models; use =false to disable or omit to inherit configuration")
	rootCmd.Flags().BoolP("help", "h", false, "Help")
	// Persistent so `angela run` and other subcommands can see it too:
	// the permission ladder now has no other way to skip a prompt a
	// headless run cannot answer, so --yolo must reach every command
	// that can end up gating a permission request.
	rootCmd.PersistentFlags().BoolP("yolo", "y", false, "Automatically accept permissions (dangerous); use =false to override yolo in the system or global config")
	rootCmd.PersistentFlags().Bool("yolo-merge", false, "Auto-approve the merge tool in yolo mode (by default, merge still requires approval)")
	rootCmd.PersistentFlags().Bool("auto-accept-edits", false, "Automatically accept file edits but still ask about everything else (same as cycling Shift+Tab once)")
	rootCmd.MarkFlagsMutuallyExclusive("yolo", "auto-accept-edits")
	rootCmd.Flags().Bool("no-vscode-diff", false, "Do not open edit diffs in VS Code even when running inside its terminal")
	rootCmd.Flags().Bool("no-vscode-context", false, "Do not share the VS Code active file and selection with the model even when running inside its terminal")
	rootCmd.Flags().Bool("enable-image-tools", false, "Force the built-in ImageGenerate/ImageEdit tools on (even without Kitty inline previews) or off with =false; omit to use options.enable_image_tools or auto-detection")
	rootCmd.Flags().Bool("kitty-placeholders", false, "Force Kitty graphics Unicode placeholder support on or off (needed for inline images, and for the ImageGenerate/ImageEdit tools unless --enable-image-tools is set); omit to use options.tui.kitty_placeholders or auto-detection")
	rootCmd.Flags().Bool("show-summary", false, "Show conversation summaries expanded instead of folded to one line, or folded with =false; omit to use options.tui.show_summary")
	rootCmd.PersistentFlags().StringSlice("channels", nil, "MCP servers to enable as channels (repeatable), e.g. --channels server:webhook")
	_ = rootCmd.PersistentFlags().MarkHidden("channels")
	rootCmd.Flags().StringP("session", "s", "", "Continue a previous session by ID")
	rootCmd.Flags().BoolP("continue", "C", false, "Continue the most recent session")
	rootCmd.MarkFlagsMutuallyExclusive("session", "continue")
	addSandboxFlags(rootCmd)
	addTranslationFlag(rootCmd)

	rootCmd.AddCommand(
		runCmd,
		commitCmd,
		describeCmd,
		dirsCmd,
		projectsCmd,
		updateProvidersCmd,
		upgradeCmd,
		logsCmd,
		logoutCmd,
		schemaCmd,
		loginCmd,
		statsCmd,
		sessionCmd,
		acpCmd,
		vacuumCmd,
	)
}

// kittyPlaceholdersFlag returns the tri-state value of --kitty-placeholders:
// nil when the flag was not passed (defer to options.tui.kitty_placeholders
// or auto-detection), or a pointer to the flag's boolean value when it was.
func kittyPlaceholdersFlag(cmd *cobra.Command) *bool {
	if !cmd.Flags().Changed("kitty-placeholders") {
		return nil
	}
	v, _ := cmd.Flags().GetBool("kitty-placeholders")
	return &v
}

// showSummaryFlag returns the tri-state value of --show-summary: nil when
// the flag was not passed (defer to options.tui.show_summary), or a pointer
// to the flag's boolean value when it was.
func showSummaryFlag(cmd *cobra.Command) *bool {
	if !cmd.Flags().Changed("show-summary") {
		return nil
	}
	v, _ := cmd.Flags().GetBool("show-summary")
	return &v
}

func addTranslationFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("translate", false, "Enable translation for this run (requires options.translation.communication_language); use =false to disable or omit to inherit options.translation.enabled")
}

func optionalBoolFlag(cmd *cobra.Command, name string) *bool {
	if !cmd.Flags().Changed(name) {
		return nil
	}
	v, _ := cmd.Flags().GetBool(name)
	return &v
}

// vscodeContextFromFlags reports whether the command wants the VS Code
// context shared. Only the root command, which runs the TUI, defines
// --no-vscode-context, so every other command gets false.
func vscodeContextFromFlags(cmd *cobra.Command) bool {
	f := cmd.Flags().Lookup("no-vscode-context")
	return f != nil && f.Value.String() != "true"
}

const rootCommandName = "angela"

var rootCmd = &cobra.Command{
	Use:   rootCommandName,
	Short: "A terminal-first AI assistant for software development",
	Long:  "A glamorous, terminal-first AI assistant for software development and adjacent tasks",
	Example: `
# Run in interactive mode
angela

# Run non-interactively
angela run "Guess my 5 favorite Pokémon"

# Run a non-interactively with pipes and redirection
cat README.md | angela run "make this more glamorous" > GLAMOROUS_README.md

# Run with debug logging in a specific directory
angela --debug --cwd /path/to/project

# Run in yolo mode (auto-accept all permissions; use with care)
angela --yolo

# Run in yolo mode and also auto-approve branch merges
angela --yolo --yolo-merge

# Auto-accept file edits but still ask about commands, network, etc.
angela --auto-accept-edits

# Run without opening edit diffs in VS Code's own diff viewer
angela --no-vscode-diff

# Run without sharing the VS Code active file and selection with the model
angela --no-vscode-context

# Force-enable inline images in a terminal Angela doesn't recognize
angela --kitty-placeholders

# Use the image tools in a terminal without inline image support
angela --enable-image-tools

# Use the default OS sandbox even if disabled in the global config
angela --sandbox

# Run the sandbox even when already inside a Docker/OCI container
angela --sandbox --no-docker-sandbox

# Run with custom data directory
angela --data-dir /path/to/custom/.angela

# Continue a previous session
angela --session {session-id}

# Continue the most recent session
angela --continue
  `,
	RunE: func(cmd *cobra.Command, args []string) error {
		defer serveProfiles()()

		sessionID, _ := cmd.Flags().GetString("session")
		continueLast, _ := cmd.Flags().GetBool("continue")

		ws, cleanup, err := setupWorkspaceWithProgressBar(cmd)
		if err != nil {
			return err
		}
		defer cleanup()

		if sessionID != "" {
			sess, err := resolveWorkspaceSessionID(cmd.Context(), ws, sessionID)
			if err != nil {
				printWarnings(cmd.ErrOrStderr(), ws.StartupWarnings())
				return err
			}
			sessionID = sess.ID
		}

		event.AppInitialized()

		com := common.DefaultCommon(ws)
		com.KittyPlaceholders = kittyPlaceholdersFlag(cmd)
		com.ShowSummary = showSummaryFlag(cmd)
		model := ui.New(com, sessionID, continueLast)

		// Chrome/xdg-open inherit our stdout/stderr by default; without this,
		// their diagnostic output (e.g. from an MCP OAuth browser flow)
		// prints straight into the TUI's alt-screen and corrupts it.
		browser.Stdout = io.Discard
		browser.Stderr = io.Discard

		inputFilter := ui.NewFilter()
		var env uv.Environ = os.Environ()
		program := tea.NewProgram(
			model,
			tea.WithEnvironment(env),
			tea.WithContext(cmd.Context()),
			tea.WithFilter(inputFilter.Filter),
		)
		com.Remote = remote.New(func(msg any) { program.Send(msg) }, config.GlobalDataDir)
		defer com.Remote.Close()
		go ws.ForwardEvents(func(event any) { program.Send(event) }, program.Quit)

		if _, err := program.Run(); err != nil {
			event.Error(err)
			slog.Error("TUI run error", "error", err)
			return errors.New("Angela crashed. If metrics are enabled, we were notified about it. If you'd like to report it, please copy the stacktrace above and open an issue at https://github.com/NaturalSelect/angela/issues/new?template=bug.yml") //nolint:staticcheck
		}
		printSessionResume(model)
		return nil
	},
}

func printSessionResume(model *ui.UI) {
	out := colorprofile.NewWriter(os.Stderr, os.Environ())

	t := styles.AngelaTeal()
	angelaLogo := logo.Render(t.Logo.GradCanvas, version.Version, true, logo.Opts{
		TitleColorA:  t.Logo.TitleColorA,
		TitleColorB:  t.Logo.TitleColorB,
		VersionColor: t.Logo.VersionColor,
	})

	tw, _, _ := term.GetSize(os.Stdout.Fd())
	style := lipgloss.NewStyle().Padding(1, 3)
	contentWidth := tw - style.GetHorizontalFrameSize()

	info := angelaLogo +
		"\nThanks for using Angela! " +
		lipgloss.NewStyle().Width(contentWidth).Render(randomExitMessage())

	if id, title := model.CurrentSession(); id != "" {
		title = strings.ReplaceAll(title, "\n", " ")

		labelWidth := lipgloss.Width("Session  ")
		titleWidth := contentWidth - labelWidth
		if titleWidth > 0 {
			title = ansi.Truncate(title, titleWidth, "…")
		}

		hash := session.HashID(id)[:7]
		sessionLine := lipgloss.NewStyle().Foreground(charmtone.Charple).Render("Session  ") + title
		continueLine := lipgloss.NewStyle().Foreground(charmtone.Charple).Render("Continue ") + "angela -s " + hash
		info += "\n\n" + sessionLine + "\n" + continueLine
	}

	body := style.Width(tw).Render(info)

	fmt.Fprintln(out, body)
}

// copied from cobra:
const defaultVersionTemplate = `{{with .DisplayName}}{{printf "%s " .}}{{end}}{{printf "version %s" .Version}}
`

// randomExitMessage returns a random exit message.
func randomExitMessage() string {
	messages := []string{
		"",
		"See ya later.",
		"You look great.",
		"Have a gorgeous time.",
		"Get some rest.",
		"Come back soon.",
		"You worked handsomely.",
		"Time for a snack.",
		"Who’s hungry?",
		"That was fun.",
		"See you at breakfast?",
		"Time for a nap.",
		"Who wants some spaghetti?",
		"Take care of yourself.",
		"Remember to hydrate.",
		"Time for a swim?",
		"You’re quite glamorous, you know.",
		"Nice work.",
		"You’re a sensation.",
		"Where’s my eyeliner?",
		"It’s tea time.",
	}
	return messages[rand.IntN(len(messages))]
}

func startDebugServer() {
	if os.Getenv("ANGELA_PROFILE") != "" {
		go func() {
			slog.Info("Serving pprof at localhost:6060")
			if httpErr := http.ListenAndServe("localhost:6060", nil); httpErr != nil {
				slog.Error("Failed to pprof listen", "error", httpErr)
			}
		}()
	}
}

func Execute() {
	configureStartup()

	// FIXME: config.Load uses slog internally during provider resolution,
	// but the file-based logger isn't set up until after config is loaded
	// (because the log path depends on the data directory from config).
	// This creates a window where slog calls in config.Load leak to
	// stderr. We discard early logs here as a workaround. The proper
	// fix is to remove slog calls from config.Load and have it return
	// warnings/diagnostics instead of logging them as a side effect.
	slog.SetDefault(slog.New(slog.DiscardHandler))

	// NOTE: very hacky: we create a colorprofile writer with STDOUT, then make
	// it forward to a bytes.Buffer, write the colored wordmark to it, and then
	// finally prepend it in the version template.
	// Unfortunately cobra doesn't give us a way to set a function to handle
	// printing the version, and PreRunE runs after the version is already
	// handled, so that doesn't work either.
	// This is the only way I could find that works relatively well.
	if term.IsTerminal(os.Stdout.Fd()) {
		t := styles.AngelaTeal()
		wordmark := logo.Render(t.Logo.GradCanvas, "", false, logo.Opts{
			TitleColorA: t.Logo.TitleColorA,
			TitleColorB: t.Logo.TitleColorB,
		})

		var b bytes.Buffer
		w := colorprofile.NewWriter(os.Stdout, os.Environ())
		w.Forward = &b
		_, _ = w.WriteString("\n" + wordmark)
		rootCmd.SetVersionTemplate(b.String() + "\n\n" + defaultVersionTemplate)
	}
	if err := fang.Execute(
		context.Background(),
		rootCmd,
		fang.WithVersion(version.Version),
		fang.WithNotifySignal(os.Interrupt),
	); err != nil {
		os.Exit(1)
	}
}

// supportsProgressBar tries to determine whether the current terminal supports
// progress bars by looking into environment variables.
func supportsProgressBar() bool {
	if !term.IsTerminal(os.Stderr.Fd()) {
		return false
	}
	termProg := os.Getenv("TERM_PROGRAM")
	_, isWindowsTerminal := os.LookupEnv("WT_SESSION")

	return isWindowsTerminal || xstrings.ContainsAnyOf(strings.ToLower(termProg), "ghostty", "iterm2", "rio")
}

// setupWorkspaceWithProgressBar wraps setupLocalWorkspace with an optional
// terminal progress bar shown during initialization.
func setupWorkspaceWithProgressBar(cmd *cobra.Command) (*workspace.AppWorkspace, func(), error) {
	showProgress := supportsProgressBar()
	if showProgress {
		_, _ = fmt.Fprintf(os.Stderr, ansi.SetIndeterminateProgressBar)
	}

	ws, cleanup, err := setupLocalWorkspace(cmd)

	if showProgress {
		_, _ = fmt.Fprintf(os.Stderr, ansi.ResetProgressBar)
	}

	return ws, cleanup, err
}

// sandboxResolver builds the sandbox config once the workspace's data
// directory and permission rules are known. It reports false when no
// sandbox was requested. grants is the detected container tooling
// access.
type sandboxResolver func(workingDir, dataDir string, enabled bool, permissions *config.Permissions, grants sandbox.ContainerGrants) (sandbox.Config, bool, error)

// localWorkspaceOptions is everything openLocalWorkspace needs, so callers
// other than the cobra commands can build a workspace too.
type localWorkspaceOptions struct {
	WarningWriter    io.Writer
	TUI              bool
	Cwd              string
	Dotenv           string
	DataDir          string
	StateRoots       []string
	Debug            bool
	Yolo             *bool
	AutoAcceptEdits  bool
	YoloMerge        bool
	NoVSCodeDiff     bool
	VSCodeContext    bool
	EnableImageTools *bool
	DataMasking      *bool
	Translate        *bool
	CommitDiffRunes  *int
	NoDockerSandbox  bool
	// SandboxAllowDockerSocket grants the detected container daemon
	// sockets to the sandbox.
	SandboxAllowDockerSocket bool
	Channels                 []string
	Sandbox                  sandboxResolver
	// NonInteractive and NoBranchAgents are zero for the TUI. Only a front
	// end that cannot ask questions or hand a conversation to a branch sets
	// them.
	NonInteractive bool
	NoBranchAgents bool
	// RequireProvider makes openLocalWorkspace fail with
	// workspace.ErrAgentNotInitialized when no provider is configured,
	// before anything is started. The TUI leaves it off because it
	// onboards the user inside an unconfigured workspace.
	RequireProvider bool
}

func (o localWorkspaceOptions) permissionMode(yolo bool) permission.PermissionMode {
	if o.AutoAcceptEdits {
		return permission.ModeAutoAcceptEdits
	}
	if o.Yolo != nil {
		yolo = *o.Yolo
	}
	if yolo {
		return permission.ModeYolo
	}
	return permission.ModeManual
}

func localWorkspaceOptionsFromFlags(cmd *cobra.Command, cwd string) localWorkspaceOptions {
	debug, _ := cmd.Flags().GetBool("debug")
	autoAcceptEdits, _ := cmd.Flags().GetBool("auto-accept-edits")
	yoloMerge, _ := cmd.Flags().GetBool("yolo-merge")
	noVSCodeDiff, _ := cmd.Flags().GetBool("no-vscode-diff")
	channels, _ := cmd.Flags().GetStringSlice("channels")
	dataDir, _ := cmd.Flags().GetString("data-dir")
	stateRoots, _ := cmd.Flags().GetStringSlice("sandbox-rw")
	noDockerSandbox, _ := cmd.Flags().GetBool("no-docker-sandbox")
	allowDockerSocket, _ := cmd.Flags().GetBool("sandbox-allow-docker-socket")

	dotenv, _ := filepath.Abs(".env")
	return localWorkspaceOptions{
		Dotenv:                   dotenv,
		WarningWriter:            cmd.ErrOrStderr(),
		TUI:                      cmd.Name() == rootCommandName,
		Cwd:                      cwd,
		DataDir:                  dataDir,
		StateRoots:               stateRoots,
		Debug:                    debug,
		Yolo:                     optionalBoolFlag(cmd, "yolo"),
		AutoAcceptEdits:          autoAcceptEdits,
		YoloMerge:                yoloMerge,
		NoVSCodeDiff:             noVSCodeDiff,
		VSCodeContext:            vscodeContextFromFlags(cmd),
		EnableImageTools:         optionalBoolFlag(cmd, "enable-image-tools"),
		DataMasking:              optionalBoolFlag(cmd, "data-masking"),
		Translate:                optionalBoolFlag(cmd, "translate"),
		CommitDiffRunes:          commitDiffRunesFlag(cmd),
		NoDockerSandbox:          noDockerSandbox,
		SandboxAllowDockerSocket: allowDockerSocket,
		Channels:                 channels,
		Sandbox: func(workingDir, dataDir string, enabled bool, permissions *config.Permissions, grants sandbox.ContainerGrants) (sandbox.Config, bool, error) {
			if runtime.GOOS == "windows" && cmd.Name() == rootCommandName {
				enabled, err := sandboxEnabledFromFlags(cmd, enabled)
				if err != nil || !enabled {
					return sandbox.Config{}, false, err
				}
				if allowDockerSocket {
					return sandbox.Config{}, false, errors.New("PSEC cannot grant container sockets")
				}
				return applySandboxFlags(windowsGrants(workingDir, dataDir, config.GlobalWorkspaceDir()), cmd, workingDir, permissions), true, nil
			}
			return sandboxConfigFromFlags(cmd, workingDir, dataDir, enabled, permissions, grants)
		},
	}
}

// setupLocalWorkspace creates an in-process app.App and wraps it in an
// AppWorkspace.
func setupLocalWorkspace(cmd *cobra.Command) (*workspace.AppWorkspace, func(), error) {
	o := localWorkspaceOptionsFromFlags(cmd, "")
	cwd, err := ResolveCwd(cmd)
	if err != nil {
		return nil, nil, err
	}
	o.Cwd = cwd
	ws, cleanup, err := openLocalWorkspace(cmd.Context(), o)
	if err != nil {
		return nil, nil, err
	}
	return ws, cleanup, nil
}

// openLocalWorkspace builds an AppWorkspace for o.Cwd. The returned cleanup
// shuts the app down, which AppWorkspace.Shutdown does as well.
func openLocalWorkspace(ctx context.Context, o localWorkspaceOptions) (ws *workspace.AppWorkspace, cleanup func(), err error) {
	worker, err := o.startExecution(ctx)
	if err != nil {
		if o.WarningWriter != nil {
			printWarnings(o.WarningWriter, config.StartupWarnings())
		}
		return nil, nil, err
	}
	if worker != nil {
		defer func() {
			if ws == nil {
				_ = worker.Close()
			}
		}()
	}
	var repository localgit.Repository
	var launchEnv []string
	if o.TUI {
		repository = localgit.New(o.Cwd)
		// NOTE: Project settings must not choose host executables or the editor.
		launchEnv = os.Environ()
		// NOTE: Otherwise the interpreter looks up the process home at run time.
		if _, ok := os.LookupEnv("HOME"); !ok {
			launchEnv = append(launchEnv, "HOME="+home.Dir())
		}
	}
	if o.Dotenv != "" {
		if err := config.LoadWorkspaceEnv(ctx, worker, o.Dotenv); err != nil {
			return nil, nil, err
		}
	}
	store, err := config.LoadWorkspace(ctx, o.Cwd, o.DataDir, o.Debug, worker)
	if err != nil {
		return nil, nil, err
	}

	// NOTE: Only a successful TUI startup can deliver these in Init.
	warnings := store.Warnings()
	defer func() {
		if o.WarningWriter != nil && (ws == nil || !o.TUI) {
			printWarnings(o.WarningWriter, warnings)
		}
	}()

	cfg := store.Config()
	if sandbox.Enforced() {
		status := sandbox.CurrentStatus(o.NoDockerSandbox)
		if status.Backend == sandbox.BackendPSEC {
			if !status.AllowsWriteDirectory(cfg.Options.DataDirectory) {
				return nil, nil, fmt.Errorf("data directory %q is outside the Windows sandbox; use --data-dir or --sandbox-rw", cfg.Options.DataDirectory)
			}
			// NOTE: Project rules must never rebuild the startup policy.
			o.Sandbox = nil
		}
	}

	// NOTE: This must stay ahead of everything that starts something, so a
	// workspace that is built only to be dropped never opens the database or
	// starts MCP servers.
	if o.RequireProvider && !cfg.IsConfigured() {
		return nil, nil, workspace.ErrAgentNotInitialized
	}

	if worker != nil && !o.TUI {
		// NOTE: ACP can retry an unconfigured project. Only enter the
		// irreversible parent sandbox once the provider check has passed.
		fixed := worker.State().Policy.Config
		if runtime.GOOS == "linux" {
			fixed.Deny = nil
		}
		if err := sandbox.New(true).EnterSandbox(fixed); err != nil {
			return nil, nil, fmt.Errorf("failed to enter sandbox: %w", err)
		}
	}

	if o.Translate != nil {
		if err := store.SetTranslationEnabled(*o.Translate); err != nil {
			return nil, nil, err
		}
	}

	overrides := store.Overrides()
	overrides.PermissionMode = o.permissionMode(cfg.Yolo)
	overrides.EnabledChannels = o.Channels
	overrides.NoDockerSandbox = o.NoDockerSandbox
	overrides.YoloMerge = o.YoloMerge
	overrides.NoVSCodeDiff = o.NoVSCodeDiff
	overrides.VSCodeContext = o.VSCodeContext
	overrides.EnableImageTools = o.EnableImageTools
	overrides.DataMasking = o.DataMasking
	overrides.SandboxAllowDockerSocket = o.SandboxAllowDockerSocket
	overrides.CommitDiffRunes = o.CommitDiffRunes
	overrides.NonInteractive = o.NonInteractive
	overrides.NoBranchAgents = o.NoBranchAgents
	if o.TUI {
		overrides.Env = launchEnv
		overrides.MaxConcurrentSubagents = config.DefaultMaxConcurrentSubagents
	}

	if worker != nil {
		if err := checkStatePaths(statePaths(cfg.Options.DataDirectory, config.GlobalWorkspaceDir())); err != nil {
			return nil, nil, err
		}
	}
	if err := os.MkdirAll(cfg.Options.DataDirectory, 0o700); err != nil {
		return nil, nil, fmt.Errorf("failed to create data directory: %q %w", cfg.Options.DataDirectory, err)
	}

	// NOTE: The global directory must exist before sandbox path discovery.
	if err := store.EnsureOAuthProtection(); err != nil {
		warnings = append(warnings, err.Error())
	}

	gitIgnorePath := filepath.Join(cfg.Options.DataDirectory, ".gitignore")
	ignore, err := os.OpenFile(gitIgnorePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err == nil {
		_, writeErr := ignore.WriteString("*\n")
		err = errors.Join(writeErr, ignore.Close())
	}
	if err != nil && !os.IsExist(err) {
		return nil, nil, fmt.Errorf("failed to create .gitignore file: %q %w", gitIgnorePath, err)
	}

	if err := projects.Register(o.Cwd, cfg.Options.DataDirectory); err != nil {
		slog.Warn("Failed to register project", "error", err)
	}

	conn, err := db.Connect(ctx, cfg.Options.DataDirectory)
	if err != nil {
		return nil, nil, err
	}

	logFile := filepath.Join(cfg.Options.DataDirectory, "logs", "angela.log")
	angelalog.Setup(logFile, o.Debug || cfg.Options.Debug)

	// Discover the workspace's initial skills before app.New.
	discoveryCfg := localSkillsDiscoveryConfig(store)
	allSkills, activeSkills, skillStates, err := discoveryCfg.Discover(ctx)
	if err != nil {
		_ = db.Release(cfg.Options.DataDirectory)
		return nil, nil, err
	}
	skillsMgr := skills.NewManager(
		allSkills, activeSkills, skillStates,
		skills.WithResolvedPaths(discoveryCfg.ResolvePaths()),
		skills.WithWorkingDir(discoveryCfg.WorkingDir),
		skills.WithDiscoverySource(func() skills.DiscoveryConfig {
			return localSkillsDiscoveryConfig(store)
		}),
	)

	appInstance, err := app.New(ctx, conn, store, skillsMgr)
	if err != nil {
		// NOTE: Release, not conn.Close. A closed handle left in the pool is
		// what the next Connect for this directory would be given.
		_ = db.Release(cfg.Options.DataDirectory)
		slog.Error("Failed to create app instance", "error", err)
		return nil, nil, err
	}

	if shouldEnableMetrics(cfg) {
		event.Init()
	}

	ws = workspace.NewAppWorkspace(appInstance, store, warnings...)
	ws.Repository = repository
	cleanup = func() { appInstance.Shutdown() }
	return ws, cleanup, nil
}

// localSkillsDiscoveryConfig adapts a *config.ConfigStore to the inputs
// skills.DiscoverFromConfig expects.
func localSkillsDiscoveryConfig(store *config.ConfigStore) skills.DiscoveryConfig {
	opts := store.Config().Options
	var paths, disabled []string
	if opts != nil {
		paths = opts.SkillsPaths
		disabled = opts.DisabledSkills
	}
	var resolver func(string) (string, error)
	if r := store.Resolver(); r != nil {
		resolver = r.ResolveValue
	}
	return skills.DiscoveryConfig{
		Worker:         store.Execution(),
		SkillsPaths:    paths,
		DisabledSkills: disabled,
		WorkingDir:     store.WorkingDir(),
		Resolver:       resolver,
	}
}

func shouldEnableMetrics(cfg *config.Config) bool {
	if v, _ := strconv.ParseBool(os.Getenv("ANGELA_DISABLE_METRICS")); v {
		return false
	}
	if v, _ := strconv.ParseBool(os.Getenv("DO_NOT_TRACK")); v {
		return false
	}
	if cfg.Options.DisableMetrics {
		return false
	}
	return true
}

func MaybePrependStdin(prompt string) (string, error) {
	input, err := readRunStdin()
	if err != nil {
		return prompt, err
	}
	combined, _ := runPrompt(prompt, input, false)
	return combined, nil
}

func readRunStdin() ([]byte, error) {
	if term.IsTerminal(os.Stdin.Fd()) {
		return nil, nil
	}
	fi, err := os.Stdin.Stat()
	if err != nil {
		return nil, err
	}
	// Check if stdin is a named pipe ( | ) or regular file ( < ).
	if fi.Mode()&os.ModeNamedPipe == 0 && !fi.Mode().IsRegular() {
		return nil, nil
	}
	return io.ReadAll(os.Stdin)
}

type sessionLookup interface {
	GetSession(ctx context.Context, sessionID string) (session.Session, error)
	ListSessions(ctx context.Context) ([]session.Session, error)
}

// resolveWorkspaceSessionID resolves a full UUID, full hash, or hash prefix.
func resolveWorkspaceSessionID(ctx context.Context, ws sessionLookup, id string) (session.Session, error) {
	if sess, err := ws.GetSession(ctx, id); err == nil {
		return sess, nil
	}

	sessions, err := ws.ListSessions(ctx)
	if err != nil {
		return session.Session{}, err
	}

	var matches []session.Session
	for _, s := range sessions {
		hash := session.HashID(s.ID)
		if hash == id || strings.HasPrefix(hash, id) {
			matches = append(matches, s)
		}
	}

	switch len(matches) {
	case 0:
		return session.Session{}, fmt.Errorf("session not found: %s", id)
	case 1:
		return matches[0], nil
	default:
		return session.Session{}, fmt.Errorf("session ID %q is ambiguous (%d matches)", id, len(matches))
	}
}

func ResolveCwd(cmd *cobra.Command) (string, error) {
	if cwd, _ := cmd.Flags().GetString("cwd"); cwd != "" {
		if err := os.Chdir(cwd); err != nil {
			return "", fmt.Errorf("failed to change directory: %w", err)
		}
	}
	// NOTE: A relative flag must not be applied twice.
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current working directory: %w", err)
	}
	return cwd, nil
}

func createDotAngelaDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create data directory: %q %w", dir, err)
	}

	gitIgnorePath := filepath.Join(dir, ".gitignore")
	content, err := os.ReadFile(gitIgnorePath)

	// create or update if old version
	if os.IsNotExist(err) || string(content) == oldGitIgnore {
		if err := os.WriteFile(gitIgnorePath, []byte(defaultGitIgnore), 0o644); err != nil {
			return fmt.Errorf("failed to create .gitignore file: %q %w", gitIgnorePath, err)
		}
	}

	return nil
}

//go:embed gitignore/old
var oldGitIgnore string

//go:embed gitignore/default
var defaultGitIgnore string
