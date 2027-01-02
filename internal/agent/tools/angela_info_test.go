package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
)

func TestAngelaInfo_MinimalConfig(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})
	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.NotContains(t, output, "[providers]")
	require.NotContains(t, output, "[lsp]")
	require.NotContains(t, output, "[mcp]")
	require.NotContains(t, output, "[permissions]")
	require.NotContains(t, output, "[tools]")
}

func TestAngelaInfo_ConfigFiles(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(
		&config.Config{Providers: csync.NewMap[string, config.ProviderConfig]()},
		"/home/user/.config/angela/angela.json",
		"/project/.angela/angela.json",
	)
	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[config_files]")
	require.Contains(t, output, "/home/user/.config/angela/angela.json")
	require.Contains(t, output, "/project/.angela/angela.json")
}

func TestAngelaInfo_Models(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Slots: map[config.SlotName]config.SlotDefinition{
			config.SlotMain:  {Model: "claude-sonnet-4-20250514", Provider: "anthropic"},
			config.SlotChore: {Model: "claude-haiku-3-20250307", Provider: "anthropic"},
			"shared":         {Alias: config.SlotChore},
		},
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})
	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[model]")
	require.Contains(t, output, "main = claude-sonnet-4-20250514 (anthropic)")
	require.Contains(t, output, "chore = claude-haiku-3-20250307 (anthropic)")
	require.Contains(t, output, "shared = claude-haiku-3-20250307 (anthropic)")
}

func TestAngelaInfo_Providers(t *testing.T) {
	t.Parallel()

	providers := csync.NewMap[string, config.ProviderConfig]()
	providers.Set("openai", config.ProviderConfig{Models: make([]config.ProviderModel, 8)})
	providers.Set("anthropic", config.ProviderConfig{Models: make([]config.ProviderModel, 12)})

	cfg := config.NewTestStore(&config.Config{Providers: providers})
	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[providers]")
	anthropicIdx := strings.Index(output, "anthropic = enabled")
	openaiIdx := strings.Index(output, "openai = enabled")
	require.Greater(t, anthropicIdx, -1)
	require.Greater(t, openaiIdx, -1)
	require.Less(t, anthropicIdx, openaiIdx, "anthropic should appear before openai")
	require.Contains(t, output, "anthropic = enabled (12 models)")
	require.Contains(t, output, "openai = enabled (8 models)")
}

func TestAngelaInfo_DisabledProvidersOmitted(t *testing.T) {
	t.Parallel()

	providers := csync.NewMap[string, config.ProviderConfig]()
	providers.Set("openai", config.ProviderConfig{Disable: true, Models: make([]config.ProviderModel, 8)})
	providers.Set("anthropic", config.ProviderConfig{Models: make([]config.ProviderModel, 12)})

	cfg := config.NewTestStore(&config.Config{Providers: providers})
	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "anthropic = enabled")
	require.NotContains(t, output, "openai")
}

func TestAngelaInfo_LSPStates(t *testing.T) {
	t.Parallel()

	mgr := lsp.NewManager(config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	}), nil)
	readyClient := &lsp.Client{}
	readyClient.SetServerState(lsp.StateReady)
	mgr.Clients().Set("gopls", readyClient)

	errorClient := &lsp.Client{}
	errorClient.SetServerState(lsp.StateError)
	mgr.Clients().Set("pyright", errorClient)

	cfg := config.NewTestStore(&config.Config{Providers: csync.NewMap[string, config.ProviderConfig]()})
	output := buildAngelaInfo(cfg, mgr, nil, nil, nil, nil)
	require.Contains(t, output, "[lsp]")
	require.Contains(t, output, "gopls = ready")
	require.Contains(t, output, "pyright = error")
	goplsIdx := strings.Index(output, "gopls = ready")
	pyrightIdx := strings.Index(output, "pyright = error")
	require.Less(t, goplsIdx, pyrightIdx, "gopls should appear before pyright")
}

func TestAngelaInfo_MCPStates(t *testing.T) {
	t.Parallel()

	connectedAt := time.Date(2025, 1, 15, 15, 4, 5, 0, time.UTC)
	states := map[string]mcp.ClientInfo{
		"github": {
			Name:        "github",
			State:       mcp.StateConnected,
			Counts:      mcp.Counts{Tools: 42, Resources: 7},
			ConnectedAt: connectedAt,
		},
		"filesystem": {
			Name:  "filesystem",
			State: mcp.StateError,
			Error: errors.New("connection refused"),
		},
	}

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})

	var b strings.Builder
	writeMCP(&b, states, cfg)
	output := b.String()
	require.Contains(t, output, "[mcp]")
	require.Contains(t, output, "filesystem = error: connection refused")
	require.Contains(t, output, "github = connected (42 tools, 7 resources) since 15:04:05")
	filesystemIdx := strings.Index(output, "filesystem")
	githubIdx := strings.Index(output, "github")
	require.Less(t, filesystemIdx, githubIdx, "filesystem should appear before github")
}

