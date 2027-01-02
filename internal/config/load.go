package config

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	powernapConfig "github.com/charmbracelet/x/powernap/pkg/config"
	"github.com/qjebbs/go-jsons"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/NaturalSelect/angela/internal/discover"
	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/filepathext"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/hookevents"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
)

const defaultCatwalkURL = "https://catwalk.charm.land"

// configLayers holds the validated config before provider setup, along with
// the paths and layer contents needed for staleness and trust checks.
type configLayers struct {
	cfg         *Config
	configPaths []string
	loadedPaths []string
	layers      [][]byte
	stack       ConfigStack
	warnings    []string
	legacyMCP   []string
	globalEnv   map[string]string
	edits       scopeEdits
	sources     map[string][]byte
}

func loadConfigLayers(ctx context.Context, workingDir, dataDir, globalDataPath string, debug bool, baseEnv env.Env, edits scopeEdits, worker *shim.Supervisor) (configLayers, error) {
	loaded := configLayers{edits: edits}
	var inside bool
	if worker == nil {
		loaded.stack = discoverConfigStack(workingDir, globalDataPath)
		loaded.configPaths = loaded.stack.paths()
		inside = isInsideWorktree()
	} else {
		workspace := filepath.Join(dataDir, appName+".json")
		project, err := loaded.discoverProtected(ctx, worker, globalDataPath, workspace)
		if err != nil {
			return configLayers{}, err
		}
		worktreeRootCache.Store(workingDir, project.Root)
		inside = project.InsideWorktree
		ctx = context.WithValue(ctx, expansionKey{}, workerExpander(worker))
	}
	cfg, loadedPaths, layers, err := loaded.loadFromConfigPaths(ctx, loaded.configPaths)
	if err != nil {
		return configLayers{}, fmt.Errorf("failed to load config: %w", err)
	}

	cfg.setDefaults(workingDir, dataDir)

	// Captured before the recent-models sidecar takes over below, so a
	// pre-migration recent_models key still embedded in an old config
	// file seeds the sidecar the first time it is read.
	legacyRecentModels := cfg.RecentModels

	workspacePath := filepath.Join(cfg.Options.DataDirectory, fmt.Sprintf("%s.json", appName))
	loaded.stack.workspace = workspacePath

	if debug {
		cfg.Options.Debug = true
	}

	// Load workspace config last so it has highest priority.
	wsData, err := loaded.readLayer(workspacePath)
	if err != nil && edits != nil {
		return configLayers{}, fmt.Errorf("read workspace config: %w", err)
	}
	if err == nil && len(wsData) > 0 {
		if !json.Valid(wsData) {
			return configLayers{}, fmt.Errorf("invalid JSON in config file %s", workspacePath)
		}
		wsData, err = loaded.prepareLayer(workspacePath, wsData)
		if err != nil {
			return configLayers{}, err
		}
		merged, mergeErr := loadFromBytes([][]byte{mustMarshalConfig(cfg), wsData})
		if errors.Is(mergeErr, errInvalidSlotAlias) || errors.Is(mergeErr, errInlineAgentModel) || errors.Is(mergeErr, errInvalidAgentPrompt) {
			return configLayers{}, fmt.Errorf("workspace config %s: %w", workspacePath, mergeErr)
		}
		if mergeErr != nil {
			slog.Warn("Skipping workspace config", "path", workspacePath, "error", mergeErr)
		} else {
			// Preserve defaults that setDefaults already applied.
			dataDir := cfg.Options.DataDirectory
			cfg = merged
			cfg.setDefaults(workingDir, dataDir)
			loadedPaths = append(loadedPaths, workspacePath)
			layers = append(layers, wsData)
		}
	}

	// NOTE: A legacy entry can inherit a server from another layer.
	for _, name := range loaded.legacyMCP {
		server := cfg.MCP[name]
		if server.Type == "" && server.Command == "" && server.URL == "" {
			delete(cfg.MCP, name)
		}
	}

	// Recent models live in a sidecar file next to each scope's config
	// file (see recent_models.go) rather than in the config JSON itself;
	// load it last so it always wins over any legacy recent_models key
	// a config file still carries.
	if worker != nil {
		for _, path := range []string{globalDataPath, workspacePath} {
			if err := sandbox.CheckStatePath(recentModelsSidecarPath(path)); err != nil {
				return configLayers{}, err
			}
		}
	}
	cfg.RecentModels = loadRecentModels(globalDataPath, workspacePath, legacyRecentModels)

	// Settings only the system and global config may change, applied
	// before applyEnv so a project env cannot set them first.
	loaded.loadedPaths, loaded.layers = loadedPaths, layers
	if err := loaded.applyStartupFlags(cfg); err != nil {
		return configLayers{}, err
	}
	loaded.globalEnv, err = loaded.stack.applyGlobalOnly(cfg, loadedPaths, layers)
	if err != nil {
		return configLayers{}, err
	}

	// Validate hooks after all config merging is complete so workspace
	// hooks also get their matcher regexes compiled.
	if err := cfg.ValidateHooks(); err != nil {
		return configLayers{}, fmt.Errorf("invalid hook configuration: %w", err)
	}
	if err := cfg.ValidateOptions(); err != nil {
		return configLayers{}, fmt.Errorf("invalid options: %w", err)
	}
	if err := cfg.validateSlotAliases(); err != nil {
		return configLayers{}, fmt.Errorf("invalid slot configuration: %w", err)
	}
	if err := cfg.ValidateProviders(); err != nil {
		return configLayers{}, fmt.Errorf("invalid provider configuration: %w", err)
	}
	if err := cfg.Tools.WebSearch.resolveBaseURLs(baseEnv); err != nil {
		return configLayers{}, fmt.Errorf("invalid web search configuration: %w", err)
	}
	if err := cfg.Tools.WebFetch.resolve(baseEnv); err != nil {
		return configLayers{}, fmt.Errorf("invalid web fetch configuration: %w", err)
	}
	cfg.Options.Remote.resolve(baseEnv)

	if !inside {
		const depth = 2
		const items = 100
		slog.Warn("No git repository detected in working directory, will limit file walk operations", "depth", depth, "items", items)
		assignIfNil(&cfg.Tools.Ls.MaxDepth, depth)
		assignIfNil(&cfg.Tools.Ls.MaxItems, items)
		assignIfNil(&cfg.Options.TUI.Completions.MaxDepth, depth)
		assignIfNil(&cfg.Options.TUI.Completions.MaxItems, items)
	}

	if isAppleTerminal() {
		slog.Warn("Detected Apple Terminal, enabling transparent mode")
		assignIfNil(&cfg.Options.TUI.Transparent, true)
	}

	if worker != nil {
		cfg.expander = workerExpander(worker)
		if err := worker.Request(ctx, "config.agents", cfg.Options.AgentPaths, &cfg.agentFiles); err != nil {
			return configLayers{}, err
		}
	}
	loaded.cfg = cfg
	return loaded, nil
}

// Load loads the configuration from the default paths and returns a
// ConfigStore that owns both the pure-data Config and all runtime state.
func Load(workingDir, dataDir string, debug bool) (*ConfigStore, error) {
	return LoadWorkspace(context.Background(), workingDir, dataDir, debug, nil)
}

type expansionKey struct{}

func LoadWorkspace(ctx context.Context, workingDir, dataDir string, debug bool, worker *shim.Supervisor) (*ConfigStore, error) {
	globalDataPath := globalConfigAt(workingDir)
	// NOTE: Reuse this snapshot so project env cannot redirect keys on reload.
	baseEnv := snapshotProcessEnv()
	loaded, err := loadConfigLayers(ctx, workingDir, dataDir, globalDataPath, debug, baseEnv, nil, worker)
	if err != nil {
		return nil, err
	}
	cfg := loaded.cfg
	store := &ConfigStore{
		config:         cfg,
		execution:      worker,
		workingDir:     workingDir,
		debug:          debug,
		baseEnv:        baseEnv,
		globalDataPath: globalDataPath,
		workspacePath:  loaded.stack.workspace,
		stack:          loaded.stack,
		warnings:       loaded.warnings,
		loadedPaths:    loaded.loadedPaths,
	}

	// Load known providers, this loads the config from catwalk. A failed
	// refresh still yields the cached or embedded catalog, so only an empty
	// list is fatal: starting up without providers is worse than starting
	// up with slightly stale ones.
	providers, err := Providers(cfg)
	if err != nil {
		if len(providers) == 0 {
			return nil, err
		}
		slog.Warn("Continuing with the previously known providers", "error", err)
	}
	store.knownProviders = providers

	liveEnv := env.New()
	store.resolver = NewShellVariableResolver(liveEnv, WithExpander(cfg.expander))
	store.envOnlyResolver = NewEnvOnlyVariableResolver(liveEnv)
	dataTrust := loaded.dataTrust()
	store.dataTrust = dataTrust

	candidate, updates := cfg.stageEnv(baseEnv, nil, loaded.globalEnv)
	if err := cfg.configureProviders(ctx, store, candidate, NewShellVariableResolver(candidate, WithExpander(cfg.expander)), store.knownProviders, withDataTrust(dataTrust)); err != nil {
		return nil, fmt.Errorf("failed to configure providers: %w", err)
	}

	// Agent resolution reads only Options and AgentConfigs, so it runs
	// before the provider check: a fresh install with no provider yet
	// must still expose the built-in agents (angela agent list, and the
	// onboarding path that builds the coder agent right after a
	// provider is chosen). cfg is not published yet, so it is resolved
	// in place rather than through the store.
	prepareResolvedConfig(cfg)
	store.captureStalenessSnapshot(loaded.configPaths)

	if !cfg.IsConfigured() {
		slog.Warn("No providers configured")
	} else {
		resolved, err := resolveSelectedModels(cfg, store.knownProviders)
		if err != nil {
			return nil, fmt.Errorf("failed to configure selected models: %w", err)
		}
		resolved.install(cfg)
	}

	store.applyEnv(cfg, updates)
	return store, nil
}

