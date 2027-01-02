package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/joho/godotenv"

	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
)

type protectionRequest struct {
	Global string
	Create bool
}

type expansion struct {
	Template string
	Env      []string
}

type projectSources struct {
	Root           string
	InsideWorktree bool
	ProjectPaths   []string
	ConfigPaths    []string
	Data           map[string][]byte
}

type sourceRequest struct {
	Global    string
	Workspace string
}

func (l *configLayers) discoverProtected(ctx context.Context, worker *shim.Supervisor, global, workspace string) (projectSources, error) {
	var project projectSources
	l.stack = newConfigStack(global, workspace)
	for _, path := range append(slices.Clone(l.stack.global), workspace) {
		if err := sandbox.CheckStatePath(path); err != nil {
			return project, err
		}
	}
	req := sourceRequest{Global: global, Workspace: workspace}
	if err := worker.Request(ctx, "config.sources", req, &project); err != nil {
		return project, err
	}
	l.configPaths = project.ConfigPaths
	l.stack.project, l.sources = project.ProjectPaths, project.Data
	return project, nil
}

func sources(project string, req sourceRequest) (projectSources, error) {
	stack := discoverConfigStack(project, req.Global)
	// NOTE: A project alias must retain project trust and be watched for
	// changes even when it points at a global configuration file.
	out := projectSources{
		Root:           worktreeRoot(project),
		InsideWorktree: isInsideWorktree(),
		ProjectPaths:   stack.project,
		ConfigPaths:    stack.paths(),
		Data:           make(map[string][]byte),
	}
	for _, path := range append(out.ConfigPaths, req.Workspace) {
		if path == "" || stack.trustedConfigLayer(path) {
			continue
		}
		data, err := readConfigSource(path)
		if err != nil {
			return projectSources{}, fmt.Errorf("load %q: %w", path, err)
		}
		out.Data[path] = data
	}
	return out, nil
}

type DataDirectorySelection struct {
	Path string
	// NOTE: An explicit project setting never establishes a worktree root.
	WorktreeRoot string
}

func (d DataDirectorySelection) IsWorktreeDefault(cwd string) bool {
	parent := filepath.Dir(d.Path)
	if d.WorktreeRoot == "" || d.Path != filepath.Join(parent, defaultDataDirectory) {
		return false
	}
	return sandbox.IsStateAncestor(parent, cwd) && sandbox.IsStateAncestor(d.WorktreeRoot, parent)
}

// NOTE: Discover state only inside the execution boundary. The parent
// validates the choice against its own roots before opening anything.
func WorkspaceDataDirectory(ctx context.Context, worker *shim.Supervisor, cwd, fallback string) (DataDirectorySelection, error) {
	if worker != nil {
		var result DataDirectorySelection
		err := worker.Request(ctx, "config.dataDirectory", fallback, &result)
		return result, err
	}
	for _, path := range discoverConfigStack(cwd, "").project {
		data, err := readConfigSource(path)
		if err != nil {
			return DataDirectorySelection{}, err
		}
		if len(data) == 0 {
			continue
		}
		var layer struct {
			Options struct {
				DataDirectory *string `json:"data_directory"`
			} `json:"options"`
		}
		if err := json.Unmarshal(data, &layer); err != nil {
			return DataDirectorySelection{}, fmt.Errorf("read data directory in %q: %w", path, err)
		}
		if layer.Options.DataDirectory != nil {
			fallback = *layer.Options.DataDirectory
		}
	}
	if fallback != "" {
		return DataDirectorySelection{Path: fallback}, nil
	}
	root := projectBoundary(cwd)
	if dir, found := fsext.LookupClosestBounded(cwd, root, defaultDataDirectory); found {
		return DataDirectorySelection{Path: dir, WorktreeRoot: root}, nil
	}
	return DataDirectorySelection{Path: filepath.Join(cwd, defaultDataDirectory)}, nil
}