func TestAngelaInfo_YoloMode(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers:   csync.NewMap[string, config.ProviderConfig](),
		Permissions: &config.Permissions{},
	})
	cfg.Overrides().PermissionMode = permission.ModeYolo

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[permissions]")
	require.Contains(t, output, "mode = yolo")
}

func TestAngelaInfo_AutoAcceptEditsMode(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers:   csync.NewMap[string, config.ProviderConfig](),
		Permissions: &config.Permissions{},
	})
	cfg.Overrides().PermissionMode = permission.ModeAutoAcceptEdits

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[permissions]")
	require.Contains(t, output, "mode = auto_accept_edits")
}

func TestAngelaInfo_AllowedTools(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers:   csync.NewMap[string, config.ProviderConfig](),
		Permissions: &config.Permissions{AllowedTools: []string{toolnames.Edit + ":write", toolnames.Bash}},
	})

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[permissions]")
	require.Contains(t, output, "allowed_tools = "+toolnames.Bash+", "+toolnames.Edit+":write")
}

func TestAngelaInfo_DisabledTools(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{DisabledTools: []string{toolnames.Sourcegraph, toolnames.WebFetch}},
	})

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[tools]")
	require.Contains(t, output, "disabled = "+toolnames.Sourcegraph+", "+toolnames.WebFetch)
}

var (
	autoOff = false
	autoOn  = true
)

func TestAngelaInfo_Options(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options: &config.Options{
			DataDirectory: "/Users/user/project/.angela",
			Debug:         true,
			Compaction:    &config.CompactionOptions{Auto: &autoOff},
		},
	})

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[options]")
	require.Contains(t, output, "auto_lsp = false")
	require.Contains(t, output, "auto_summarize = false")
	require.Contains(t, output, "data_directory = /Users/user/project/.angela")
	require.Contains(t, output, "debug = true")
}

func TestAngelaInfo_AutoLSPOptIn(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{AutoLSP: &autoOn},
	})

	require.Contains(t, buildAngelaInfo(cfg, nil, nil, nil, nil, nil), "auto_lsp = true")
}

func TestAngelaInfo_AutoSummarizeInversion(t *testing.T) {
	t.Parallel()

	cfgFalse := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{Compaction: &config.CompactionOptions{Auto: &autoOff}},
	})
	outputFalse := buildAngelaInfo(cfgFalse, nil, nil, nil, nil, nil)
	require.Contains(t, outputFalse, "auto_summarize = false")

	cfgTrue := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{Compaction: &config.CompactionOptions{Auto: &autoOn}},
	})
	outputTrue := buildAngelaInfo(cfgTrue, nil, nil, nil, nil, nil)
	require.Contains(t, outputTrue, "auto_summarize = true")
}

func TestAngelaInfo_NoSecrets(t *testing.T) {
	t.Parallel()

	providers := csync.NewMap[string, config.ProviderConfig]()
	providers.Set("openai", config.ProviderConfig{
		APIKey: "sk-super-secret-key-12345",
		Models: make([]config.ProviderModel, 8),
	})

	cfg := config.NewTestStore(&config.Config{Providers: providers})
	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.NotContains(t, output, "sk-super-secret-key-12345")
	require.NotContains(t, output, "secret")
	require.Contains(t, output, "openai = enabled (8 models)")
}

