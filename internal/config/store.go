package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/singleflight"

	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/lock"
	"github.com/NaturalSelect/angela/internal/oauth"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
)

// configLockDeadline bounds how long lockPath waits for the
// cross-process flock before giving up. A few seconds is plenty for
// honest contention; longer suggests something is wedged.
const configLockDeadline = 5 * time.Second

// refreshLockDeadline bounds how long RefreshOAuthToken waits for the
// per-provider cross-process refresh lock. It must exceed the token
// exchange HTTP timeout (30s) so that a peer mid-exchange is given time
// to finish and publish its result, which we then adopt instead of
// running our own exchange. Running our own would reuse an
// already-rotated refresh token and trip the provider's reuse detection,
// revoking the whole token family.
const refreshLockDeadline = 45 * time.Second

// credentialWriteLockDeadline bounds how long a credential write (e.g.
// storing the token from a fresh interactive login) waits for the
// per-provider refresh lock. It is deliberately shorter than
// refreshLockDeadline because a user is watching: if a peer is wedged we
// would rather write and risk a rare clobber than hang the UI.
const credentialWriteLockDeadline = 10 * time.Second

// RuntimeOverrides holds per-session settings that are never persisted to
// disk. They are applied on top of the loaded Config and survive only for
// the lifetime of the process (or workspace).
type RuntimeOverrides struct {
	// PermissionMode is the runtime permission mode (manual, auto-accept
	// edits, or yolo). It defaults to permission.ModeManual.
	PermissionMode permission.PermissionMode
	// EnabledChannels lists the MCP servers opted in as channels for this
	// session (via the --channels flag). A server present in MCP config only
	// pushes channel events when it also appears here. Entries may be written
	// as "server:<name>" or as a bare "<name>".
	EnabledChannels []string
	// Slots records the model choices made in this instance, whether
	// persisted or not. They are reapplied after a config reload so that a
	// selection made here always outranks whatever the shared config file
	// happens to hold — see pinPreferredModelLocked.
	Slots map[SlotName]SelectedModel
	// NoDockerSandbox disables the shortcut that treats an existing
	// Docker/OCI container as sufficient sandboxing (via the
	// --no-docker-sandbox flag), so sandbox.New still applies Landlock
	// enforcement even when the process is already running inside a
	// container.
	NoDockerSandbox bool
	// YoloMerge enables the shortcut that lets yolo mode skip the
	// merge tool's approval prompt (via the --yolo-merge flag), so
	// merging a branch is auto-approved in yolo mode.
	YoloMerge bool
	// NoVSCodeDiff disables the VS Code MCP diff-review channel (via
	// the --no-vscode-diff flag), even when a matching VS Code window
	// is detected, so an edit-shaped prompt only ever opens in the
	// terminal.
	NoVSCodeDiff bool
	// VSCodeContext lets the app watch a matching VS Code window and
	// share its active file and selection with the model. It is an
	// opt-in rather than a --no flag because only the interactive TUI
	// wants the long-lived connection; run, commit and the other
	// commands build a workspace through the same path and must not
	// open one.
	VSCodeContext bool
	// EnableImageTools is set by the --enable-image-tools flag. Nil means
	// the flag was not passed, so options.enable_image_tools applies.
	EnableImageTools *bool
	// NOTE: Set only at startup. Policy readers never wait for reload I/O.
	DataMasking *bool
	// TranslationEnabled overrides options.translation.enabled for this
	// process. Access it via TranslationPolicy and SetTranslationEnabled.
	TranslationEnabled *bool
	// NOTE: Only the TUI opts into a shared cap at startup.
	MaxConcurrentSubagents int
	// SandboxAllowDockerSocket is set by the --sandbox-allow-docker-socket
	// flag. It grants the detected Docker/Podman daemon sockets to the
	// sandbox, which are otherwise left out.
	SandboxAllowDockerSocket bool
	// CommitDiffRunes is set by the commit command's --max-diff-runes flag.
	// Nil means the flag was not passed, so options.commit_diff_runes
	// applies.
	CommitDiffRunes *int
	// NonInteractive starts the coder agent without interactive-only tools
	// such as question, for front ends that cannot ask the user anything.
	NonInteractive bool
	// NoBranchAgents keeps branch agents and background agents off even
	// when the session is interactive, for front ends that cannot hand a
	// conversation over to a sub-session.
	NoBranchAgents bool
	// NOTE: The TUI snapshots the launch environment for the editor and
	// user shell before loading project settings.
	Env []string
	// NOTE: User and worker shells share these overrides, not their bases.
	SessionEnv env.Overrides `json:"-"`
	// MCP holds servers a front end registered for this process only, such
	// as the ones an ACP editor passes with a session request. They are
	// merged into the config after every reload and never written to disk.
	// Only AddRuntimeMCP and reload touch it, both under writeMu.
	MCP map[string]MCPConfig
}