func WorkerRequest(ctx context.Context, method string, data []byte) ([]byte, error) {
	switch method {
	case "config.oauthProtection":
		return shim.Handle(func(_ context.Context, in protectionRequest) (struct{}, error) {
			store := ConfigStore{globalDataPath: in.Global}
			return struct{}{}, store.oauthProtection(in.Create)
		})(ctx, data)
	case "config.snapshots":
		return shim.Handle(func(_ context.Context, paths []string) (map[string]fileSnapshot, error) {
			return snapshotFiles(paths), nil
		})(ctx, data)
	case "config.dataDirectory":
		return shim.Handle(func(ctx context.Context, fallback string) (DataDirectorySelection, error) {
			cwd, err := os.Getwd()
			if err != nil {
				return DataDirectorySelection{}, err
			}
			return WorkspaceDataDirectory(ctx, nil, cwd, fallback)
		})(ctx, data)
	case "config.sources":
		return shim.Handle(func(_ context.Context, req sourceRequest) (projectSources, error) {
			cwd, err := os.Getwd()
			if err != nil {
				return projectSources{}, err
			}
			return sources(cwd, req)
		})(ctx, data)
	case "config.agents":
		return shim.Handle(func(_ context.Context, paths []string) (map[string]Agent, error) {
			return DiscoverAgentFiles(paths), nil
		})(ctx, data)
	case "config.expand":
		return shim.Handle(func(ctx context.Context, in expansion) (string, error) {
			return shell.ExpandValue(ctx, in.Template, in.Env)
		})(ctx, data)
	case "config.dotenv":
		return shim.Handle(func(_ context.Context, path string) (map[string]string, error) { return projectEnv(path), nil })(ctx, data)
	}
	return nil, errors.New("unknown worker configuration request")
}

func projectEnv(path string) map[string]string {
	values, _ := godotenv.Read(path)
	for key := range values {
		if isGlobalOnlyEnv(key) || strings.EqualFold(key, "ANGELA_PSEC_STARTUP") {
			delete(values, key)
		}
	}
	return values
}

