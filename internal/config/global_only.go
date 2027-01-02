package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/home"
	"github.com/NaturalSelect/angela/internal/permission"
)

var globalOnlyEnvKeys = []string{
	// NOTE: Bind mount checks rely on these engine and socket paths.
	"DOCKER_HOST", "CONTAINER_HOST",
	"XDG_RUNTIME_DIR",
	// NOTE: A reload trusts the global config it finds here.
	"ANGELA_GLOBAL_CONFIG", "XDG_CONFIG_HOME",
}

var funnelEnvKeys = []string{
	// NOTE: Funnel stores node credentials in the global data directory.
	"XDG_DATA_HOME", "LOCALAPPDATA", "HOME", "USERPROFILE",
	// NOTE: tsnet reads login settings from the process environment.
	"TS_AUTHKEY", "TS_AUTH_KEY", "TSNET_FORCE_LOGIN",
	// NOTE: tsnet can also register via OAuth or identity federation.
	"TS_CLIENT_SECRET", "TS_CLIENT_ID", "TS_ID_TOKEN", "TS_AUDIENCE",
}

// NOTE: Windows environment names ignore case.
func isFunnelEnv(name string) bool {
	return slices.ContainsFunc(funnelEnvKeys, func(key string) bool { return strings.EqualFold(key, name) })
}

// NOTE: Vertex also builds its host and path from location and project.
func isCloudEndpointEnv(name string) bool {
	switch strings.ToUpper(name) {
	case "ANTHROPIC_BEDROCK_BASE_URL", "GOOGLE_VERTEX_BASE_URL",
		"VERTEXAI_LOCATION", "VERTEXAI_PROJECT", "ANGELA_VERTEXAI_LOCATION", "ANGELA_VERTEXAI_PROJECT":
		return true
	}
	return false
}

func isGlobalOnlyEnv(name string) bool {
	return isFunnelEnv(name) || isCloudEndpointEnv(name) || slices.ContainsFunc(globalOnlyEnvKeys, func(key string) bool { return strings.EqualFold(key, name) })
}

const DefaultSandboxEnabled = true

// NOTE: Permissions contains only static file rules, not the policy used
// to authorize tool calls. Relative data paths use the future workspace.
type SandboxStartup struct {
	Enabled         bool
	GlobalDirectory string
	DataDirectory   string
	Permissions     *Permissions
}