// ConfigStore is the single entry point for all config access. It owns the
// pure-data Config, runtime state (working directory, resolver, known
// providers), and persistence to both global and workspace config files.
// NOTE: Snapshot writers take writeMu before mu and sorted file locks.
type ConfigStore struct {
	execution          *shim.Supervisor
	installExecution   func(context.Context, ExecutionSettings) error
	config             *Config
	workingDir         string
	debug              bool // Debug flag passed to Load, reapplied on reload.
	baseEnv            envSnapshot
	appliedEnv         map[string]string
	resolver           VariableResolver
	envOnlyResolver    VariableResolver // env-var-only fallback for untrusted provider/MCP data fields; see dataFieldTrust
	dataTrust          *dataFieldTrust
	globalDataPath     string   // ~/.config/angela/angela.json
	workspacePath      string   // .angela/angela.json
	loadedPaths        []string // config files that were successfully loaded
	stack              ConfigStack
	warnings           []string
	knownProviders     []catwalk.Provider
	overrides          RuntimeOverrides
	trackedConfigPaths []string                // unique, normalized config file paths
	snapshots          map[string]fileSnapshot // path -> snapshot at last capture

	// NOTE: The lock guards runtime overrides and swaps of immutable configs.
	configMu       sync.RWMutex
	maskingMode    DataMaskingMode
	subagentLimits *SubagentLimits

	mu      sync.Mutex   // serialises config file writes
	writeMu sync.RWMutex // serialises in-memory config production (mutators + reload); RLock for readers

	// refreshSF collapses concurrent in-process OAuth refreshes for the
	// same provider into a single attempt. Combined with the per-provider
	// cross-process refresh lock, it ensures only one token exchange runs
	// at a time. See RefreshOAuthToken.
	refreshSF singleflight.Group

	// exchangeToken performs the provider-specific OAuth token exchange.
	// It is a field so tests can substitute a fake exchange without making
	// real network calls. Production code leaves it nil, and exchange falls
	// back to the real provider clients.
	exchangeToken func(ctx context.Context, providerID, refreshToken string) (*oauth.Token, error)

	// authSignals tracks interactive re-authentication completions. Its
	// methods are promoted onto ConfigStore, and the zero value is ready
	// to use.
	authSignals
}

// Config returns the pure-data config struct (read-only after load).
//
// The pointer read is guarded by configMu so it can never tear against
// the reload swap in reloadFromDiskLocked. Reloads build a brand-new
// Config and swap it in rather than mutating the live one, so holding the
// returned pointer stays safe even across a concurrent reload — the reader
// keeps reading its (now immutable) snapshot.
func (s *ConfigStore) Config() *Config {
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	return s.config
}

// setConfig atomically swaps the active config pointer under configMu.
// Used by the reload path; in-place field mutators leave the pointer
// untouched and run under mu instead.
func (s *ConfigStore) setConfig(cfg *Config) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.config = cfg
}

// WorkingDir returns the current working directory.
func (s *ConfigStore) WorkingDir() string {
	return s.workingDir
}

// Resolver returns the variable resolver.
func (s *ConfigStore) Resolver() VariableResolver {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	return s.resolver
}

// Resolve resolves a variable reference using the configured resolver.
func (s *ConfigStore) Resolve(key string) (string, error) {
	s.writeMu.RLock()
	r := s.resolver
	s.writeMu.RUnlock()
	if r == nil {
		return "", fmt.Errorf("no variable resolver configured")
	}
	return r.ResolveValue(key)
}

// ProviderFieldResolver returns the resolver to use for a provider
// data field (api_key, base_url, or an extra_headers value): the full
// shell resolver, unless field was last set by an untrusted (i.e. not
// system or global) config layer, in which case command substitution
// is disabled and only $VAR/${VAR} expands. See dataFieldTrust.
func (s *ConfigStore) ProviderFieldResolver(providerID, field string) VariableResolver {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	if s.dataTrust.providerUntrusted(providerID, field) {
		return s.envOnlyResolver
	}
	return s.resolver
}