func TestAngelaInfo_DeterministicOrdering(t *testing.T) {
	t.Parallel()

	providers := csync.NewMap[string, config.ProviderConfig]()
	providers.Set("zebra", config.ProviderConfig{Models: make([]config.ProviderModel, 1)})
	providers.Set("alpha", config.ProviderConfig{Models: make([]config.ProviderModel, 2)})
	providers.Set("middle", config.ProviderConfig{Models: make([]config.ProviderModel, 3)})

	states := map[string]mcp.ClientInfo{
		"z-mcp": {Name: "z-mcp", State: mcp.StateConnected, Counts: mcp.Counts{Tools: 1}},
		"a-mcp": {Name: "a-mcp", State: mcp.StateConnected, Counts: mcp.Counts{Tools: 2}},
	}

	cfg := config.NewTestStore(&config.Config{
		Providers: providers,
		Options:   &config.Options{DisabledTools: []string{"z-tool", "a-tool"}},
		Permissions: &config.Permissions{
			AllowedTools: []string{"z-perm", "a-perm"},
		},
	})
	cfg.Overrides().PermissionMode = permission.ModeYolo

	// Test MCP ordering via writeMCP directly.
	var mcpBuf strings.Builder
	writeMCP(&mcpBuf, states, cfg)
	mcpOutput := mcpBuf.String()
	aMcpIdx := strings.Index(mcpOutput, "a-mcp = connected")
	zMcpIdx := strings.Index(mcpOutput, "z-mcp = connected")
	require.Less(t, aMcpIdx, zMcpIdx)

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)

	alphaIdx := strings.Index(output, "alpha = enabled")
	middleIdx := strings.Index(output, "middle = enabled")
	zebraIdx := strings.Index(output, "zebra = enabled")
	require.Less(t, alphaIdx, middleIdx)
	require.Less(t, middleIdx, zebraIdx)

	require.Contains(t, output, "disabled = a-tool, z-tool")
	require.Contains(t, output, "allowed_tools = a-perm, z-perm")
}

func TestAngelaInfo_EmptySectionsOmitted(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers:   csync.NewMap[string, config.ProviderConfig](),
		Permissions: &config.Permissions{},
		Options:     &config.Options{},
	})

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.NotContains(t, output, "[tools]")
	require.NotContains(t, output, "[permissions]")
	require.NotContains(t, output, "[lsp]")
	require.NotContains(t, output, "[mcp]")
	require.NotContains(t, output, "[skills]")
}

func TestAngelaInfo_ConfigStaleness_Clean(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")
	require.NoError(t, os.WriteFile(configPath, []byte(`{}`), 0o600))

	store := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	}, configPath)

	// Capture snapshot (normally done in Load)
	store.CaptureStalenessSnapshot([]string{configPath})

	output := buildAngelaInfo(store, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[config]")
	require.Contains(t, output, "dirty = false")
	require.NotContains(t, output, "changed_paths")
	require.NotContains(t, output, "missing_paths")
}

func TestAngelaInfo_ConfigStaleness_Dirty(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")
	require.NoError(t, os.WriteFile(configPath, []byte(`{"debug": false}`), 0o600))

	store := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	}, configPath)

	// Capture initial snapshot
	store.CaptureStalenessSnapshot([]string{configPath})

	// Modify file to trigger dirty state
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, os.WriteFile(configPath, []byte(`{"debug": true}`), 0o600))

	output := buildAngelaInfo(store, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[config]")
	require.Contains(t, output, "dirty = true")
	require.Contains(t, output, "changed_paths")
	require.Contains(t, output, configPath)
}

func TestAngelaInfo_ConfigStaleness_MissingPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "angela.json")
	require.NoError(t, os.WriteFile(configPath, []byte(`{}`), 0o600))

	store := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	}, configPath)

	// Capture initial snapshot
	store.CaptureStalenessSnapshot([]string{configPath})

	// Delete file to trigger missing state
	require.NoError(t, os.Remove(configPath))

	output := buildAngelaInfo(store, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[config]")
	require.Contains(t, output, "dirty = true")
	require.Contains(t, output, "missing_paths")
	require.Contains(t, output, configPath)
}

func TestAngelaInfo_Skills_NoSkills(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})
	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.NotContains(t, output, "[skills]")
}

func TestAngelaInfo_Skills_MixedLoadedUnloaded(t *testing.T) {
	t.Parallel()

	allSkills := []*skills.Skill{
		{Name: "go-doc", Builtin: false},
		{Name: "bash", Builtin: false},
		{Name: "angela-config", Builtin: true},
	}
	activeSkills := allSkills

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})
	output := buildAngelaInfo(cfg, nil, allSkills, activeSkills, []string{"angela-config", "bash"}, nil)
	require.Contains(t, output, "[skills]")
	require.Contains(t, output, "bash = user, loaded")
	require.Contains(t, output, "angela-config = builtin, loaded")
	require.Contains(t, output, "go-doc = user, unloaded")
}