// mustMarshalConfig marshals the config to JSON bytes, returning empty JSON on
// error.
func mustMarshalConfig(cfg *Config) []byte {
	data, err := json.Marshal(cfg)
	if err != nil {
		return []byte("{}")
	}
	return data
}

func (p *ProviderConfig) configureVertex(e env.Env) error {
	project, location := e.Get("VERTEXAI_PROJECT"), e.Get("VERTEXAI_LOCATION")
	if project == "" || location == "" {
		return fmt.Errorf("provider %s requires VERTEXAI_PROJECT and VERTEXAI_LOCATION", p.ID)
	}
	p.ExtraParams = map[string]string{"project": project, "location": location}
	return nil
}

func (c *Config) configureProviders(ctx context.Context, store *ConfigStore, env env.Env, resolver VariableResolver, knownProviders []catwalk.Provider, opts ...configureProvidersOption) error {
	var options configureProvidersOptions
	for _, opt := range opts {
		opt(&options)
	}
	dataTrust := options.dataTrust
	knownProviderNames := make(map[string]bool)
	envOnly := NewEnvOnlyVariableResolver(env)
	options.key.bindKeyResolver(dataTrust, resolver, envOnly)

	prices := modelPricesFor(knownProviders)

	// When disable_default_providers is enabled, skip all default/embedded
	// providers entirely. Users must fully specify any providers they want.
	// We skip to the custom provider validation loop which handles all
	// user-configured providers uniformly.
	if c.Options.DisableDefaultProviders {
		knownProviders = nil
	}

	// NOTE: Explicit Copilot providers can use OAuth without the catalog.
	restoreCopilotOAuth := func(p *ProviderConfig) error {
		if p.Disable || store.globalDataPath == "" {
			return nil
		}
		token, err := store.loadTokenFromDisk(ScopeGlobal, p.ID)
		if err != nil {
			return fmt.Errorf("read Copilot credentials: %w", err)
		}
		if token == nil {
			return nil
		}
		if err := c.setupCopilotOAuth(p, knownProviders, store.baseEnv); err != nil {
			return err
		}
		p.OAuthToken = token
		p.APIKey = token.AccessToken
		p.APIKeyTemplate = ""
		return nil
	}

	for _, p := range knownProviders {
		knownProviderNames[string(p.ID)] = true
		config, configExists := c.Providers.Get(string(p.ID))
		config.catalogURL = p.APIEndpoint
		// if the user configured a known provider we need to allow it to override a couple of parameters
		if configExists {
			if config.APIKey != "" {
				p.APIKey = config.APIKey
			}
			if len(config.Models) > 0 {
				models := make([]ProviderModel, 0, len(config.Models)+len(p.Models))
				seen := make(map[string]int)

				for _, model := range config.Models {
					if _, ok := seen[model.ID]; ok {
						continue
					}
					seen[model.ID] = len(models)
					if model.Name == "" {
						model.Name = model.ID
					}
					models = append(models, model)
				}
				prices.apply(models)
				for _, model := range p.Models {
					if i, ok := seen[model.ID]; ok {
						models[i].resolveCost(model)
						models[i].resolveImageSupport(model.SupportsImages)
						continue
					}
					seen[model.ID] = len(models)
					if model.Name == "" {
						model.Name = model.ID
					}
					models = append(models, ProviderModel{Model: model})
				}

				config.Models = models
			}
		}

		headers := map[string]string{}
		if len(p.DefaultHeaders) > 0 {
			maps.Copy(headers, p.DefaultHeaders)
		}
		if len(config.ExtraHeaders) > 0 {
			maps.Copy(headers, config.ExtraHeaders)
		}
		// Provider headers use the same error contract as MCP headers:
		// a failing $(...) aborts the provider load with a clear
		// message, and a header that resolves to the empty string
		// (unset bare $VAR under lenient nounset, $(echo), or literal
		// "") is dropped from the outgoing request.
		headerResolver := providerFieldResolver(dataTrust, resolver, envOnly, string(p.ID), "extra_headers")
		for k, v := range headers {
			resolved, err := headerResolver.ResolveValue(v)
			if err != nil {
				return fmt.Errorf("resolving provider %s header %q: %w", p.ID, k, err)
			}
			if resolved == "" {
				delete(headers, k)
				continue
			}
			headers[k] = resolved
		}
		// Start from user config so all user fields survive without
		// explicit copying. Overlay catwalk identity/endpoint fields
		// (already merged with user overrides above).
		prepared := config
		prepared.ID = string(p.ID)
		prepared.Name = p.Name
		prepared.APIKey = p.APIKey
		prepared.APIKeyTemplate = p.APIKey // Store original template for re-resolution
		prepared.Type = p.Type
		if len(prepared.Models) == 0 {
			prepared.Models = wrapCatwalkModels(p.Models, nil)
		}
		prepared.ExtraHeaders = headers
		if prepared.ExtraParams == nil {
			prepared.ExtraParams = make(map[string]string)
		}

		if p.ID == catwalk.InferenceProviderCopilot {
			if err := restoreCopilotOAuth(&prepared); err != nil {
				return err
			}
			// NOTE: Login falls back to the catalog for absent providers.
			if prepared.Disable || prepared.OAuthToken != nil {
				c.Providers.Set(prepared.ID, prepared)
				continue
			}
		}

		if err := c.bindProviderEndpoint(&prepared, dataTrust, resolver, envOnly); err != nil {
			if options.key != nil && options.key.id == prepared.ID {
				return fmt.Errorf("%w; %w", err, ErrProviderVerificationRequired)
			}
			slog.Warn("Skipping provider with unavailable endpoint", "provider", p.ID, "error", err)
			c.Providers.Del(prepared.ID)
			continue
		}
		switch {
		case p.Type == catwalk.TypeVertexAI || p.ID == catwalk.InferenceProviderVertexAI:
			if err := prepared.configureVertex(env); err != nil {
				if configExists {
					slog.Warn("Skipping Vertex AI provider due to missing credentials")
					c.Providers.Del(string(p.ID))
				}
				continue
			}
		case p.ID == catwalk.InferenceProviderAzure:
			if prepared.BaseURL == "" {
				if configExists {
					slog.Warn("Skipping Azure provider due to missing API endpoint", "provider", p.ID)
					c.Providers.Del(string(p.ID))
				}
				continue
			}
			prepared.ExtraParams["apiVersion"] = env.Get("AZURE_OPENAI_API_VERSION")
		case p.ID == catwalk.InferenceProviderBedrock || p.ID == catwalk.InferenceProviderBedrockEurope:
			if p.APIKey == "" && !hasAWSCredentials(env) {
				if configExists {
					slog.Warn("Skipping Bedrock provider due to missing AWS credentials")
					c.Providers.Del(string(p.ID))
				}
				continue
			}
		default:
			// if the provider api or endpoint are missing we skip them
			keyResolver := providerFieldResolver(dataTrust, resolver, envOnly, prepared.ID, "api_key")
			v, err := options.key.resolveAPIKey(&prepared, keyResolver)
			if v == "" || err != nil {
				if configExists {
					slog.Warn("Skipping provider due to missing API key", "provider", p.ID)
					c.Providers.Del(string(p.ID))
				}
				continue
			}
		}
		c.Providers.Set(string(p.ID), prepared)
	}

	// NOTE: Discovery must use the same grant and destination as inference.
	copilotID := string(catwalk.InferenceProviderCopilot)
	for id, pc := range c.Providers.Seq2() {
		if knownProviderNames[id] || pc.Disable {
			continue
		}
		pc.ID = id
		pc.Type = cmp.Or(pc.Type, catwalk.TypeOpenAICompat)
		pc.APIKeyTemplate = pc.APIKey
		if id == copilotID {
			if err := restoreCopilotOAuth(&pc); err != nil {
				return err
			}
		}
		// NOTE: Keep the global OAuth destination available for login even
		// when a local override cannot accept the configured headers.
		setup := c.providerSetup[id]
		if id == copilotID && pc.APIKey == "" && setup.LocalEndpoint && setup.globalHeaders && c.copilotOAuthBaseURL != "" {
			if err := c.setupCopilotOAuth(&pc, knownProviders, store.baseEnv); err != nil {
				return err
			}
		} else if pc.OAuthToken == nil && pc.BaseURL != "" {
			if err := c.bindProviderEndpoint(&pc, dataTrust, resolver, envOnly); err != nil {
				if options.key != nil && options.key.id == id {
					return fmt.Errorf("%w; %w", err, ErrProviderVerificationRequired)
				}
				slog.Warn("Skipping custom provider with unavailable endpoint", "provider", id, "error", err)
				c.Providers.Del(id)
				continue
			}
		}
		if pc.Type == catwalk.TypeVertexAI {
			if err := pc.configureVertex(env); err != nil {
				return err
			}
		}
		if options.key != nil && options.key.id == id {
			if err := options.key.checkProvider(pc); err != nil {
				return err
			}
		}
		c.Providers.Set(id, pc)
	}

	// Discover models concurrently for custom providers that need it.
	// A provider needs discovery when discover_models is explicitly true,
	// or when the models list is empty (auto-trigger, unless opted out).
	needsDiscovery := func(id string, pc ProviderConfig) bool {
		if knownProviderNames[id] || pc.Disable || pc.BaseURL == "" || pc.IsDecisionOnly() {
			return false
		}
		if pc.AutoDiscoverModels != nil {
			return *pc.AutoDiscoverModels
		}
		return len(pc.Models) == 0
	}
	// NOTE: Refresh before starting the shared discovery timeout.
	var copilotRefreshErr error
	if pc, ok := c.Providers.Get(copilotID); ok && needsDiscovery(copilotID, pc) {
		copilotRefreshErr = store.refreshCopilotForDiscovery(ctx, c, pc)
		if copilotRefreshErr != nil {
			slog.Warn("Skipping Copilot discovery after failed credential refresh", "error", copilotRefreshErr)
		}
	}

	type discoveryResult struct {
		models []catwalk.Model
		err    error
	}

	discoveryResults := make(map[string]discoveryResult)
	var mu sync.Mutex
	var wg sync.WaitGroup

	discoverCtx, discoverCancel := context.WithTimeout(ctx, 3*time.Second)
	for id, pc := range c.Providers.Seq2() {
		if !needsDiscovery(id, pc) || id == copilotID && copilotRefreshErr != nil {
			continue
		}
		cfg := discover.Config{
			ID:             id,
			BaseURL:        pc.BaseURL,
			ExistingModels: providerModelsToCatwalk(pc.Models),
		}
		keyResolver := providerFieldResolver(dataTrust, resolver, envOnly, id, "api_key")
		headerResolver := providerFieldResolver(dataTrust, resolver, envOnly, id, "extra_headers")
		wg.Go(func() {
			cfg.APIKey, _ = options.key.resolveAPIKey(&pc, keyResolver)
			cfg.ExtraHeaders = maps.Clone(pc.ExtraHeaders)
			for k, v := range cfg.ExtraHeaders {
				resolved, err := headerResolver.ResolveValue(v)
				if err != nil || resolved == "" {
					delete(cfg.ExtraHeaders, k)
					continue
				}
				cfg.ExtraHeaders[k] = resolved
			}
			models, err := discoverProviderModels(discoverCtx, cfg, pc.Type)
			mu.Lock()
			discoveryResults[id] = discoveryResult{models: models, err: err}
			mu.Unlock()
		})
	}
	wg.Wait()
	discoverCancel()

	// Validate the custom providers.
	for id, providerConfig := range c.Providers.Seq2() {
		if knownProviderNames[id] {
			continue
		}

		providerConfig.Name = cmp.Or(providerConfig.Name, id)
		decisionOnly := providerConfig.IsDecisionOnly()
		if !decisionOnly && !slices.Contains(catwalk.KnownProviderTypes(), providerConfig.Type) &&
			!discover.IsKnownCustomProvider(string(providerConfig.Type)) {
			slog.Warn("Skipping custom provider due to unsupported provider type", "provider", id)
			c.Providers.Del(id)
			continue
		}

		if providerConfig.Disable {
			slog.Debug("Skipping custom provider due to disable flag", "provider", id)
			c.Providers.Del(id)
			continue
		}
		if providerConfig.APIKey == "" {
			slog.Warn("Provider is missing API key, this might be OK for local providers", "provider", id)
		}
		if providerConfig.BaseURL == "" && !decisionOnly {
			slog.Warn("Skipping custom provider due to missing API endpoint", "provider", id)
			c.Providers.Del(id)
			continue
		}

		// Apply discovery results if available.
		if result, ok := discoveryResults[id]; ok {
			if result.err != nil {
				slog.Warn("Model discovery failed", "provider", id)
			} else if len(result.models) > 0 {
				providerConfig.Models = wrapCatwalkModels(result.models, providerConfig.Models)
				slog.Info("Discovered models for provider", "provider", id, "count", len(result.models))
			}
		}

		if options.key != nil && options.key.create && options.key.id == id {
			if !slices.ContainsFunc(providerConfig.Models, func(m ProviderModel) bool { return strings.TrimSpace(m.ID) != "" }) {
				return ErrCustomProviderNeedsModel
			}
		}
		if len(providerConfig.Models) == 0 && !decisionOnly {
			// NOTE: Keep login and logout available without
			// replacing previously usable models.
			if id == copilotID && c.copilotOAuthBaseURL != "" && needsDiscovery(id, providerConfig) &&
				(options.key == nil || options.key.id != id) {
				current := store.Config()
				if current != c && current != nil && current.Providers != nil {
					old, _ := current.Providers.Get(id)
					// NOTE: Never undo logout.
					loggedOut := old.OAuthToken != nil && providerConfig.OAuthToken == nil
					if !loggedOut && !old.Disable && len(old.Models) > 0 {
						return errors.Join(ErrCopilotDiscovery, copilotRefreshErr)
					}
				}
				slog.Warn("Copilot model discovery failed; keeping provider for login only")
				providerConfig.loginOnly = true
			} else {
				slog.Warn("Skipping custom provider because the provider has no models", "provider", id)
				c.Providers.Del(id)
				continue
			}
		}

		keyResolver := providerFieldResolver(dataTrust, resolver, envOnly, id, "api_key")
		apiKey, err := options.key.resolveAPIKey(&providerConfig, keyResolver)
		if apiKey == "" || err != nil {
			if options.key != nil && options.key.id == id && options.key.Key != "" {
				return fmt.Errorf("cannot resolve the submitted key for provider %s; %w", id, ErrProviderVerificationRequired)
			}
			slog.Warn("Provider is missing API key, this might be OK for local providers", "provider", id)
		}

		// Custom-provider headers share the MCP error contract; see
		// the known-provider loop above.
		customHeaderResolver := providerFieldResolver(dataTrust, resolver, envOnly, id, "extra_headers")
		for k, v := range providerConfig.ExtraHeaders {
			resolved, err := customHeaderResolver.ResolveValue(v)
			if err != nil {
				return fmt.Errorf("resolving provider %s header %q: %w", id, k, err)
			}
			if resolved == "" {
				delete(providerConfig.ExtraHeaders, k)
				continue
			}
			providerConfig.ExtraHeaders[k] = resolved
		}

		prices.apply(providerConfig.Models)
		c.Providers.Set(id, providerConfig)
	}

	if c.Providers.Len() == 0 && c.Options.DisableDefaultProviders {
		if copilotRefreshErr != nil {
			return copilotRefreshErr
		}
		return fmt.Errorf("default providers are disabled and there are no custom providers are configured")
	}

	return nil
}