// MCPFieldResolver returns the resolver to use for an MCP data field
// (url, a headers value, oauth_client_id, or oauth_client_secret). See
// ProviderFieldResolver.
func (s *ConfigStore) MCPFieldResolver(name, field string) VariableResolver {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	if _, ok := s.overrides.MCP[name]; ok {
		return IdentityResolver()
	}
	if s.dataTrust.mcpUntrusted(name, field) {
		return s.envOnlyResolver
	}
	return s.resolver
}

// NOTE: Project config loads from untrusted repos, so these fields never run command substitution.
func (s *ConfigStore) ContainerFieldResolver(name string) VariableResolver {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	if _, ok := s.overrides.MCP[name]; ok {
		return IdentityResolver()
	}
	return s.envOnlyResolver
}

// KnownProviders returns the list of known providers.
func (s *ConfigStore) KnownProviders() []catwalk.Provider {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	return s.knownProviders
}

// SetupAgents resolves the agent set from the live config and
// publishes it as a new Config value, so concurrent readers of
// Config() never observe an in-place mutation of Agents.
func (s *ConfigStore) SetupAgents() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.setupAgentsLocked()
}

// setupAgentsLocked is the lock-free core of SetupAgents. Caller must
// hold writeMu.
func (s *ConfigStore) setupAgentsLocked() {
	nc := s.Config().cloneForWrite()
	prepareResolvedConfig(nc)
	s.setConfig(nc)
}

// Overrides returns the runtime overrides for this store.
func (s *ConfigStore) Overrides() *RuntimeOverrides {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	return &s.overrides
}

// ImageToolsEnabled returns the effective tri-state image tools
// setting: the --enable-image-tools override when passed, else
// options.enable_image_tools. Nil means "auto": enable the tools only
// once the client reports image rendering support.
func (s *ConfigStore) ImageToolsEnabled() *bool {
	if enabled := s.Overrides().EnableImageTools; enabled != nil {
		return enabled
	}
	if cfg := s.Config(); cfg != nil && cfg.Options != nil {
		return cfg.Options.EnableImageTools
	}
	return nil
}

// CommitDiffRunes returns how many runes of the staged diff may be sent to
// the commit message model: the --max-diff-runes override when passed, else
// options.commit_diff_runes, else DefaultCommitDiffRunes.
func (s *ConfigStore) CommitDiffRunes() int {
	if n := s.Overrides().CommitDiffRunes; n != nil && *n > 0 {
		return *n
	}
	if cfg := s.Config(); cfg != nil && cfg.Options != nil {
		if n := cfg.Options.CommitDiffRunes; n != nil && *n > 0 {
			return *n
		}
	}
	return DefaultCommitDiffRunes
}

const DefaultMaxConcurrentSubagents = 8

type SubagentLimits struct {
	Depth         int
	MaxConcurrent int
}

func (l SubagentLimits) AllowsAnother(active int) bool {
	return l.MaxConcurrent == 0 || active < l.MaxConcurrent
}

func (s *ConfigStore) SubagentLimits() SubagentLimits {
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	if s.subagentLimits != nil {
		return *s.subagentLimits
	}
	return SubagentLimits{
		Depth:         s.config.Options.SubagentMaxDepth(),
		MaxConcurrent: s.overrides.MaxConcurrentSubagents,
	}
}

func (s *ConfigStore) SetSubagentLimits(limits SubagentLimits) error {
	if limits.Depth < 0 {
		return errors.New("subagent depth must be at least 0")
	}
	if limits.MaxConcurrent < 1 {
		return errors.New("maximum concurrent subagents must be at least 1")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.subagentLimits = &limits
	return nil
}

// LoadedPaths returns the config file paths that were successfully loaded.
func (s *ConfigStore) LoadedPaths() []string {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	return slices.Clone(s.loadedPaths)
}

// NOTE: Sort a copy so lock order never changes layer precedence.
func (s *ConfigStore) lockPath(ctx context.Context, paths ...string) (func(), error) {
	ordered := slices.Clone(paths)
	for i, path := range ordered {
		if s.execution != nil {
			if err := sandbox.CheckStatePath(path); err != nil {
				return nil, err
			}
			if err := sandbox.CheckStatePath(path + ".lock"); err != nil {
				return nil, err
			}
		}
		ordered[i] = filepath.Clean(path)
	}
	slices.Sort(ordered)
	s.mu.Lock()
	var releases []func()
	unlock := func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
		s.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(ctx, configLockDeadline)
	defer cancel()
	for _, path := range slices.Compact(ordered) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			unlock()
			return nil, fmt.Errorf("create config directory: %w", err)
		}
		release, err := lock.File(ctx, path+".lock")
		if err != nil {
			unlock()
			return nil, fmt.Errorf("acquire config lock: %w", err)
		}
		releases = append(releases, release)
	}
	return unlock, nil
}