func TestAngelaInfo_Skills_DisabledSkills(t *testing.T) {
	t.Parallel()

	allSkills := []*skills.Skill{
		{Name: "bash", Builtin: false},
		{Name: "angela-config", Builtin: true},
		{Name: "image-convert", Builtin: false},
	}
	activeSkills := []*skills.Skill{
		{Name: "bash", Builtin: false},
		{Name: "angela-config", Builtin: true},
	}

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{DisabledSkills: []string{"image-convert"}},
	})
	output := buildAngelaInfo(cfg, nil, allSkills, activeSkills, nil, nil)
	require.Contains(t, output, "[skills]")
	require.Contains(t, output, "bash = user, unloaded")
	require.Contains(t, output, "angela-config = builtin, unloaded")
	require.Contains(t, output, "image-convert = user, disabled")
}

func TestAngelaInfo_Skills_LoadedCountIgnoresSkillsRemovedByReload(t *testing.T) {
	t.Parallel()

	x := &skills.Skill{Name: "x-skill"}
	y := &skills.Skill{Name: "y-skill"}
	active := []*skills.Skill{y}

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Options:   &config.Options{DisabledSkills: []string{"x-skill"}},
	})
	output := buildAngelaInfo(cfg, nil, []*skills.Skill{x, y}, active, []string{"x-skill"}, nil)

	require.Contains(t, output, "loaded_this_session = 0/1")
	require.Contains(t, output, "y-skill = user, unloaded")
	require.Contains(t, output, "x-skill = user, disabled")
}

func TestAngelaInfo_Skills_Ordering(t *testing.T) {
	t.Parallel()

	allSkills := []*skills.Skill{
		{Name: "z-skill", Builtin: false},
		{Name: "a-skill", Builtin: true},
		{Name: "m-skill", Builtin: false},
	}
	activeSkills := allSkills

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})
	output := buildAngelaInfo(cfg, nil, allSkills, activeSkills, nil, nil)

	aIdx := strings.Index(output, "a-skill")
	mIdx := strings.Index(output, "m-skill")
	zIdx := strings.Index(output, "z-skill")
	require.Less(t, aIdx, mIdx)
	require.Less(t, mIdx, zIdx)
}

func TestAngelaInfo_Skills_BuiltinOrigin(t *testing.T) {
	t.Parallel()

	allSkills := []*skills.Skill{
		{Name: "angela-config", Builtin: true},
		{Name: "my-skill", Builtin: false},
	}
	activeSkills := allSkills

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})
	output := buildAngelaInfo(cfg, nil, allSkills, activeSkills, nil, nil)
	require.Contains(t, output, "angela-config = builtin, unloaded")
	require.Contains(t, output, "my-skill = user, unloaded")
}

func TestAngelaInfo_Hooks(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
		Hooks: map[string][]config.HookConfig{
			"PreToolUse": {
				{Command: "check-privates.sh", Matcher: "edit|write"},
				{Command: "audit.sh"},
			},
		},
	})

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[hooks]")
	require.Contains(t, output, "PreToolUse (matcher: edit|write) = check-privates.sh")
	require.Contains(t, output, "PreToolUse = audit.sh")
}

func TestAngelaInfo_Hooks_NoHooks(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.NotContains(t, output, "[hooks]")
}

func TestAngelaInfo_SectionPresent(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})

	output := buildAngelaInfo(cfg, nil, nil, nil, nil, nil)
	require.Contains(t, output, "[sandbox]\nbackend = ")
	require.Contains(t, output, "active = ")
}

func TestWriteSandbox_Inactive(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	writeSandbox(&b, sandbox.Status{Backend: sandbox.BackendLandlock, LandlockABI: 5})

	require.Equal(t, "[sandbox]\nbackend = landlock\nactive = false\nlandlock_abi = 5\n\n", b.String())
}

func TestWriteSandbox_LandlockUnsupportedKernel(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	writeSandbox(&b, sandbox.Status{Backend: sandbox.BackendLandlock})

	require.Contains(t, b.String(), "landlock_abi = unsupported (kernel enforces nothing)")
}

func TestWriteSandbox_RestrictedFilesystem(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	writeSandbox(&b, sandbox.Status{
		Backend:              sandbox.BackendLandlock,
		Active:               true,
		LandlockABI:          4,
		FilesystemRestricted: true,
		ReadDirs:             []string{"/", "/work", "/tmp"},
		WriteDirs:            []string{"/work", "/tmp"},
		ReadFiles:            []string{"/etc/hosts", "/work/out.log"},
		WriteFiles:           []string{"/work/out.log"},
		Deny:                 []string{"/work/fixture"},
		BlocksChildNetwork:   true,
	})

	want := "[sandbox]\n" +
		"backend = landlock\n" +
		"active = true\n" +
		"landlock_abi = 4\n" +
		"filesystem = restricted\n" +
		"read_write = /work, /tmp\n" +
		"read_only = /\n" +
		"read_write_files = /work/out.log\n" +
		"read_only_files = /etc/hosts\n" +
		"deny = /work/fixture\n" +
		"socket_filter = unsupported on this Landlock ABI\n" +
		"child_network = blocked\n\n"
	require.Equal(t, want, b.String())
}