// NOTE: Both the loader and OAuth pass already resolved credentials.
func discoverProviderModels(ctx context.Context, request discover.Config, typ catwalk.Type) ([]catwalk.Model, error) {
	if isOpenAIStyle(typ) {
		request.BaseURL = NormalizeBaseURL(request.BaseURL, typ)
	}
	models, err := discover.DiscoverModels(ctx, request, IdentityResolver())
	if err != nil || len(models) == 0 {
		return nil, err
	}
	if enricher := discover.GetEnricher(string(typ)); enricher != nil {
		models, _ = enricher.EnrichModels(ctx, request, IdentityResolver(), models)
	}
	if request.ID == string(catwalk.InferenceProviderCopilot) && len(request.ExistingModels) == 0 {
		models = slices.DeleteFunc(models, func(m catwalk.Model) bool {
			return strings.TrimSpace(m.ID) == ""
		})
	}
	return models, nil
}

type envSnapshot map[string]string

func envKey(key string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func (s envSnapshot) Get(key string) string { return env.NewFromMap(s).Get(envKey(key)) }
func (s envSnapshot) Env() []string         { return env.NewFromMap(s).Env() }

func snapshotProcessEnv() envSnapshot {
	snapshot := envSnapshot{}
	snapshot.overlay(os.Environ())
	return snapshot
}

func (s envSnapshot) overlay(entries []string) {
	for _, pair := range entries {
		if k, v, ok := strings.Cut(pair, "="); ok && k != "" {
			s[envKey(k)] = v
		}
	}
}

type envUpdate struct {
	key, value string
	unset      bool
	retain     bool
}

func (s *ConfigStore) applyEnv(cfg *Config, updates []envUpdate) {
	s.appliedEnv = make(map[string]string, len(updates))
	for _, u := range updates {
		if u.retain {
			s.appliedEnv[u.key] = u.value
			continue
		}
		var err error
		if u.unset {
			err = os.Unsetenv(u.key)
		} else {
			err = os.Setenv(u.key, u.value)
		}
		if err != nil {
			slog.Warn("Failed to update env var", "key", u.key, "error", err)
		} else if _, managed := cfg.Env[u.key]; managed && !u.unset {
			s.appliedEnv[u.key] = u.value
		}
	}
}

func (c *Config) stageEnv(baseEnv envSnapshot, previous, global map[string]string) (env.Env, []envUpdate) {
	c.providerEnv = baseEnv
	if len(c.Env) == 0 && len(previous) == 0 && len(global) == 0 {
		return env.New(), nil
	}
	trustedEnv := maps.Clone(baseEnv)
	snapshot := snapshotProcessEnv()
	protected := make(map[string]envUpdate)
	replaced := make(envSnapshot)
	for k, applied := range previous {
		key := envKey(k)
		value, present := baseEnv[key]
		if isFunnelEnv(k) || isCloudEndpointEnv(k) {
			// NOTE: Restore startup values on removal or failure.
			protected[key] = envUpdate{key: k, value: value, unset: !present}
			continue
		}
		// NOTE: Don't feed our own output back into the next expansion.
		// Keep runtime edits and variables no longer managed by config.
		if _, managed := c.Env[k]; !managed {
			continue
		}
		if current, ok := snapshot[key]; !ok || current != applied {
			continue
		}
		replaced[key] = applied
		if present {
			snapshot[key] = value
		} else {
			delete(snapshot, key)
		}
	}
	startup := NewShellVariableResolver(baseEnv, WithExpander(c.expander))
	keys := slices.AppendSeq(slices.Collect(maps.Keys(c.Env)), maps.Keys(global))
	slices.Sort(keys)
	var ordinary []string
	for _, k := range slices.Compact(keys) {
		if !isFunnelEnv(k) {
			ordinary = append(ordinary, k)
			continue
		}
		template, present := c.Env[k]
		if !present {
			continue
		}
		if value, ok := resolveEnvVar(startup, k, template); ok {
			protected[envKey(k)] = envUpdate{key: k, value: value}
		}
	}

	// NOTE: Expand ordinary variables against the final Funnel values.
	updates := make([]envUpdate, 0, len(protected)+len(ordinary))
	for key, u := range protected {
		if u.unset {
			delete(snapshot, key)
		} else {
			snapshot[key] = u.value
			trustedEnv[key] = u.value
		}
	}
	// NOTE: Expand in key order, keeping project values out of providerEnv.
	trusted := NewShellVariableResolver(trustedEnv, WithExpander(c.expander))
	staged := NewShellVariableResolver(snapshot, WithExpander(c.expander))
	var pending []string
	for _, k := range ordinary {
		original, inGlobal := global[k]
		merged, inProcess := c.Env[k]
		// NOTE: The SDK sees the process value, so even indirect
		// references in a global override must use trusted inputs.
		if isCloudEndpointEnv(k) {
			if len(pending) != 0 {
				deferred := deferProviderEnv(trustedEnv, pending, global, WithExpander(c.expander))
				if deferred.needsPending(original) {
					trustedEnv = deferred.expanded()
					trusted = NewShellVariableResolver(trustedEnv, WithExpander(c.expander))
					pending = nil
				}
			}
			if value, ok := resolveEnvVar(trusted, k, original); ok {
				key := envKey(k)
				if len(pending) == 0 {
					trustedEnv[key] = value
				} else {
					// NOTE: Preserve expansion order.
					pending = append(pending, k)
				}
				snapshot[key] = value
				protected[key] = envUpdate{key: k, value: value}
			}
			continue
		}
		// NOTE: Only commands require a full comparison to avoid
		// running the same substitution twice.
		command := strings.Contains(original, "$(") || strings.Contains(original, "`")
		share := inGlobal && len(pending) == 0 && original == merged &&
			(!shell.NeedsExpansion(original) || command && maps.Equal(trustedEnv, snapshot))
		var value string
		var ok bool
		if inGlobal && (len(pending) != 0 || !share && command) {
			// NOTE: Later templates can depend on this command. Defer the
			// remaining trusted expansion in order until an endpoint needs it.
			pending = append(pending, k)
		} else if inGlobal {
			value, ok = resolveEnvVar(trusted, k, original)
			if ok {
				trustedEnv[envKey(k)] = value
			}
		}
		if !inProcess {
			continue
		}
		if !share {
			value, ok = resolveEnvVar(staged, k, merged)
		}
		if ok {
			snapshot[envKey(k)] = value
			updates = append(updates, envUpdate{key: k, value: value})
		} else if current, present := replaced[envKey(k)]; present {
			// NOTE: The old value remains ours, not input to a later reload.
			snapshot[envKey(k)] = current
			updates = append(updates, envUpdate{key: k, value: current, retain: true})
		}
	}
	updates = slices.AppendSeq(updates, maps.Values(protected))
	c.providerEnv = trustedEnv
	if len(pending) > 0 {
		c.providerEnv = deferProviderEnv(trustedEnv, pending, global, WithExpander(c.expander))
	}
	return snapshot, updates
}

func resolveEnvVar(resolver VariableResolver, key, value string) (string, bool) {
	resolved := value
	if shell.NeedsExpansion(value) {
		var err error
		resolved, err = resolver.ResolveValue(value)
		if err != nil {
			slog.Warn("Skipping env var due to resolution failure.", "key", key)
			return "", false
		}
	}
	if key == "" || strings.ContainsAny(key, "=\x00") || strings.IndexByte(resolved, 0) >= 0 {
		slog.Warn("Skipping invalid env var", "key", key)
		return "", false
	}
	return resolved, true
}

func (c *Config) setDefaults(workingDir, dataDir string) {
	if c.Options == nil {
		c.Options = &Options{}
	}
	if c.Options.TUI == nil {
		c.Options.TUI = &TUIOptions{}
	}
	if len(c.Options.GlobalContextPaths) == 0 {
		angelaConfigDir := filepath.Dir(globalConfigAt(workingDir))
		c.Options.GlobalContextPaths = []string{
			filepath.Join(angelaConfigDir, "ANGELA.md"),
			filepath.Join(filepath.Dir(angelaConfigDir), "AGENTS.md"),
		}
	}
	slices.Sort(c.Options.GlobalContextPaths)
	c.Options.GlobalContextPaths = slices.Compact(c.Options.GlobalContextPaths)

	if dataDir != "" {
		c.Options.DataDirectory = dataDir
	} else if c.Options.DataDirectory == "" {
		if path, ok := fsext.LookupClosestBounded(workingDir, projectBoundary(workingDir), defaultDataDirectory); ok {
			c.Options.DataDirectory = path
		} else {
			c.Options.DataDirectory = filepath.Join(workingDir, defaultDataDirectory)
		}
	}
	c.Options.DataDirectory = filepath.Clean(filepathext.SmartJoin(workingDir, c.Options.DataDirectory))
	if c.Providers == nil {
		c.Providers = csync.NewMap[string, ProviderConfig]()
	}
	if c.Slots == nil {
		c.Slots = make(map[SlotName]SlotDefinition)
	}
	if c.RecentModels == nil {
		c.RecentModels = make(map[SlotName][]SelectedModel)
	}
	if c.MCP == nil {
		c.MCP = make(map[string]MCPConfig)
	}
	if c.LSP == nil {
		c.LSP = make(map[string]LSPConfig)
	}

	// Apply defaults to LSP configurations
	c.applyLSPDefaults()

	// Add the default context paths if they are not already present
	c.Options.ContextPaths = append(slices.Clone(defaultContextPaths), c.Options.ContextPaths...)

	slices.Sort(c.Options.ContextPaths)
	c.Options.ContextPaths = slices.Compact(c.Options.ContextPaths)

	// Add the default skills directories if not already present.
	for _, dir := range GlobalSkillsDirs() {
		if !slices.Contains(c.Options.SkillsPaths, dir) {
			c.Options.SkillsPaths = append(c.Options.SkillsPaths, dir)
		}
	}

	// Project specific skills dirs.
	c.Options.SkillsPaths = append(c.Options.SkillsPaths, ProjectSkillsDir(workingDir)...)

	// Rebuild the agent directory list in priority-ascending order:
	// global defaults, then any user-configured paths (resolved
	// against workingDir), then project defaults. setDefaults runs
	// twice during initial load (see Load), so dedupeKeepFirst keeps
	// the second run's result identical to the first's.
	agentDirs := make([]string, 0, len(c.Options.AgentPaths)+8)
	agentDirs = append(agentDirs, GlobalAgentDirs()...)
	agentDirs = append(agentDirs, resolveAgentDirs(c.Options.AgentPaths, workingDir)...)
	agentDirs = append(agentDirs, ProjectAgentDirs(workingDir)...)
	c.Options.AgentPaths = dedupeKeepFirst(agentDirs)

	if str, ok := os.LookupEnv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE"); ok {
		c.Options.DisableProviderAutoUpdate, _ = strconv.ParseBool(str)
	}

	if str, ok := os.LookupEnv("ANGELA_DISABLE_DEFAULT_PROVIDERS"); ok {
		c.Options.DisableDefaultProviders, _ = strconv.ParseBool(str)
	}

	if c.Options.Attribution == nil {
		c.Options.Attribution = &Attribution{
			TrailerStyle:  TrailerStyleAssistedBy,
			GeneratedWith: true,
		}
	} else if c.Options.Attribution.TrailerStyle == "" {
		// Migrate deprecated co_authored_by or apply default
		if c.Options.Attribution.CoAuthoredBy != nil {
			if *c.Options.Attribution.CoAuthoredBy {
				c.Options.Attribution.TrailerStyle = TrailerStyleCoAuthoredBy
			} else {
				c.Options.Attribution.TrailerStyle = TrailerStyleNone
			}
		} else {
			c.Options.Attribution.TrailerStyle = TrailerStyleAssistedBy
		}
	}

	c.Options.InitializeAs = cmp.Or(c.Options.InitializeAs, defaultInitializeAs)
}