func (s *ConfigStore) atomicWriteAt(path string, fn func(current []byte) ([]byte, error)) error {
	unlock, err := s.lockPath(context.Background(), path)
	if err != nil {
		return err
	}
	defer unlock()

	data, err := readConfigFile(path)
	if err != nil {
		return err
	}

	newData, err := fn(data)
	if err != nil {
		return err
	}

	return writeConfigFile(path, newData)
}

// indentJSON pretty-prints config JSON so the file stays readable and
// hand-editable. sjson emits compact output, which collapses the entire
// config onto a single line. Content that does not parse is written
// through unchanged rather than dropped.
func indentJSON(data []byte) []byte {
	var buf bytes.Buffer
	if err := json.Indent(&buf, data, "", "  "); err != nil {
		return data
	}
	return append(buf.Bytes(), '\n')
}

// configPath returns the file path for the given scope.
func (s *ConfigStore) configPath(scope Scope) (string, error) {
	paths, err := s.configStack().scopePaths(scope)
	if err != nil {
		return "", err
	}
	return paths[0], nil
}

// HasConfigField checks whether a key exists in the config file for the given
// scope.
func (s *ConfigStore) HasConfigField(scope Scope, key string) bool {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	paths, _ := s.configStack().scopePaths(scope)
	for _, path := range paths {
		if data, err := os.ReadFile(path); err == nil && gjson.GetBytes(data, configFieldPath(data, key)).Exists() {
			return true
		}
	}
	return false
}

// SetConfigField sets a key/value pair in the config file for the given scope.
// After a successful write, it automatically reloads config to keep in-memory
// state fresh.
func (s *ConfigStore) SetConfigField(scope Scope, key string, value any) error {
	return s.SetConfigFields(scope, map[string]any{key: value})
}

func (s *ConfigStore) SetConfigFields(scope Scope, kv map[string]any) error {
	return s.editScope(scope, func(files scopeEdits) error { return files.set(kv) })
}

// mutateInMemory applies a copy-on-write change to the config without
// persisting. Under writeMu it clones the live config, lets mutate edit the
// clone, and publishes it. This is the single primitive every in-memory
// config change goes through, so a published Config is never mutated in
// place and readers always see a consistent snapshot.
func (s *ConfigStore) mutateInMemory(mutate func(*Config)) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	nc := s.Config().cloneForWrite()
	mutate(nc)
	s.setConfig(nc)
}

// update applies a copy-on-write change and persists the reported fields.
// mutate edits the clone and returns the JSON-path fields to write to disk;
// because the clone already reflects the change, no reload is needed.
// Returning an empty map publishes the clone without a disk write.
func (s *ConfigStore) update(scope Scope, mutate func(*Config) map[string]any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.updateLocked(scope, mutate)
}

// updateLocked is the lock-free core of update. Caller must hold writeMu.
func (s *ConfigStore) updateLocked(scope Scope, mutate func(*Config) map[string]any) error {
	nc := s.Config().cloneForWrite()
	// mutate may also pin an instance-local model override. Both that
	// pin and the new snapshot must stay invisible until the write
	// lands, or a failed write leaves the process running on a
	// configuration that is not on disk and that a later reload undoes.
	pinned := maps.Clone(s.overrides.Slots)
	fields := mutate(nc)
	if len(fields) == 0 {
		s.setConfig(nc)
		return nil
	}
	var pending StalenessResult
	written, err := s.writeScopeLocked(scope, func(files scopeEdits) error {
		pending = s.configStalenessLocked()
		return files.set(fields)
	})
	if err != nil {
		s.overrides.Slots = pinned
		return s.reconcileWriteLocked(written, err)
	}
	s.setConfig(nc)
	// NOTE: The clone lacks external edits, even in a file we just wrote.
	if len(s.trackedConfigPaths) == 0 {
		s.captureStalenessSnapshot(s.loadedPaths)
	} else {
		s.refreshSnapshots(slices.DeleteFunc(written, pending.includes))
	}
	return nil
}

