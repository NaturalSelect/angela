package cmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/containermcp"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/scratch"
	"github.com/NaturalSelect/angela/internal/shim"
)

func workspaceDefaults(cwd, data string, startup config.SandboxStartup) sandbox.Config {
	cfg := sandbox.DefaultConfig(cwd, data, config.GlobalWorkspaceDir())
	if runtime.GOOS == "windows" {
		cfg = windowsGrants(cwd, data, config.GlobalWorkspaceDir())
	}
	cfg.Deny = slices.Clone(startup.SandboxDeny)
	if startup.Permissions != nil {
		startup.Permissions.AddSandboxGrants(&cfg, cwd)
	}
	return cfg
}

func windowsGrants(cwd, data, global string) sandbox.Config {
	return sandbox.Config{ReadWrite: sandbox.DedupePaths([]string{cwd, global, data}), AllowNetwork: true}
}

func (o *localWorkspaceOptions) startExecution(ctx context.Context) (*shim.Supervisor, error) {
	if o.Sandbox == nil || sandbox.Enforced() && runtime.GOOS == "windows" {
		return nil, nil
	}
	startup, err := config.ReadSandboxStartup()
	if err != nil {
		return nil, err
	}
	data := o.DataDir
	if data == "" {
		data = startup.DataDirectory
		if strings.ContainsAny(data, "$`") || strings.Count(data, "%") >= 2 {
			return nil, fmt.Errorf("sandbox requires a static data directory; use --data-dir")
		}
	}
	if data != "" && !filepath.IsAbs(data) {
		data = filepath.Join(o.Cwd, data)
	}
	global := config.GlobalWorkspaceDir()
	grants := containermcp.StartupGrants(o.SandboxAllowDockerSocket)
	cfg, enabled, err := o.Sandbox(o.Cwd, data, startup.Enabled, startup.Permissions, grants)
	if err != nil {
		return nil, err
	}
	o.Sandbox = nil
	if !o.TUI && !enabled {
		return nil, nil
	}
	if enabled {
		cfg.Deny = slices.Concat(startup.SandboxDeny, cfg.Deny)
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
		return nil, checkStatePaths(statePaths(data, global))
	}
	options := shim.Options{
		Directory: o.Cwd, Home: home.Dir(), Switchable: o.TUI,
		Defaults: workspaceDefaults(o.Cwd, data, startup), NoDockerSandbox: o.NoDockerSandbox,
		Required: statePaths(data, global),
	}
	policy, err = sandbox.PreparePolicy(o.Cwd, options.Home, policy, options.Required...)
	if err != nil {
		return nil, err
	}
	if err := checkStatePaths(options.Required); err != nil {
		return nil, err
	}
	for _, path := range []string{global, data} {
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
	var worker *shim.Supervisor
	if o.TUI || o.RequireProvider || runtime.GOOS == "linux" && len(policy.Config.Deny) > 0 {
		worker, err = shim.Start(ctx, options, policy)
		if err != nil {
			return nil, err
		}
	}
	if !o.TUI && enabled && worker == nil {
		if err := sandbox.New(o.NoDockerSandbox).EnterSandbox(policy.Config); err != nil {
			return nil, fmt.Errorf("failed to enter sandbox: %w", err)
		}
	}
	if o.DataDir == "" {
		data, err = o.selectStateDirectory(ctx, worker, policy, data)
	} else if worker != nil {
		err = worker.RequirePaths(nil, data)
	}
	if err != nil {
		if worker != nil {
			err = errors.Join(err, worker.Close())
		}
		return nil, err
	}
	o.DataDir = data
	return worker, nil
}

func statePaths(data, global string) []string {
	var paths []string
	if global != "" {
		paths = append(paths, global, filepath.Join(global, "locks"))
		for _, path := range []string{config.GlobalConfig(), config.GlobalPrivateConfig(), filepath.Join(global, ".oauth.json"), filepath.Join(global, "recent_models.json")} {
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
	// NOTE: Automatic temp and global grants are not authority for a project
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
	if worker != nil {
		if err := worker.RequirePaths(paths, path); err != nil {
			return "", err
		}
	} else if _, err := sandbox.PreparePolicy(o.Cwd, home.Dir(), policy, paths...); err != nil {
		return "", err
	}
	if err := sandbox.EnsureStateDir(path); err != nil {
		return "", err
	}
	return path, nil
}
