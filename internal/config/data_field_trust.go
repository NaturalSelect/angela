package config

import (
	"fmt"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// providerTrustFields are the ProviderConfig fields covered by the
// data-field trust split. extra_headers is tracked as a single unit
// covering every key in the map: headers collectively form one
// request's identity, so letting an untrusted layer poison just one
// key while the rest keep the trusted layer's shell-expansion
// privilege offers no real safety margin. command/args/env fields on
// MCPConfig/LSPConfig are deliberately excluded everywhere in this
// file: they already grant arbitrary program execution regardless of
// whether "$(...)" inside them is allowed to run, so restricting
// command substitution there buys nothing.
var providerTrustFields = []string{"api_key", "base_url", "extra_headers"}

// mcpTrustFields are the MCPConfig fields covered by the data-field
// trust split. See providerTrustFields for why extra_headers/headers
// are tracked as a single unit and why command/args/env are excluded.
var mcpTrustFields = []string{"url", "oauth_client_id", "oauth_client_secret", "headers"}

// NOTE: The merge is case sensitive but JSON struct decoding is not. Fold
// only field names, never provider IDs, server names, or individual headers.
func normalizeDataFields(data []byte) ([]byte, error) {
	for _, section := range []struct {
		name   string
		fields []string
	}{{"providers", providerTrustFields}, {"mcp", mcpTrustFields}} {
		name, duplicate := configFieldNames(gjson.ParseBytes(data)).spelling(section.name, true)
		if duplicate {
			return nil, fmt.Errorf("ambiguous config field %s", section.name)
		}
		entries := gjson.GetBytes(data, name)
		var err error
		if name != section.name {
			data, err = renameDataField(data, name, section.name, entries)
			if err != nil {
				return nil, err
			}
		}
		seen := make(map[string]bool)
		for id, entry := range jsonObjectFields(entries) {
			if seen[id] {
				return nil, fmt.Errorf("ambiguous config entry %s.%s", section.name, id)
			}
			seen[id] = true
			keys := configFieldNames(entry)
			for _, field := range section.fields {
				actual, repeated := keys.spelling(field, true)
				if repeated {
					return nil, fmt.Errorf("ambiguous config field %s.%s.%s", section.name, id, field)
				}
				if isHeaderField(field) && hasDuplicateHeaders(entry.Get(actual)) {
					return nil, fmt.Errorf("ambiguous header in %s.%s.%s", section.name, id, field)
				}
				if actual != field {
					prefix := section.name + "." + EscapePathKey(id) + "."
					data, err = renameDataField(data, prefix+actual, prefix+field, entry.Get(actual))
					if err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return data, nil
}

func renameDataField(data []byte, old, canonical string, value gjson.Result) ([]byte, error) {
	data, err := sjson.DeleteBytes(data, old)
	if err != nil {
		return nil, err
	}
	return sjson.SetRawBytes(data, canonical, []byte(value.Raw))
}

// dataFieldTrust records, for provider and MCP config entries, which
// data fields were last set by an untrusted config layer -- one whose
// contents are not user- or admin-authored, e.g. a project-level
// angela.json that lookupConfigs auto-loads even from a freshly
// cloned, untrusted repository. A field with no entry is trusted:
// either every layer that set it was trusted, or no layer ever
// overrode it at all (e.g. a known provider's built-in catwalk
// default, which comes from Go code, not a file).
type dataFieldTrust struct {
	providers map[string]map[string]bool
	mcp       map[string]map[string]bool
}

func (t *dataFieldTrust) providerUntrusted(id, field string) bool {
	return t != nil && t.providers[id][field]
}

func (t *dataFieldTrust) mcpUntrusted(name, field string) bool {
	return t != nil && t.mcp[name][field]
}

func isHeaderField(field string) bool {
	return field == "headers" || field == "extra_headers"
}

func hasDuplicateHeaders(headers gjson.Result) bool {
	seen := make(map[string]bool)
	for name := range jsonObjectFields(headers) {
		if seen[name] {
			return true
		}
		seen[name] = true
	}
	return false
}

type headerOrigins map[string]map[string]bool

// NOTE: The merger keeps the previous value for null, even inside maps.
func (h headerOrigins) merge(id string, headers gjson.Result, track bool) bool {
	for name, value := range jsonObjectFields(headers) {
		if value.Type == gjson.Null {
			continue
		}
		if !track || value.Str == "" {
			delete(h[id], name)
			continue
		}
		if h[id] == nil {
			h[id] = make(map[string]bool)
		}
		h[id][name] = true
	}
	return len(h[id]) != 0
}

func computeDataFieldTrust(paths []string, layers [][]byte, isTrusted func(path string) bool) *dataFieldTrust {
	trust := &dataFieldTrust{
		providers: make(map[string]map[string]bool),
		mcp:       make(map[string]map[string]bool),
	}
	providerHeaders, mcpHeaders := make(headerOrigins), make(headerOrigins)
	for i, layer := range layers {
		trusted := isTrusted(paths[i])
		markUntrustedFields(trust.providers, providerHeaders, layer, "providers", providerTrustFields, trusted)
		markUntrustedFields(trust.mcp, mcpHeaders, layer, "mcp", mcpTrustFields, trusted)
	}
	return trust
}

func markUntrustedFields(dst map[string]map[string]bool, headers headerOrigins, layer []byte, topKey string, fields []string, trusted bool) {
	section, _ := configFieldNames(gjson.ParseBytes(layer)).spelling(topKey, true)
	for id, entity := range jsonObjectFields(gjson.GetBytes(layer, section)) {
		keys := configFieldNames(entity)
		for _, field := range fields {
			actual, _ := keys.spelling(field, true)
			value := entity.Get(actual)
			if value.Type == gjson.Null {
				continue
			}
			m, ok := dst[id]
			if !ok {
				m = make(map[string]bool)
				dst[id] = m
			}
			if isHeaderField(field) {
				m[field] = headers.merge(id, value, !trusted)
			} else {
				m[field] = !trusted
			}
		}
	}
}

// configureProvidersOptions holds optional parameters for
// Config.configureProviders. It exists so the many existing tests that
// construct a Config/ConfigStore directly and call configureProviders
// without any data-field trust information keep compiling unchanged;
// only Load and reloadFromDiskLocked -- which compute a real
// dataFieldTrust from the on-disk layers -- need to pass it.
type configureProvidersOptions struct {
	key       *providerKeyChange
	dataTrust *dataFieldTrust
}

// configureProvidersOption customizes configureProviders.
type configureProvidersOption func(*configureProvidersOptions)

// withDataTrust supplies the per-field trust classification computed
// from the config layers that were actually merged (disk layers plus,
// when present, the workspace runtime sidecar). Omitting it leaves
// every provider/MCP data field trusted, matching the pre-trust-split
// behavior.
func withDataTrust(t *dataFieldTrust) configureProvidersOption {
	return func(o *configureProvidersOptions) { o.dataTrust = t }
}

func withProviderKeyChange(key *providerKeyChange) configureProvidersOption {
	return func(o *configureProvidersOptions) { o.key = key }
}

// providerFieldResolver returns the resolver to use for a specific
// provider data field without taking any ConfigStore lock. Callers
// that already hold store.writeMu (configureProviders, invoked from
// Load and reloadFromDiskLocked while the write lock is held) must use
// this instead of the public, lock-taking ConfigStore.ProviderFieldResolver.
func providerFieldResolver(trust *dataFieldTrust, shell, envOnly VariableResolver, providerID, field string) VariableResolver {
	if trust.providerUntrusted(providerID, field) {
		return envOnly
	}
	return shell
}

// discoveryFieldResolver returns the resolver for model discovery's
// HTTP request, which resolves base_url/api_key/extra_headers through
// one shared resolver. Trust is evaluated per entity rather than per
// field here: if any of the fields discovery touches was last set by
// an untrusted layer, the whole discovery request falls back to
// env-only resolution.
func discoveryFieldResolver(trust *dataFieldTrust, shell, envOnly VariableResolver, providerID string) VariableResolver {
	for _, field := range providerTrustFields {
		if trust.providerUntrusted(providerID, field) {
			return envOnly
		}
	}
	return shell
}