// OverridePreferredModel sets the preferred model for the given type in
// memory only, without persisting.
//
// It backs the non-interactive --small-model flag and, through
// UpdatePreferredModel's ScopeEphemeral, a model picked from the model
// dialog before any session exists. The chore model also serves the
// internal agents (titling, compaction), which instantiate from config
// rather than from any session and so have no ActiveAgent of their own
// to edit. Everything session-scoped goes through
// Coordinator.EditActiveAgent instead: overriding SlotMain here
// would change the model for every session in the process.
func (s *ConfigStore) OverridePreferredModel(modelType SlotName, model SelectedModel) {
	s.mutateInMemory(func(c *Config) {
		s.pinPreferredModelLocked(c, modelType, model)
	})
}

// pinPreferredModelLocked records a model choice made in this instance so
// that a later config reload cannot replace it with a choice made
// somewhere else. Several Angela instances share one global config file, so
// a reload triggered by an unrelated write (a token refresh, say) would
// otherwise import whichever model a sibling instance last selected and
// switch models out from under the user mid-session.
//
// Caller must hold writeMu.
func (s *ConfigStore) pinPreferredModelLocked(c *Config, modelType SlotName, model SelectedModel) {
	if c.Slots == nil {
		c.Slots = make(map[SlotName]SlotDefinition)
	}
	c.Slots[modelType] = slotForModel(model)
	if s.overrides.Slots == nil {
		s.overrides.Slots = make(map[SlotName]SelectedModel)
	}
	s.overrides.Slots[modelType] = model.clone()
}

// RemoveConfigField removes a key from the config file for the given scope.
// After a successful write, it automatically reloads config to keep in-memory
// state fresh.
//
// The write is protected by an in-process mutex and a cross-process flock.
func (s *ConfigStore) RemoveConfigField(scope Scope, key string) error {
	return s.editScope(scope, func(files scopeEdits) error { return files.remove(key) })
}