// resolveAgentDirs expands "~", environment variables, and
// working-directory-relative paths in user-configured agent
// directories.
func resolveAgentDirs(paths []string, workingDir string) []string {
	resolved := make([]string, len(paths))
	for i, p := range paths {
		p = home.Long(p)
		p = os.ExpandEnv(p)
		resolved[i] = filepath.Clean(filepathext.SmartJoin(workingDir, p))
	}
	return resolved
}

// dedupeKeepFirst returns paths with duplicate entries removed,
// keeping each path at its first occurrence's position.
func dedupeKeepFirst(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// powernapDefaults caches the powernap default LSP server catalog. The
// catalog is static and immutable for the life of the process, but
// building it (NewManager + LoadDefaults) is expensive and was previously
// repeated on every config reload. We load it once and only ever read from
// it via GetServer, so a shared instance is safe.
var (
	powernapDefaultsOnce sync.Once
	powernapDefaults     *powernapConfig.Manager
)

func lspDefaultsManager() *powernapConfig.Manager {
	powernapDefaultsOnce.Do(func() {
		m := powernapConfig.NewManager()
		// LoadDefaults only fails on malformed embedded defaults, which
		// would be a build-time bug; treat the manager as usable either
		// way so a transient error never wedges config loading.
		_ = m.LoadDefaults()
		powernapDefaults = m
	})
	return powernapDefaults
}

// applyLSPDefaults applies default values from powernap to LSP configurations
func (c *Config) applyLSPDefaults() {
	// Reuse the process-wide default catalog; building it per reload was a
	// significant chunk of reload latency.
	configManager := lspDefaultsManager()

	// Apply defaults to each LSP configuration
	for name, cfg := range c.LSP {
		// Try to get defaults from powernap based on name or command name.
		base, ok := configManager.GetServer(name)
		if !ok {
			base, ok = configManager.GetServer(cfg.Command)
			if !ok {
				continue
			}
		}
		if cfg.Options == nil {
			cfg.Options = base.Settings
		}
		if cfg.InitOptions == nil {
			cfg.InitOptions = base.InitOptions
		}
		if len(cfg.FileTypes) == 0 {
			cfg.FileTypes = base.FileTypes
		}
		if len(cfg.RootMarkers) == 0 {
			cfg.RootMarkers = base.RootMarkers
		}
		cfg.Command = cmp.Or(cfg.Command, base.Command)
		if len(cfg.Args) == 0 {
			cfg.Args = base.Args
		}
		if len(cfg.Env) == 0 {
			cfg.Env = base.Environment
		}
		// Update the config in the map
		c.LSP[name] = cfg
	}
}

func (c *Config) defaultModelSelection(knownProviders []catwalk.Provider) (largeModel SelectedModel, smallModel SelectedModel, err error) {
	if len(knownProviders) == 0 && c.Providers.Len() == 0 {
		err = fmt.Errorf("no providers configured, please configure at least one provider")
		return largeModel, smallModel, err
	}

	// Use the first provider enabled based on the known providers order
	// if no provider found that is known use the first provider configured
	for _, p := range knownProviders {
		providerConfig, ok := c.Providers.Get(string(p.ID))
		if !ok || providerConfig.Disable || providerConfig.loginOnly {
			continue
		}
		defaultLargeModel := c.GetModel(string(p.ID), p.DefaultLargeModelID)
		if defaultLargeModel == nil {
			slog.Warn("Default large model %s not found for provider %s", p.DefaultLargeModelID, p.ID)
			if len(providerConfig.Models) == 0 {
				return largeModel, smallModel, fmt.Errorf("default large model %s not found for provider %s", p.DefaultLargeModelID, p.ID)
			}
			defaultLargeModel = &providerConfig.Models[0]
		}
		largeModel = SelectedModel{
			Provider: string(p.ID),
			Model:    defaultLargeModel.ID,
		}

		defaultSmallModel := c.GetModel(string(p.ID), p.DefaultSmallModelID)
		if defaultSmallModel == nil {
			slog.Warn("Default small model %s not found for provider %s", p.DefaultSmallModelID, p.ID)
			if len(providerConfig.Models) == 0 {
				return largeModel, smallModel, fmt.Errorf("default small model %s not found for provider %s", p.DefaultSmallModelID, p.ID)
			}
			defaultSmallModel = &providerConfig.Models[0]
		}
		smallModel = SelectedModel{
			Provider: string(p.ID),
			Model:    defaultSmallModel.ID,
		}
		return largeModel, smallModel, err
	}

	enabledProviders := c.EnabledProviders()
	slices.SortFunc(enabledProviders, func(a, b ProviderConfig) int {
		return strings.Compare(a.ID, b.ID)
	})

	if len(enabledProviders) == 0 {
		err = fmt.Errorf("no providers configured, please configure at least one provider")
		return largeModel, smallModel, err
	}

	providerConfig := enabledProviders[0]
	if len(providerConfig.Models) == 0 {
		err = fmt.Errorf("provider %s has no models configured", providerConfig.ID)
		return largeModel, smallModel, err
	}
	defaultLargeModel := c.GetModel(providerConfig.ID, providerConfig.Models[0].ID)
	largeModel = SelectedModel{
		Provider: providerConfig.ID,
		Model:    defaultLargeModel.ID,
	}
	defaultSmallModel := c.GetModel(providerConfig.ID, providerConfig.Models[0].ID)
	smallModel = SelectedModel{
		Provider: providerConfig.ID,
		Model:    defaultSmallModel.ID,
	}
	return largeModel, smallModel, err
}

// resolvedModels holds the result of resolving user-configured model
// selections against the provider catalog.
type resolvedModels struct {
	mainSlot      SlotName
	choreSlot     SlotName
	Main          SelectedModel
	Chore         SelectedModel
	MainFallback  bool // true if Main was corrected to a default
	ChoreFallback bool // true if Chore was corrected to a default
}

// ErrSlotModelNotFound is returned when a slot selects a model that its
// configured provider does not offer.
var ErrSlotModelNotFound = fmt.Errorf("slot model not offered by its provider")

// slotModelError reports whether selected names a model that provider
// does not offer. The provider must already be known to be configured.
func (c *Config) slotModelError(slot SlotName, selected SelectedModel) error {
	if c.GetModel(selected.Provider, selected.Model) != nil {
		return nil
	}
	return fmt.Errorf("%w: %s/%s in slot %q", ErrSlotModelNotFound, selected.Provider, selected.Model, slot)
}

// applyModelOverride layers a user-configured selection on top of a
// default one, resolving the result against the provider catalog. It
// returns the default untouched and fellBack=true when the requested
// provider is not configured, and an error when the provider is
// configured but does not offer the requested model.
func applyModelOverride(cfg *Config, slot SlotName, fallback, override SelectedModel) (resolved SelectedModel, fellBack bool, err error) {
	resolved = fallback
	if override.Model != "" {
		resolved.Model = override.Model
	}
	if override.Provider != "" {
		resolved.Provider = override.Provider
	}
	if len(override.Variant) > 0 {
		resolved.Variant = override.Variant
	}

	if provider, configured := cfg.Providers.Get(resolved.Provider); !configured || provider.loginOnly {
		return fallback, true, nil
	}
	if err := cfg.slotModelError(slot, resolved); err != nil {
		return SelectedModel{}, false, err
	}

	return resolved, false, nil
}

// resolveSelectedModels validates the user's main and chore selections
// against the provider catalog. A selection whose provider is not
// configured falls back to the default; a selection whose provider does
// not offer the model is an error. Other slots are left alone because
// some, like the image slot, name models no chat catalog lists. It is
// pure resolution logic: it does not mutate the store or touch disk.
func resolveSelectedModels(cfg *Config, knownProviders []catwalk.Provider) (resolvedModels, error) {
	var result resolvedModels
	defaultMain, defaultChore, err := cfg.defaultModelSelection(knownProviders)
	if err != nil {
		return result, fmt.Errorf("failed to select default models: %w", err)
	}
	result.mainSlot, _, err = cfg.slotTarget(SlotMain)
	if err != nil {
		return result, err
	}
	result.choreSlot, _, err = cfg.slotTarget(SlotChore)
	if err != nil {
		return result, err
	}
	resolve := func(name, target SlotName, fallback SelectedModel) (SelectedModel, bool, error) {
		override, ok := cfg.Slots[target]
		switch target {
		case SlotMain:
			fallback = defaultMain
		case SlotChore:
			fallback = defaultChore
		default:
			if override.Provider == "" || override.Model == "" {
				return SelectedModel{}, false, fmt.Errorf("slot %q: alias target %q requires provider and model", name, target)
			}
		}
		if !ok {
			return fallback, false, nil
		}
		return applyModelOverride(cfg, name, fallback, override.selectedModel(nil))
	}
	result.Main, result.MainFallback, err = resolve(SlotMain, result.mainSlot, defaultMain)
	if err != nil {
		return result, err
	}
	if result.choreSlot == result.mainSlot {
		// NOTE: A shared target must have the same fallback for both roles.
		result.Chore, result.ChoreFallback = result.Main, result.MainFallback
	} else {
		result.Chore, result.ChoreFallback, err = resolve(SlotChore, result.choreSlot, defaultChore)
		if err != nil {
			return result, err
		}
	}

	// When chore isn't explicitly configured and the provider isn't a
	// known built-in, use the main model as the chore model. This
	// prevents two different models from being requested concurrently
	// for local/openai-compat providers.
	if _, configured := cfg.Slots[SlotChore]; !configured {
		isKnownProvider := false
		for _, kp := range knownProviders {
			if string(kp.ID) == result.Chore.Provider {
				isKnownProvider = true
				break
			}
		}
		if !isKnownProvider {
			slog.Warn("Using main model as chore model for unknown provider", "provider", result.Main.Provider, "model", result.Main.Model)
			result.Chore = result.Main
			// NOTE: The variant is main's own default, not part of
			// the model chore reuses.
			result.Chore.Variant = nil
		}
	}
	return result, nil
}

func (r resolvedModels) install(cfg *Config) {
	cfg.Slots[r.mainSlot] = slotForModel(r.Main)
	cfg.Slots[r.choreSlot] = slotForModel(r.Chore)
}

// lookupConfigs searches config files starting at cwd and walking up
// through the current project. The upward walk stops at the git
// working tree root when one can be detected, otherwise at cwd itself,
// so an unrelated angela.json placed above the project is never picked
// up. Global user-level config locations are always included
// regardless of the boundary.
func lookupConfigs(cwd string) []string {
	return discoverConfigStack(cwd, globalConfigAt(cwd)).paths()
}

// dedupeConfigPathsByIdentity drops entries that resolve to the same
// underlying file as a later, higher-priority entry (for example a
// project angela.json symlinked to the global config, or a working
// directory that happens to sit inside the global config directory).
// Paths are ordered low-to-high priority and loadFromBytes merges array
// fields by concatenation, so reading the same file twice would double
// its hooks, permissions, and MCP server entries. Keeping the last
// occurrence means a duplicated file merges with the priority of the
// most specific place it was found, and the relative order of every
// other, distinct path is left untouched. Paths that do not exist or
// cannot be stat'd are left in place; loadFromConfigPaths already skips
// them when it reads.
func dedupeConfigPathsByIdentity(paths []string) []string {
	keep := make([]bool, len(paths))
	var seen []os.FileInfo
	for i := len(paths) - 1; i >= 0; i-- {
		info, err := os.Stat(paths[i])
		if err != nil {
			keep[i] = true
			continue
		}
		if slices.ContainsFunc(seen, func(s os.FileInfo) bool { return os.SameFile(info, s) }) {
			continue
		}
		seen = append(seen, info)
		keep[i] = true
	}

	out := make([]string, 0, len(paths))
	for i, p := range paths {
		if keep[i] {
			out = append(out, p)
		}
	}
	return out
}

// loadFromConfigPaths reads and merges configPaths in priority order
// (lowest first). Besides the merged Config and the subset of paths
// that actually loaded, it returns the raw, per-layer bytes (after
// permission-pattern expansion) parallel to that path list, so callers
// can run computeDataFieldTrust over the same layers once any
// additional, non-lookupConfigs layers (e.g. the workspace runtime
// sidecar) have also been merged in.
func (l *configLayers) loadFromConfigPaths(ctx context.Context, configPaths []string) (*Config, []string, [][]byte, error) {
	var configs [][]byte
	var loaded []string
	e := env.New()

	for _, path := range configPaths {
		if path == "" {
			continue
		}
		data, err := l.readLayer(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, nil, nil, fmt.Errorf("failed to open config file %s: %w", path, err)
		}
		if len(data) == 0 {
			continue
		}

		if !json.Valid(data) {
			return nil, nil, nil, fmt.Errorf("invalid JSON in config file %s", path)
		}

		data, err = l.prepareLayer(path, data)
		if err != nil {
			return nil, nil, nil, err
		}
		data, err = expandPermissionRulePatterns(ctx, l.stack.trustedConfigLayer(path), data, e)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("config file %s: %w", path, err)
		}

		configs = append(configs, data)
		loaded = append(loaded, path)
	}

	cfg, err := loadFromBytes(configs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("merging config files %s: %w", strings.Join(loaded, ", "), err)
	}
	return cfg, loaded, configs, nil
}

