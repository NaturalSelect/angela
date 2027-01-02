package cmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/containermcp"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/scratch"
	"github.com/NaturalSelect/angela/internal/shim"
)

func workspaceDefaults(cwd, data string, startup config.SandboxStartup) sandbox.Config {
	profile := sandbox.DefaultConfig
	if runtime.GOOS == "windows" {
		profile = windowsGrants
	}
	cfg := profile(cwd, data, startup.GlobalDirectory)
	cfg.ProtectedFiles = startup.TrustedConfigFiles()
	if startup.Permissions != nil {
		startup.Permissions.AddSandboxPaths(&cfg, cwd)
	}
	return cfg
}

func windowsGrants(cwd, data, global string) sandbox.Config {
	return sandbox.Config{
		ReadWrite:    sandbox.DedupePaths([]string{cwd, data}),
		ReadOnly:     sandbox.DedupePaths([]string{global}),
		Deny:         sandbox.DefaultDenyPaths(),
		AllowNetwork: true,
	}
}

type fixedWorkerKey struct{}

type fixedWorker struct {
	dataDir   string
	globalDir string
	connect   func(context.Context) (*shim.Supervisor, error)
}

func fixedHostConfig(cfg sandbox.Config, global string) sandbox.Config {
	// NOTE: Only the confined parent persists global settings and tokens.
	cfg.ProtectedFiles = nil
	cfg.ReadWrite = append(cfg.ReadWrite, global)
	if runtime.GOOS == "linux" {
		cfg.Deny = nil
	}
	return cfg
}

func (o *localWorkspaceOptions) startExecution(ctx context.Context) (*shim.Supervisor, error) {
	if sandbox.Enforced() && runtime.GOOS == "windows" {
		fixed, ok := ctx.Value(fixedWorkerKey{}).(fixedWorker)
		if !ok {
			return nil, errors.New("missing fixed Windows execution worker")
		}
		worker, err := fixed.connect(ctx)
		if err != nil {
			return nil, err
		}
		o.globalDir = fixed.globalDir
		return o.bindWorkerState(ctx, worker, fixed.dataDir)
	}
	if o.Sandbox == nil {
		return nil, nil
	}
	startup, err := config.ReadSandboxStartupAt(o.Cwd)
	if err != nil {
		return nil, err
	}
	data := o.DataDir
	var dynamicDataDir bool
	if data == "" {
		data = startup.DataDirectory
		dynamicDataDir = strings.ContainsAny(data, "$`") || strings.Count(data, "%") >= 2
	}
	if data != "" && !filepath.IsAbs(data) {
		data = filepath.Join(o.Cwd, data)
	}
	o.globalDir = startup.GlobalDirectory
	grants := containermcp.StartupGrants(o.SandboxAllowDockerSocket)
	cfg, enabled, err := o.Sandbox(o.Cwd, data, startup, grants)
	if err != nil {
		return nil, err
	}
	o.Sandbox = nil
	if !o.TUI && !enabled {
		return nil, nil
	}
	if dynamicDataDir {
		return nil, fmt.Errorf("sandbox requires a static data directory; use --data-dir")
	}
	policy := sandbox.Policy{Enabled: enabled, Config: cfg}
	// NOTE: Only unsupported platforms may run an unrestricted TUI in process.
	if sandbox.CurrentStatus(true).Backend == sandbox.BackendNone {
		if enabled {
			return nil, fmt.Errorf("sandbox on %s/%s: %w", runtime.GOOS, runtime.GOARCH, sandbox.ErrNotSupported)
		}
		if o.DataDir == "" {
			data, err = o.authorizedStateDirectory(ctx, nil, policy, data)
			if err != nil {
				return nil, err
			}
		}
		o.DataDir = data
		return nil, checkStatePaths(statePaths(data, o.globalDir))
	}
	options := shim.Options{
		Directory: o.Cwd, Home: home.Dir(), Switchable: o.TUI,
		Defaults: workspaceDefaults(o.Cwd, data, startup), NoDockerSandbox: o.NoDockerSandbox,
		Required: statePaths(data, o.globalDir),
	}
	policy.Config.ProtectedFiles = options.Defaults.ProtectedFiles
	policy, err = sandbox.PreparePolicy(o.Cwd, options.Home, policy, options.Required...)
	if err != nil {
		return nil, err
	}
	if err := checkStatePaths(options.Required); err != nil {
		return nil, err
	}
	for _, path := range []string{o.globalDir, data} {
		if path == "" {
			continue
		}
		if err := sandbox.EnsureStateDir(path); err != nil {
			return nil, err
		}
	}
	if enabled && runtime.GOOS != "windows" {
		warnMissingSandboxPaths(policy.Config)
	}
	// NOTE: Even fixed commands need separate write grants for host state.
	worker, err := shim.Start(ctx, options, policy)
	if err != nil {
		return nil, err
	}
	if !o.TUI && !o.RequireProvider {
		if err := enterFixedHost(policy.Config, o.globalDir); err != nil {
			return nil, errors.Join(err, worker.Close())
		}
	}
	return o.bindWorkerState(ctx, worker, data)
}