// ScopeEphemeral skips the config file and applies in memory only, like
// OverridePreferredModel: the model dialog uses it for a pick made
// before any session exists, where there is nothing to scope the
// choice to and writing it to disk would silently replace the saved
// default the user never meant to change.
//
// The write skips the full disk reparse/reload (which would rebuild the
// provider catalog and agents on every model switch and dominate selection
// latency); agents are refreshed separately by the caller (see
// UpdateAgentModel).
func (s *ConfigStore) UpdatePreferredModel(scope Scope, modelType SlotName, model SelectedModel) error {
	if scope == ScopeEphemeral {
		s.OverridePreferredModel(modelType, model)
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.recordRecentModelLocked(scope, modelType, model); err != nil {
		return err
	}
	return s.updateLocked(scope, func(c *Config) map[string]any {
		s.pinPreferredModelLocked(c, modelType, model)
		return map[string]any{"slots." + EscapePathKey(string(modelType)): c.Slots[modelType]}
	})
}

// UpsertProviderModel records a model under a provider's model list in
// the config file, replacing the entry with the same ID when one is
// already there.
//
// It reads the array back out of the file rather than off the in-memory
// ProviderConfig: the loader merges the whole catalog into that one, so
// writing it back would freeze hundreds of catalog models into the
// user's config and stop them tracking catalog updates.
//
// The provider must already exist in the active configuration or in the
// known provider catalog. Writing a model for an unknown provider would
// leave an unusable fragment in the config file because
// configureProviders removes providers that lack an endpoint.
func (s *ConfigStore) UpsertProviderModel(scope Scope, providerID string, model ProviderModel) error {
	if providerID == "" || model.ID == "" {
		return fmt.Errorf("provider id and model id are required")
	}

	if !s.isKnownProvider(providerID) {
		return fmt.Errorf("provider %q is not configured or known", providerID)
	}

	key := fmt.Sprintf("providers.%s.models", EscapePathKey(providerID))
	return s.editScope(scope, func(files scopeEdits) error {
		var models []ProviderModel
		file, path, err := files.targetForKey(key)
		if err != nil {
			return err
		}
		if raw := gjson.GetBytes(file.original, path); raw.Exists() {
			if err := file.checkModelFields(key, raw); err != nil {
				return err
			}
			if uErr := json.Unmarshal([]byte(raw.Raw), &models); uErr != nil {
				return fmt.Errorf("failed to read models for provider %s: %w", providerID, uErr)
			}
		}

		if i := slices.IndexFunc(models, func(m ProviderModel) bool { return m.ID == model.ID }); i >= 0 {
			models[i] = model
		} else {
			models = append(models, model)
		}

		return files.set(map[string]any{key: models})
	})
}

// isKnownProvider reports whether providerID exists in the active
// configuration or in the known provider catalog.
func (s *ConfigStore) isKnownProvider(providerID string) bool {
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()

	// Check active config providers.
	if s.config != nil {
		if _, ok := s.config.Providers.Get(providerID); ok {
			return true
		}
	}

	// Check known providers from catalog.
	for _, p := range s.knownProviders {
		if string(p.ID) == providerID {
			return true
		}
	}

	return false
}

// SetCompactMode sets the compact mode setting and persists it.
func (s *ConfigStore) SetCompactMode(scope Scope, enabled bool) error {
	return s.update(scope, func(c *Config) map[string]any {
		c.ensureTUI().CompactMode = enabled
		return map[string]any{"options.tui.compact_mode": enabled}
	})
}

type APIKeyUpdate struct {
	Key string
	// NOTE: Nil keeps the override, an empty URL restores the default.
	BaseURL     *string
	Destination *ProviderDestination
}

// SetProviderAPIKey sets the API key for a provider and persists it.
func (s *ConfigStore) SetProviderAPIKey(scope Scope, providerID string, apiKey any) error {
	switch v := apiKey.(type) {
	case string:
		return s.SetProviderAPIKey(scope, providerID, APIKeyUpdate{Key: v})
	case APIKeyUpdate:
		prefix := "providers." + EscapePathKey(providerID) + "."
		edit := func(files scopeEdits) error {
			fields := map[string]any{prefix + "api_key": v.Key}
			if v.BaseURL != nil && *v.BaseURL != "" {
				fields[prefix+"base_url"] = *v.BaseURL
			}
			if err := files.set(fields); err != nil {
				return err
			}
			if v.BaseURL != nil && *v.BaseURL == "" {
				return files.remove(prefix + "base_url")
			}
			return nil
		}
		_, err := s.saveProviderKey(providerKeyChange{scope: scope, id: providerID, APIKeyUpdate: v}, edit)
		if err != nil {
			return fmt.Errorf("failed to save API key: %w", err)
		}
		return nil
	case oauth.Token:
		return s.SetProviderAPIKey(scope, providerID, &v)
	case *oauth.Token:
		ctx := context.Background()
		return s.withRefreshLock(ctx, providerID, func() error {
			return s.loginProviderLocked(ctx, providerID, v)
		})
	default:
		return fmt.Errorf("unsupported credential type for provider %s", providerID)
	}
}

// ReloadFromDisk re-runs the config load/merge flow and updates the in-memory
// config atomically. It rebuilds the staleness snapshot after successful reload.
// Invalid config leaves the store unchanged. If the worker cannot confirm a
// valid update, the store retains it and blocks execution until recovery.
// Concurrent calls are serialised via writeMu.
func (s *ConfigStore) ReloadFromDisk(ctx context.Context) error {
	if s.workingDir == "" {
		return fmt.Errorf("cannot reload: working directory not set")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.reloadFromDiskLocked(ctx)
}

// reloadFromDiskLocked performs the actual reload. Caller must hold writeMu.
func (s *ConfigStore) reloadFromDiskLocked(ctx context.Context) error {
	return s.reloadLocked(ctx, nil, nil)
}

func (s *ConfigStore) reloadLocked(ctx context.Context, edits scopeEdits, key *providerKeyChange) error {
	if s.execution != nil {
		release, err := s.execution.Admit()
		if err != nil {
			return err
		}
		defer release()
	}
	var dataDir string
	if cur := s.Config(); cur != nil && cur.Options != nil {
		dataDir = cur.Options.DataDirectory
	}
	loaded, err := loadConfigLayers(ctx, s.workingDir, dataDir, s.globalDataPath, s.debug, s.baseEnv, edits, s.execution)
	if err != nil {
		return fmt.Errorf("failed to reload config: %w", err)
	}
	cfg := loaded.cfg
	// An active override still needs both languages after a reload.
	if s.overrides.TranslationEnabled != nil {
		if _, err := cfg.ResolveTranslationPolicy(s.overrides.TranslationEnabled); err != nil {
			return fmt.Errorf("failed to reload config: %w", err)
		}
	}

	// Reapply model choices made in this instance. The global config file is
	// shared, so it may now name a model a sibling instance selected; a
	// reload triggered by an unrelated write must not swap the user's model
	// mid-session. An external edit to the config still takes effect for any
	// model type this instance never chose.
	for name, model := range s.overrides.Slots {
		cfg.Slots[name] = slotForModel(model)
	}

	// Reconfigure providers
	dataTrust := loaded.dataTrust()

	providers, err := Providers(cfg)
	if err != nil {
		if len(providers) == 0 {
			return fmt.Errorf("failed to load providers during reload: %w", err)
		}
		slog.Warn("Reload continuing with the previously known providers", "error", err)
	}

	if key != nil {
		if err := key.checkSetup(cfg); err != nil {
			return err
		}
		if key.create {
			if err := key.checkAvailable(loaded, providers); err != nil {
				return err
			}
		}
	}
	candidate, updates := cfg.stageEnv(s.baseEnv, s.appliedEnv, loaded.globalEnv)
	if err := cfg.configureProviders(ctx, s, candidate, NewShellVariableResolver(candidate, WithExpander(cfg.expander)), providers, withDataTrust(dataTrust), withProviderKeyChange(key)); err != nil {
		return fmt.Errorf("failed to configure providers during reload: %w", err)
	}

	// Finish cfg completely before publishing it. Everything below runs
	// against the local value, so a reader calling Config() concurrently
	// sees either the previous config or the fully built one, never a
	// version with models half-written or agents unresolved. A failure
	// here leaves the store untouched, which is why no rollback of
	// already-published state is needed.
	if !cfg.IsConfigured() {
		slog.Warn("No providers configured after reload")
	} else {
		resolved, resolveErr := resolveSelectedModels(cfg, providers)
		if resolveErr != nil {
			return fmt.Errorf("failed to configure selected models during reload: %w", resolveErr)
		}
		resolved.install(cfg)
	}

	// Agent resolution reads only Options and AgentConfigs, so it runs
	// regardless of whether any provider is configured.
	prepareResolvedConfig(cfg)

	// NOTE: Best-effort discovery can finish after cancellation. Stop
	// before changing runtime overrides, files or the process environment.
	if err := ctx.Err(); err != nil {
		return err
	}
	s.reapplyRuntimeMCP(cfg)
	if key != nil {
		if err := key.checkActive(cfg); err != nil {
			return err
		}
		paths, err := s.configStack().scopePaths(key.scope)
		if err != nil {
			return err
		}
		unlock, err := s.lockPath(ctx, paths...)
		if err != nil {
			return err
		}
		if err := s.checkProviderSources(ctx, loaded); err != nil {
			unlock()
			return err
		}
		written, err := edits.save()
		if err != nil {
			err = errors.Join(err, edits.restore(written))
			unlock()
			return s.reconcileWriteLocked(written, err)
		}
		defer unlock()
	}
	s.applyEnv(cfg, updates)
	s.loadedPaths = loaded.loadedPaths
	liveEnv := env.New()
	s.resolver = NewShellVariableResolver(liveEnv, WithExpander(cfg.expander))
	s.envOnlyResolver = NewEnvOnlyVariableResolver(liveEnv)
	s.dataTrust = dataTrust
	s.knownProviders = providers
	s.stack = loaded.stack
	s.workspacePath = loaded.stack.workspace
	s.warnings = loaded.warnings

	// Rebuild staleness tracking. Track every discovered config path, not
	// just the ones that loaded, so a config file created after this reload
	// is detected as a change on the next staleness check.
	s.captureStalenessSnapshot(loaded.configPaths)

	// NOTE: Preference writes can reload all layers. Install the same snapshot
	// before publishing it, without implicitly starting new services.
	var installErr error
	if s.installExecution != nil {
		// NOTE: Once committed locally, finish the worker update even if
		// the reload's caller has gone away.
		if err := s.installExecution(context.WithoutCancel(ctx), s.executionSettingsLocked(cfg)); err != nil {
			s.execution.RejectSettings(err)
			installErr = fmt.Errorf("execution blocked after configuration update: %w", err)
		}
	}
	s.setConfig(cfg)
	return installErr
}