func (l configLayers) dataTrust() *dataFieldTrust {
	return computeDataFieldTrust(l.loadedPaths, l.layers, func(path string) bool {
		return l.stack.trustedConfigLayer(path) || path == l.stack.workspace
	})
}

// expandPermissionRulePatterns resolves tilde and environment-variable
// substitutions inside permissions.rules[].pattern before the generic
// merge runs, so each layer's patterns are expanded against its own
// trust level rather than losing their origin in the merged byte
// stream. Project-level patterns only get tilde and plain $VAR/${VAR}
// substitution, never command execution, because lookupConfigs
// auto-loads project angela.json files -- including from a freshly
// cloned, untrusted repository -- with no confirmation gate. A pattern
// with no "$" or "~" is left untouched (and the file bytes are not
// rewritten) so the common case costs nothing.
func expandPermissionRulePatterns(ctx context.Context, trusted bool, data []byte, e env.Env) ([]byte, error) {
	rules := gjson.GetBytes(data, "permissions.rules")
	if !rules.IsArray() {
		return data, nil
	}

	out := data
	for i, rule := range rules.Array() {
		pattern := rule.Get("pattern")
		if pattern.Type != gjson.String || pattern.String() == "" {
			continue
		}
		expanded, err := expandRulePattern(ctx, pattern.String(), trusted, e)
		if err != nil {
			return nil, fmt.Errorf("permission rule %d: invalid pattern %q: %w", i, pattern.String(), err)
		}
		if expanded == pattern.String() {
			continue
		}
		out, err = sjson.SetBytes(out, fmt.Sprintf("permissions.rules.%d.pattern", i), expanded)
		if err != nil {
			return nil, fmt.Errorf("permission rule %d: %w", i, err)
		}
	}
	return out, nil
}