// NOTE: Match the full loader's case-insensitive layer precedence.
func (s *SandboxStartup) mergeLayer(data []byte) error {
	if err := rejectLegacySandboxDeny(data); err != nil {
		return err
	}
	var layer struct {
		Sandbox *bool `json:"sandbox"`
		Options struct {
			DataDirectory *string `json:"data_directory"`
		} `json:"options"`
		Permissions *struct {
			Rules []permission.Rule `json:"rules"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(data, &layer); err != nil {
		return err
	}
	if layer.Sandbox != nil {
		s.Enabled = *layer.Sandbox
	}
	if layer.Options.DataDirectory != nil {
		s.DataDirectory = *layer.Options.DataDirectory
	}
	if layer.Permissions == nil {
		return nil
	}
	if s.Permissions == nil {
		s.Permissions = &Permissions{}
	}
	for _, rule := range layer.Permissions.Rules {
		rule.Pattern = staticSandboxPattern(rule.Pattern)
		if rule.Pattern == "" {
			continue
		}
		// NOTE: Resolve relative patterns only once the workspace is known.
		ro, rw, roFiles, rwFiles := permission.FilesystemAllowPaths([]permission.Rule{rule}, "")
		if len(ro)+len(rw)+len(roFiles)+len(rwFiles) > 0 || rule.SandboxDenyPath() != "" {
			s.Permissions.Rules = append(s.Permissions.Rules, rule)
		}
	}
	return nil
}

// NOTE: Even the literal prefix of a dynamic pattern could widen a grant.
func staticSandboxPattern(pattern string) string {
	if strings.ContainsAny(pattern, "$`") || strings.Count(pattern, "%") >= 2 {
		return ""
	}
	if !strings.HasPrefix(pattern, "~") {
		return pattern
	}
	if pattern != "~" && !strings.HasPrefix(filepath.ToSlash(pattern), "~/") {
		return ""
	}
	// NOTE: A glob in the home path could grant a parent directory.
	if !filepath.IsAbs(home.Dir()) || strings.ContainsAny(filepath.ToSlash(home.Dir()), "*?[{\\") {
		return ""
	}
	return home.Long(pattern)
}

type startupFlags struct {
	Yolo    *bool `json:"yolo"`
	Sandbox *bool `json:"sandbox"`
}

// NOTE: A higher-priority project alias wins the ordinary merge, but must
// neither supply nor suppress the trusted startup flags.
func (l *configLayers) applyStartupFlags(cfg *Config) error {
	cfg.Yolo, cfg.Sandbox = false, DefaultSandboxEnabled
	for _, path := range slices.Concat([]string{systemConfigPath}, l.stack.global) {
		if path == "" {
			continue
		}
		var data []byte
		if i := slices.Index(l.loadedPaths, path); i >= 0 {
			data = l.layers[i]
		} else if !slices.Contains(l.configPaths, path) {
			// NOTE: Read the deduplicated path directly, never via its alias.
			var err error
			data, err = l.readLayer(path)
			if err != nil {
				return fmt.Errorf("read startup flags in %s: %w", path, err)
			}
		}
		if len(data) == 0 {
			continue
		}
		var flags startupFlags
		if err := json.Unmarshal(data, &flags); err != nil {
			return fmt.Errorf("decode startup flags in %s: %w", path, err)
		}
		if flags.Yolo != nil {
			cfg.Yolo = *flags.Yolo
		}
		if flags.Sandbox != nil {
			cfg.Sandbox = *flags.Sandbox
		}
	}
	return nil
}

// NOTE: Match the loader's case-insensitive JSON field names.
type globalOnlyProbe struct {
	startupFlags
	Env       map[string]string `json:"env"`
	Providers map[string]struct {
		BaseURL      *string         `json:"base_url"`
		APIKey       *string         `json:"api_key"`
		ExtraHeaders json.RawMessage `json:"extra_headers"`
	} `json:"providers"`
	Options struct {
		Remote RemoteOptions `json:"remote"`
	} `json:"options"`
	Tools struct {
		WebSearch struct {
			BaseURLs map[string]string `json:"base_urls"`
		} `json:"web_search"`
		WebFetch ToolWebFetch `json:"web_fetch"`
	} `json:"tools"`
}

// NOTE: Filter before applyEnv. A repository can ship its own sidecar.
func (stack ConfigStack) applyGlobalOnly(cfg *Config, paths []string, layers [][]byte) (map[string]string, error) {
	cfg.providerSetup = make(map[string]ProviderSetup)
	if cfg.Providers != nil {
		for id, p := range cfg.Providers.Seq2() {
			cfg.providerSetup[id] = ProviderSetup{
				BaseURL: p.BaseURL,
				HasKey:  p.APIKey != "",
			}
		}
	}
	globalHeaders := make(headerOrigins)
	trustedEnv := map[string]string{}
	trustedBaseURLs := map[string]string{}
	var trustedFetch ToolWebFetch
	var trustedRemote RemoteOptions
	for i, layer := range layers {
		path := paths[i]
		trusted := stack.trustedConfigLayer(path)

		var probe globalOnlyProbe
		// NOTE: Duplicate fields can mask errors during merge.
		if err := json.Unmarshal(layer, &probe); err != nil {
			return nil, fmt.Errorf("cannot determine config provenance for %s: %w", path, err)
		}

		for id, p := range probe.Providers {
			setup := cfg.providerSetup[id]
			setup.Reserved = setup.Reserved || providerNameReserved(layer, id)
			setup.globalHeaders = globalHeaders.merge(id, gjson.ParseBytes(p.ExtraHeaders), trusted)
			if path == systemConfigPath && p.BaseURL != nil {
				setup.systemURL = *p.BaseURL
			}
			if !trusted {
				setup.LocalEndpoint = setup.LocalEndpoint || p.BaseURL != nil
				setup.LocalKey = setup.LocalKey || p.APIKey != nil
				setup.Reserved = setup.Reserved || setup.LocalKey
			}
			cfg.providerSetup[id] = setup
		}
		if url := probe.Providers["copilot"].BaseURL; trusted && url != nil {
			cfg.copilotOAuthBaseURL = *url
		}

		for name, value := range probe.Env {
			if trusted {
				trustedEnv[name] = value
			} else if isGlobalOnlyEnv(name) {
				slog.Warn("Ignoring env var outside the system and global config", "key", name, "path", path)
			}
		}

		if !trusted && probe.Yolo != nil {
			slog.Warn("Ignoring startup setting outside the system and global config", "field", "yolo", "path", path)
		}
		if !trusted && probe.Sandbox != nil {
			slog.Warn("Ignoring startup setting outside the system and global config", "field", "sandbox", "path", path)
		}

		if key := probe.Options.Remote.TailscaleAuthKey; key != nil {
			if trusted {
				trustedRemote.TailscaleAuthKey = key
			} else {
				slog.Warn("Ignoring remote control setting outside the system and global config", "field", "tailscale_auth_key", "path", path)
			}
		}

		baseURLs := probe.Tools.WebSearch.BaseURLs
		for _, engine := range slices.Sorted(maps.Keys(baseURLs)) {
			if trusted {
				trustedBaseURLs[engine] = baseURLs[engine]
			} else {
				slog.Warn("Ignoring web search base URL outside the system and global config", "engine", engine, "path", path)
			}
		}

		fetch := probe.Tools.WebFetch
		fetchField := func(name string, value, previous *string) *string {
			if value == nil {
				return previous
			}
			if !trusted {
				slog.Warn("Ignoring web fetch setting outside the system and global config", "field", name, "path", path)
				return previous
			}
			return value
		}
		trustedFetch.Engine = fetchField("engine", fetch.Engine, trustedFetch.Engine)
		trustedFetch.BaseURL = fetchField("base_url", fetch.BaseURL, trustedFetch.BaseURL)
		trustedFetch.APIKey = fetchField("api_key", fetch.APIKey, trustedFetch.APIKey)
	}

	// NOTE: Strip all spellings before restoring trusted values.
	for name := range cfg.Env {
		if isGlobalOnlyEnv(name) {
			delete(cfg.Env, name)
		}
	}
	for name, value := range trustedEnv {
		if !isGlobalOnlyEnv(name) {
			continue
		}
		if cfg.Env == nil {
			cfg.Env = map[string]string{}
		}
		cfg.Env[name] = value
	}

	cfg.Tools.WebSearch.BaseURLs = nil
	if len(trustedBaseURLs) > 0 {
		cfg.Tools.WebSearch.BaseURLs = trustedBaseURLs
	}
	cfg.Tools.WebFetch = trustedFetch
	if cfg.Options != nil {
		cfg.Options.Remote = trustedRemote
	}
	return trustedEnv, nil
}