func TestWriteSandbox_PSEC(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	writeSandbox(&b, sandbox.Status{
		Backend: sandbox.BackendPSEC, Active: true, FilesystemRestricted: true,
		ReadDirs: []string{`C:\work`, `C:\private-temp`}, WriteDirs: []string{`C:\work`, `C:\private-temp`},
		ReadFiles: []string{`C:\input.pdf`},
	})
	out := b.String()
	require.Contains(t, out, "backend = psec\nactive = true\nfilesystem = restricted")
	require.Contains(t, out, `read_write = C:\work, C:\private-temp`)
	require.Contains(t, out, `read_only_files = C:\input.pdf`)
	require.Contains(t, out, "child_network = allowed")
	require.NotContains(t, out, "unix_sockets")
}

func TestWriteSandbox_UnrestrictedFilesystem(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	writeSandbox(&b, sandbox.Status{Backend: sandbox.BackendSeatbelt, Active: true})

	out := b.String()
	require.Contains(t, out, "backend = seatbelt")
	require.Contains(t, out, "filesystem = unrestricted")
	require.Contains(t, out, "child_network = allowed")
	require.NotContains(t, out, "read_write")
	require.NotContains(t, out, "landlock_abi")
}

func TestWriteSandbox_Docker(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	writeSandbox(&b, sandbox.Status{Backend: sandbox.BackendDocker, Active: true})

	out := b.String()
	require.Contains(t, out, "backend = docker")
	require.Contains(t, out, "active = true")
	require.Contains(t, out, "external container")
	require.NotContains(t, out, "filesystem")
	require.NotContains(t, out, "child_network")
}

func TestWriteSandbox_None(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	writeSandbox(&b, sandbox.Status{Backend: sandbox.BackendNone})

	out := b.String()
	require.Contains(t, out, "backend = none")
	require.Contains(t, out, "active = false")
	require.Contains(t, out, "no sandbox mechanism")
}

func TestAngelaInfoTool_ReflectsSkillsReload(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	source := func() skills.DiscoveryConfig {
		return skills.DiscoveryConfig{SkillsPaths: []string{root}}
	}
	mgr := skills.NewManager(nil, nil, nil, skills.WithDiscoverySource(source))
	t.Cleanup(mgr.Shutdown)
	_, err := mgr.Reload()
	require.NoError(t, err)

	cfg := config.NewTestStore(&config.Config{
		Providers: csync.NewMap[string, config.ProviderConfig](),
	})
	tracker := skills.NewTracker(mgr.ActiveSkills())
	tool := NewAngelaInfoTool(cfg, nil, mgr, tracker, mcp.NewClientSet())

	resp, err := tool.Run(t.Context(), fantasy.ToolCall{Input: `{}`})
	require.NoError(t, err)
	require.NotContains(t, resp.Content, "late-skill")

	dir := filepath.Join(root, "late-skill")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := "---\nname: late-skill\ndescription: Added after startup.\n---\nDo a thing.\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, skills.SkillFileName), []byte(body), 0o644))
	_, err = mgr.Reload()
	require.NoError(t, err)

	tracker.SetActive(mgr.ActiveSkills())
	require.True(t, tracker.MarkLoaded("first", filepath.Join(dir, skills.SkillFileName), "late-skill"))
	first := context.WithValue(t.Context(), SessionIDContextKey, "first")
	resp, err = tool.Run(first, fantasy.ToolCall{Input: `{}`})
	require.NoError(t, err)
	require.Contains(t, resp.Content, "late-skill = user, loaded")

	other := context.WithValue(t.Context(), SessionIDContextKey, "other")
	resp, err = tool.Run(other, fantasy.ToolCall{Input: `{}`})
	require.NoError(t, err)
	require.Contains(t, resp.Content, "late-skill = user, unloaded")
}

func TestWriteSandbox_ListsUnixSockets(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	writeSandbox(&b, sandbox.Status{
		Backend:              sandbox.BackendLandlock,
		Active:               true,
		LandlockABI:          9,
		FilesystemRestricted: true,
		ReadDirs:             []string{"/"},
		UnixSockets:          []string{"/var/run/docker.sock", "/run/podman/podman.sock"},
	})

	require.Contains(t, b.String(), "unix_sockets = /var/run/docker.sock, /run/podman/podman.sock\n")
}