// expandRulePattern expands a single pattern. Tilde expansion always
// runs -- resolving a leading "~" is no riskier than reading $HOME --
// while the rest of the expansion depends on trust: the full shell
// resolver for trusted config, or a read-only $VAR/${VAR} lookup that
// can never execute a command for everything else.
func expandRulePattern(ctx context.Context, pattern string, trusted bool, e env.Env) (string, error) {
	pattern = home.Long(pattern)
	if trusted {
		if expand, ok := ctx.Value(expansionKey{}).(Expander); ok {
			return expand(ctx, pattern, e.Env())
		}
		return shell.ExpandValue(ctx, pattern, e.Env())
	}
	return os.Expand(pattern, e.Get), nil
}

func loadFromBytes(configs [][]byte) (*Config, error) {
	if len(configs) == 0 {
		return &Config{}, nil
	}

	// The whole-field replacement fields do not take part in the
	// generic merge: it concatenates arrays, and it fails outright
	// when one layer gives a list where another gives a string. Take
	// their values straight from the layers and strip them before
	// merging.
	winners := make(map[string]map[string]map[string]json.RawMessage, len(wholeFieldSections))
	stripped := slices.Clone(configs)
	slots, err := mergeSlotLayers(stripped)
	if err != nil {
		return nil, err
	}
	overrides, err := mergeAgentLayers(stripped)
	if err != nil {
		return nil, err
	}
	for _, section := range wholeFieldSections {
		winners[section.name] = lastFieldLayer(stripped, section)
		var err error
		if stripped, err = stripFields(stripped, section); err != nil {
			return nil, err
		}
	}

	data, err := jsons.Merge(stripped)
	if err != nil {
		return nil, err
	}
	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	dropAgentsWithUnknownFields(&config, data)
	for id, override := range overrides {
		if agent, ok := config.AgentConfigs[id]; ok {
			config.AgentConfigs[id] = mergeAgent(agent, override)
		}
	}
	if err := applyAgentFields(&config, winners[agentsSection]); err != nil {
		return nil, err
	}
	config.Slots = slots
	if err := applyProviderFields(&config, winners[providersSection]); err != nil {
		return nil, err
	}
	return &config, nil
}