func enterFixedHost(cfg sandbox.Config, global string) error {
	if err := sandbox.New(true).EnterSandbox(fixedHostConfig(cfg, global)); err != nil {
		return fmt.Errorf("failed to enter sandbox: %w", err)
	}
	return nil
}

func (o *localWorkspaceOptions) bindWorkerState(ctx context.Context, worker *shim.Supervisor, data string) (*shim.Supervisor, error) {
	var err error
	if o.DataDir == "" {
		data, err = o.selectStateDirectory(ctx, worker, worker.State().Policy, data)
	} else {
		err = worker.RequirePaths(nil, data)
	}
	if err != nil {
		return nil, errors.Join(err, worker.Close())
	}
	o.DataDir = data
	return worker, nil
}

func statePaths(data, global string) []string {
	var paths []string
	if global != "" {
		paths = append(paths, global, filepath.Join(global, "locks"))
		for _, name := range []string{"angela.json", ".angela.json", ".oauth.json", "recent_models.json"} {
			path := filepath.Join(global, name)
			paths = append(paths, path, path+".lock")
		}
	}
	if data != "" {
		paths = append(paths, data)
		for _, name := range []string{
			"angela.json", "angela.json.lock", "angela.db", "angela.db-shm", "angela.db-wal", "angela.db-journal",
			"angela.lock", "logs/angela.log", "recent_models.json", "recent_models.json.lock", ".gitignore", "locks",
			config.InitFlagFilename, scratch.ToolOutputDir,
		} {
			paths = append(paths, filepath.Join(data, name))
		}
	}
	return paths
}

func checkStatePaths(paths []string) error {
	for _, path := range paths {
		if err := sandbox.CheckStatePath(path); err != nil {
			return err
		}
	}
	return nil
}

func (o localWorkspaceOptions) authorizedStateDirectory(ctx context.Context, worker *shim.Supervisor, policy sandbox.Policy, trusted string) (string, error) {
	selection, err := config.WorkspaceDataDirectory(ctx, worker, o.Cwd, trusted)
	if err != nil {
		return "", err
	}
	path := selection.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(o.Cwd, path)
	}
	path = filepath.Clean(path)
	// NOTE: Automatic temp grants are not authority for a project
	// to place the parent's database or logs outside the workspace.
	explicit, err := sandbox.ResolveDirectoryGrants(o.Cwd, o.StateRoots)
	if err != nil {
		return "", err
	}
	roots := sandbox.Status{WriteDirs: append([]string{o.Cwd}, explicit...)}
	worktreeDefault := !policy.Enabled && selection.IsWorktreeDefault(o.Cwd)
	if path != trusted && !worktreeDefault && !roots.AllowsWriteDirectory(path) {
		return "", fmt.Errorf("project data directory %q is outside authorized roots; use --data-dir or --sandbox-rw", path)
	}
	return path, nil
}

func (o localWorkspaceOptions) selectStateDirectory(ctx context.Context, worker *shim.Supervisor, policy sandbox.Policy, trusted string) (string, error) {
	path, err := o.authorizedStateDirectory(ctx, worker, policy, trusted)
	if err != nil {
		return "", err
	}
	paths := statePaths(path, "")
	if err := checkStatePaths(paths); err != nil {
		return "", err
	}
	if err := worker.RequirePaths(paths, path); err != nil {
		return "", err
	}
	if err := sandbox.EnsureStateDir(path); err != nil {
		return "", err
	}
	return path, nil
}