func LoadWorkspaceEnv(ctx context.Context, client *shim.Supervisor, path string) error {
	var values map[string]string
	if client != nil {
		if err := client.Request(ctx, "config.dotenv", path, &values); err != nil {
			return err
		}
	} else {
		values = projectEnv(path)
	}
	for k, v := range values {
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
	return nil
}

func (s *ConfigStore) Execution() *shim.Supervisor { return s.execution }

func workerExpander(worker *shim.Supervisor) Expander {
	if worker == nil {
		return shell.ExpandValue
	}
	return func(ctx context.Context, template string, environment []string) (string, error) {
		var result string
		err := worker.Request(ctx, "config.expand", expansion{template, environment}, &result)
		return result, err
	}
}

// NOTE: Ordinary tool JSON omits these trusted values. Neither installation
// nor a turn may re-expand them.
type ResolvedWebTools struct {
	SearchBaseURLs map[string]string
	FetchBaseURL   string
	FetchAPIKey    string
}

func (t Tools) ResolvedWebTools() ResolvedWebTools {
	return ResolvedWebTools{
		SearchBaseURLs: t.WebSearch.ResolvedBaseURLs(),
		FetchBaseURL:   t.WebFetch.resolvedBaseURL,
		FetchAPIKey:    t.WebFetch.resolvedAPIKey,
	}
}

func (t Tools) WithResolvedWebTools(web ResolvedWebTools) Tools {
	t.WebSearch.resolvedBaseURLs = web.SearchBaseURLs
	t.WebFetch.resolvedBaseURL = web.FetchBaseURL
	t.WebFetch.resolvedAPIKey = web.FetchAPIKey
	return t
}

// NOTE: Literal file grants must never widen access to the parent directory.
func (p Permissions) AddSandboxPaths(cfg *sandbox.Config, cwd string) bool {
	added := false
	merge := func(readOnly, readWrite, extraRead, extraWrite []string) ([]string, []string) {
		rw := sandbox.DedupePaths(slices.Concat(readWrite, extraWrite))
		ro := sandbox.DedupePaths(slices.Concat(readOnly, extraRead))
		ro = permission.ExcludeWritable(ro, rw)
		if len(rw) > len(readWrite) || len(ro) > len(readOnly) {
			added = true
		}
		return ro, rw
	}
	ro, rw, roFiles, rwFiles := permission.FilesystemAllowPaths(p.Rules, cwd)
	cfg.ReadOnly, cfg.ReadWrite = merge(cfg.ReadOnly, cfg.ReadWrite, ro, rw)
	cfg.ReadOnlyFiles, cfg.ReadWriteFiles = merge(cfg.ReadOnlyFiles, cfg.ReadWriteFiles, roFiles, rwFiles)
	var deny []string
	for _, rule := range p.Rules {
		if path := rule.SandboxDenyPath(); path != "" {
			deny = append(deny, path)
		}
	}
	if len(deny) > 0 {
		previous := len(cfg.Deny)
		cfg.Deny = dedupeKeepFirst(slices.Concat(cfg.Deny, deny))
		added = added || len(cfg.Deny) > previous
	}
	return added
}

type ExecutionSettings struct {
	Directory  string
	GlobalPath string
	MCP        MCPs
	RuntimeMCP MCPs
	Untrusted  map[string]map[string]bool
	LSP        LSPs
	Options    *Options
	Tools      Tools
	ResolvedWebTools
	Hooks           map[string][]HookConfig
	Permissions     *Permissions
	ReadRoots       []string
	EnabledChannels []string
	NoDockerSandbox bool
	Environment     envSnapshot
}

// NOTE: Initial installation and reloads run under the same lock so an
// older snapshot cannot overwrite a newer one. install must not read s.
func (s *ConfigStore) BindExecutionSettings(ctx context.Context, install func(context.Context, ExecutionSettings) error) error {
	if s.execution == nil {
		return shim.ErrUnavailable
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := install(ctx, s.executionSettingsLocked(s.Config())); err != nil {
		return err
	}
	s.installExecution = install
	return nil
}

// NOTE: A reload must not sample the parent environment between the worker
// update and the local change. The callback must not read the store.
func (s *ConfigStore) UpdateEnvironment(change func(*env.Overrides) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.execution != nil {
		release, err := s.execution.Admit()
		if err != nil {
			return err
		}
		defer release()
	}
	return change(&s.overrides.SessionEnv)
}

func (s *ConfigStore) ExecutionSettings() ExecutionSettings {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	return s.executionSettingsLocked(s.Config())
}

func (s *ConfigStore) executionSettingsLocked(cfg *Config) ExecutionSettings {
	options := cfg.Options
	settings := ExecutionSettings{
		Directory: s.workingDir, GlobalPath: s.globalDataPath,
		MCP: cfg.MCP, RuntimeMCP: maps.Clone(s.overrides.MCP), LSP: cfg.LSP,
		Options: &Options{
			DataDirectory: options.DataDirectory, DebugLSP: options.DebugLSP,
			AutoLSP: options.AutoLSP, Attribution: options.Attribution,
			SkillsPaths: options.SkillsPaths, DisabledSkills: options.DisabledSkills,
			GlobalContextPaths: options.GlobalContextPaths, ContextPaths: options.ContextPaths,
			MaxRecordingBytes: options.MaxRecordingBytes, InitializeAs: options.InitializeAs,
		},
		Tools: cfg.Tools, Hooks: cfg.Hooks, Permissions: cfg.Permissions,
		ResolvedWebTools: cfg.Tools.ResolvedWebTools(),
		EnabledChannels:  slices.Clone(s.overrides.EnabledChannels), NoDockerSandbox: s.overrides.NoDockerSandbox, Environment: snapshotProcessEnv(),
	}
	settings.Environment.overlay(s.overrides.SessionEnv.Snapshot(nil))
	if s.dataTrust != nil {
		settings.Untrusted = s.dataTrust.mcp
	}
	return settings
}

func NewExecutionStore(settings ExecutionSettings) (*ConfigStore, error) {
	s := &ConfigStore{workingDir: settings.Directory, globalDataPath: settings.GlobalPath, workspacePath: filepath.Join(settings.Options.DataDirectory, appName+".json"), resolver: NewShellVariableResolver(env.New()), envOnlyResolver: NewEnvOnlyVariableResolver(env.New())}
	if err := s.Install(settings); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *ConfigStore) Install(settings ExecutionSettings) error {
	cfg := &Config{MCP: settings.MCP, LSP: settings.LSP, Options: settings.Options, Hooks: settings.Hooks, Permissions: settings.Permissions}
	cfg.Tools = settings.Tools.WithResolvedWebTools(settings.ResolvedWebTools)
	if err := cfg.ValidateHooks(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for key, value := range settings.Environment {
		current, exists := os.LookupEnv(key)
		if !shim.CanSetEnv(key) || exists && current == value {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	for key := range s.appliedEnv {
		if _, keep := settings.Environment[key]; !keep && shim.CanSetEnv(key) {
			if err := os.Unsetenv(key); err != nil {
				return err
			}
		}
	}
	s.appliedEnv = settings.Environment
	s.dataTrust = &dataFieldTrust{mcp: settings.Untrusted}
	s.overrides.MCP = settings.RuntimeMCP
	s.overrides.EnabledChannels = settings.EnabledChannels
	s.overrides.NoDockerSandbox = settings.NoDockerSandbox
	s.setConfig(cfg)
	return nil
}