// NOTE: A map would lose repeated fields and their decode order.
func jsonObjectFields(obj gjson.Result) iter.Seq2[string, gjson.Result] {
	return func(yield func(string, gjson.Result) bool) {
		if obj.IsObject() {
			obj.ForEach(func(key, value gjson.Result) bool { return yield(key.Str, value) })
		}
	}
}

// NOTE: A deep merge would mix model sources and lose earlier prompts.
func mergeAgentLayers(layers [][]byte) (map[string]Agent, error) {
	overrides := make(map[string]Agent)
	for i, layer := range layers {
		var agents map[string]json.RawMessage
		var entries map[string]Agent
		for name, section := range jsonObjectFields(gjson.ParseBytes(layer)) {
			if !strings.EqualFold(name, agentsSection) {
				continue
			}
			var err error
			layers[i], err = sjson.DeleteBytes(layers[i], name)
			if err != nil {
				return nil, fmt.Errorf("failed to isolate agents: %w", err)
			}
			if entries == nil {
				entries = make(map[string]Agent)
			}
			if section.Type == gjson.Null {
				agents = nil
				clear(entries)
				continue
			}
			if !section.IsObject() {
				return nil, fmt.Errorf("agents must be an object")
			}
			if agents == nil {
				agents = make(map[string]json.RawMessage)
			}
			// NOTE: Repeated IDs replace entries within a layer, case intact.
			for id, agent := range jsonObjectFields(section) {
				agents[id], entries[id], err = splitAgentOverrides(agent)
				if err != nil {
					return nil, fmt.Errorf("agent %q: %w", id, err)
				}
			}
		}
		if entries == nil {
			continue
		}
		for id, entry := range entries {
			overrides[id] = mergeAgent(overrides[id], entry)
		}
		// NOTE: The generic merge and permission lists use exact keys.
		var err error
		layers[i], err = sjson.SetBytes(layers[i], agentsSection, agents)
		if err != nil {
			return nil, fmt.Errorf("failed to restore agents: %w", err)
		}
	}
	return overrides, nil
}

func splitAgentOverrides(agent gjson.Result) (json.RawMessage, Agent, error) {
	doc := json.RawMessage(agent.Raw)
	var override Agent
	for field, raw := range jsonObjectFields(agent) {
		switch {
		case strings.EqualFold(field, "model"):
			if err := decodeAgentModel(raw, &override.Model); err != nil {
				return nil, override, fmt.Errorf("invalid model: %w", err)
			}
		case strings.EqualFold(field, "prompt"):
			if err := json.Unmarshal([]byte(raw.Raw), &override.Prompt); err != nil {
				return nil, override, fmt.Errorf("%w: %w", errInvalidAgentPrompt, err)
			}
		default:
			continue
		}
		var err error
		doc, err = sjson.DeleteBytes(doc, field)
		if err != nil {
			return nil, override, err
		}
	}
	return doc, override, nil
}

func decodeAgentModel(raw gjson.Result, selection *ModelSelection) error {
	// NOTE: Reject even empty IDs before a closer layer can hide them.
	for key := range jsonObjectFields(raw) {
		if strings.EqualFold(key, "provider") || strings.EqualFold(key, "model") {
			return errInlineAgentModel
		}
	}
	decoder := json.NewDecoder(strings.NewReader(raw.Raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(selection)
}

// dropAgentsWithUnknownFields discards agents carrying keys Angela
// does not recognize. Silently ignoring them is worse than it sounds:
// a misspelled "allowed_tool" leaves the agent with no restriction at
// all, so it inherits the coder's full tool set. Markdown agents
// already reject unknown frontmatter; this brings JSON in line.
func dropAgentsWithUnknownFields(cfg *Config, merged []byte) {
	agents := gjson.GetBytes(merged, "agents")
	if !agents.Exists() {
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(agents.Raw), &raw); err != nil {
		return
	}
	for id, doc := range raw {
		decoder := json.NewDecoder(strings.NewReader(string(doc)))
		decoder.DisallowUnknownFields()
		var probe Agent
		if err := decoder.Decode(&probe); err != nil {
			slog.Warn("Ignoring agent with unrecognized configuration",
				"agent", id, "error", err)
			delete(cfg.AgentConfigs, id)
		}
	}
}

const (
	agentsSection    = "agents"
	providersSection = "providers"
)

// wholeFieldSection names an object in the config whose entries carry
// fields that the highest-priority layer naming them replaces whole.
type wholeFieldSection struct {
	name   string
	fields []string
}

// NOTE: Merging would widen permissions or mix compression settings.
var wholeFieldSections = []wholeFieldSection{
	{name: agentsSection, fields: []string{"allowed_tools", "disabled_tools", "allowed_mcp", "allowed_agents"}},
	{name: providersSection, fields: []string{"request_compression"}},
}

// applyAgentFields writes the per-layer winners onto the merged
// config. Without this a layer narrowing allowed_tools would be
// unioned with the broader list beneath it, silently granting back the
// tools it meant to remove.
func applyAgentFields(cfg *Config, winners map[string]map[string]json.RawMessage) error {
	for id, fields := range winners {
		agent, ok := cfg.AgentConfigs[id]
		if !ok {
			continue
		}
		for field, raw := range fields {
			var err error
			switch field {
			case "allowed_tools":
				agent.AllowedTools = nil
				err = json.Unmarshal(raw, &agent.AllowedTools)
			case "disabled_tools":
				agent.DisabledTools = nil
				err = json.Unmarshal(raw, &agent.DisabledTools)
			case "allowed_mcp":
				agent.AllowedMCP = nil
				err = json.Unmarshal(raw, &agent.AllowedMCP)
			case "allowed_agents":
				agent.AllowedAgents = nil
				err = json.Unmarshal(raw, &agent.AllowedAgents)
			}
			if err != nil {
				return fmt.Errorf("agent %q: invalid %s: %w", id, field, err)
			}
		}
		cfg.AgentConfigs[id] = agent
	}
	return nil
}

func applyProviderFields(cfg *Config, winners map[string]map[string]json.RawMessage) error {
	if cfg.Providers == nil {
		return nil
	}
	for id, fields := range winners {
		raw, named := fields["request_compression"]
		provider, ok := cfg.Providers.Get(id)
		if !ok || !named {
			continue
		}
		provider.RequestCompression = nil
		if err := json.Unmarshal(raw, &provider.RequestCompression); err != nil {
			return fmt.Errorf("provider %q: invalid request_compression: %w", id, err)
		}
		cfg.Providers.Set(id, provider)
	}
	return nil
}

// lastFieldLayer collects, per entry of the section and per field, the
// raw JSON from the last layer that set it. Layers are ordered lowest
// to highest priority.
func lastFieldLayer(layers [][]byte, section wholeFieldSection) map[string]map[string]json.RawMessage {
	winners := make(map[string]map[string]json.RawMessage)
	for _, layer := range layers {
		gjson.GetBytes(layer, section.name).ForEach(func(id, entry gjson.Result) bool {
			for _, field := range section.fields {
				value := entry.Get(field)
				if !value.Exists() {
					continue
				}
				fields, ok := winners[id.String()]
				if !ok {
					fields = make(map[string]json.RawMessage)
					winners[id.String()] = fields
				}
				fields[field] = json.RawMessage(value.Raw)
			}
			return true
		})
	}
	return winners
}

// stripFields removes the section's whole-replacement fields from every
// layer so the generic merge never sees them.
func stripFields(layers [][]byte, section wholeFieldSection) ([][]byte, error) {
	stripped := make([][]byte, len(layers))
	for i, layer := range layers {
		out := layer
		var delErr error
		gjson.GetBytes(layer, section.name).ForEach(func(id, _ gjson.Result) bool {
			for _, field := range section.fields {
				out, delErr = sjson.DeleteBytes(out, section.name+"."+EscapePathKey(id.String())+"."+field)
				if delErr != nil {
					return false
				}
			}
			return true
		})
		if delErr != nil {
			return nil, fmt.Errorf("failed to isolate %s fields: %w", section.name, delErr)
		}
		stripped[i] = out
	}
	return stripped, nil
}

func EscapePathKey(key string) string {
	// NOTE: Unlike gjson, sjson treats a leading colon as a type hint.
	escaped := gjson.Escape(key)
	if strings.HasPrefix(escaped, ":") {
		return `\` + escaped
	}
	return escaped
}

func hasAWSCredentials(env env.Env) bool {
	if env.Get("AWS_BEARER_TOKEN_BEDROCK") != "" {
		return true
	}

	if env.Get("AWS_ACCESS_KEY_ID") != "" && env.Get("AWS_SECRET_ACCESS_KEY") != "" {
		return true
	}

	if env.Get("AWS_PROFILE") != "" || env.Get("AWS_DEFAULT_PROFILE") != "" {
		return true
	}

	if env.Get("AWS_REGION") != "" || env.Get("AWS_DEFAULT_REGION") != "" {
		return true
	}

	if env.Get("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") != "" ||
		env.Get("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "" {
		return true
	}

	// File-based credential discovery requires filesystem stats, so do it
	// last and skip it under test. Checking testing.Testing() before the
	// os.Stat call (rather than after, in the && tail) ensures the syscall
	// is never issued during tests, where it otherwise ran unconditionally
	// and only had its result discarded.
	if testing.Testing() {
		return false
	}
	if _, err := os.Stat(filepath.Join(home.Dir(), ".aws/credentials")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(home.Dir(), ".aws/login")); err == nil {
		return true
	}

	return false
}

// GlobalConfig returns the global configuration file path for the application.
func GlobalConfig() string {
	return globalConfigAt("")
}

// NOTE: Resolve relative overrides before state checks without following links.
func globalConfigAt(workingDir string) string {
	if dir := os.Getenv("ANGELA_GLOBAL_CONFIG"); dir != "" {
		dir = filepathext.SmartJoin(workingDir, dir)
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		return filepath.Join(dir, appName+".json")
	}
	return filepath.Join(home.Config(), appName, fmt.Sprintf("%s.json", appName))
}

// ProjectConfigs returns list of current project configs paths.
func ProjectConfigs(cwd string) []string {
	return lookupConfigs(cwd)
}

// GlobalWorkspaceDir returns the directory that holds the global config
// file. It is a real directory that can serve as a workingDir, so config
// loading, scoped writes, and provider resolution behave identically to
// project workspaces.
func GlobalWorkspaceDir() string {
	return filepath.Dir(GlobalConfig())
}

func assignIfNil[T any](ptr **T, val T) {
	if *ptr == nil {
		*ptr = &val
	}
}

func isInsideWorktree() bool {
	bts, err := exec.CommandContext(
		context.Background(),
		"git", "rev-parse",
		"--is-inside-work-tree",
	).CombinedOutput()
	return err == nil && strings.TrimSpace(string(bts)) == "true"
}

// worktreeRoot returns the absolute path of the git working tree root for
// dir, or the empty string if dir is not inside a working tree (bare
// repositories, missing git binary, plain directories, or any other
// failure mode). Linked worktrees and submodules each report their own
// top-level, which is what callers want when bounding lookups.
// worktreeRootCache memoizes the git worktree root per directory. The root
// is stable for the life of the process, so we avoid re-shelling out to
// "git rev-parse" on every config reload. Keyed by the requested dir; the
// value is the resolved root ("" when dir is not in a git worktree).
var worktreeRootCache sync.Map // map[string]string

func worktreeRoot(dir string) string {
	if cached, ok := worktreeRootCache.Load(dir); ok {
		return cached.(string)
	}
	root := computeWorktreeRoot(dir)
	worktreeRootCache.Store(dir, root)
	return root
}

func computeWorktreeRoot(dir string) string {
	cmd := exec.CommandContext(
		context.Background(),
		"git", "rev-parse", "--show-toplevel",
	)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return ""
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	return abs
}

// projectBoundary returns the directory at which an upward configuration
// search rooted at dir should stop. It is the git working tree root when
// one can be detected, otherwise dir itself. Returning dir as a
// fallback keeps Angela from silently adopting state files placed above
// the current project.
func projectBoundary(dir string) string {
	if root := worktreeRoot(dir); root != "" {
		return root
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// GlobalSkillsDirs returns the default directories for Agent Skills.
// Skills in these directories are auto-discovered and their files can be read
// without permission prompts.
func GlobalSkillsDirs() []string {
	if angelaSkills := os.Getenv("ANGELA_SKILLS_DIR"); angelaSkills != "" {
		return []string{angelaSkills}
	}

	paths := []string{
		filepath.Join(home.Config(), appName, "skills"),
		filepath.Join(home.Config(), "agents", "skills"),
		// Per the Agent Skills spec, scan ~/.agents/skills
		filepath.Join(home.Dir(), ".agents", "skills"),
		filepath.Join(home.Dir(), ".claude", "skills"),
	}

	// On Windows, also load from app data on top of `$HOME/.config/angela`.
	// This is here mostly for backwards compatibility.
	if runtime.GOOS == "windows" {
		appData := cmp.Or(
			os.Getenv("LOCALAPPDATA"),
			filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local"),
		)
		paths = append(
			paths,
			filepath.Join(appData, appName, "skills"),
			filepath.Join(appData, "agents", "skills"),
		)
	}

	return paths
}

// projectSkillSubdirs lists the conventional subdirectories where
// project-level skills are discovered. Shared across working-dir and
// git-root lookups to prevent drift when a new convention is added.
var projectSkillSubdirs = []string{
	".agents/skills",
	".angela/skills",
	".claude/skills",
	".cursor/skills",
}

// ProjectSkillsDir returns the default project directories for which Angela
// will look for skills. In addition to the working directory, it also
// checks the git working tree root so that monorepo-level skills are
// discovered when the user is inside a subdirectory.
// Working-directory paths come first so local skills take precedence
// over monorepo-level ones.
func ProjectSkillsDir(workingDir string) []string {
	dirs := make([]string, 0, len(projectSkillSubdirs)*2)
	for _, sub := range projectSkillSubdirs {
		dirs = append(dirs, filepath.Join(workingDir, sub))
	}

	// When the working directory is inside a git repository, also look at
	// the repository root so monorepo-level .agents/skills are found.
	if root := worktreeRoot(workingDir); root != "" && root != workingDir {
		for _, sub := range projectSkillSubdirs {
			dirs = append(dirs, filepath.Join(root, sub))
		}
	}

	return dirs
}

func isAppleTerminal() bool { return os.Getenv("TERM_PROGRAM") == "Apple_Terminal" }

// normalizeHookEvent maps user-provided event names to their canonical
// form. Matching is case-insensitive and accepts snake_case variants
// (e.g. "pre_tool_use" → "PreToolUse").
func normalizeHookEvent(name string) string {
	switch strings.ToLower(strings.ReplaceAll(name, "_", "")) {
	case "pretooluse":
		return hookevents.PreToolUse
	default:
		return name
	}
}

// ValidateHooks normalizes event names and checks that every configured
// hook has a command and a syntactically valid matcher regex. Matcher
// compilation used for matching is owned by hooks.Runner; this function
// only validates up front so the user sees config errors at load time
// rather than on the first tool call.
func (c *Config) ValidateHooks() error {
	// Normalize event name keys.
	for event, eventHooks := range c.Hooks {
		canonical := normalizeHookEvent(event)
		if canonical != event {
			c.Hooks[canonical] = append(c.Hooks[canonical], eventHooks...)
			delete(c.Hooks, event)
		}
	}

	for event, eventHooks := range c.Hooks {
		for i, h := range eventHooks {
			if h.Command == "" {
				return fmt.Errorf("hook %s[%d]: command is required", event, i)
			}
			if h.Matcher == "" {
				continue
			}
			if _, err := regexp.Compile(h.Matcher); err != nil {
				return fmt.Errorf("hook %s[%d]: invalid matcher regex %q: %w", event, i, h.Matcher, err)
			}
		}
	}
	return nil
}
