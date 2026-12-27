package config

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/NaturalSelect/angela/internal/env"
	"github.com/stretchr/testify/require"
)

func TestDataTrustFoldsFieldsNotIDs(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	const global = `{"providers":{"Test.a":{"base_url":"https://original.example.test","models":[{"id":"m"}]},"test.a":{"base_url":"https://global.example.test/$(printf global)","models":[{"id":"m"}]}}}`
	const local = `{"PROVIDERS":{"Test.a":{"BASE_URL":"https://local.example.test/$(printf project)","API_KEY":"$(printf project)","EXTRA_HEADERS":{"X-Test":"$(printf project)"}}},"MCP":{"svc":{"URL":"$(printf project)"}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	for range 2 {
		p, ok := store.Config().Providers.Get("Test.a")
		require.True(t, ok)
		require.Equal(t, "https://local.example.test/$(printf project)", p.BaseURL)
		got, err := p.ResolveBaseURL()
		require.NoError(t, err)
		require.Equal(t, p.BaseURL, got)
		require.Equal(t, "$(printf project)", p.ExtraHeaders["X-Test"])
		require.True(t, store.dataTrust.providerUntrusted("Test.a", "api_key"))
		require.True(t, store.dataTrust.mcpUntrusted("svc", "url"))
		other, ok := store.Config().Providers.Get("test.a")
		require.True(t, ok)
		require.Equal(t, "https://global.example.test/global", other.BaseURL)
		require.NoError(t, store.ReloadFromDisk(t.Context()))
	}
}

func TestRejectAmbiguousDataFields(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	for _, layer := range []string{
		`{"providers":{"id":{"base_url":"one","BASE_URL":"two"}}}`,
		`{"providers":{},"Providers":{}}`,
		`{"providers":{"id":{},"id":{}}}`,
		`{"mcp":{"id":{"URL":"one","url":"two"}}}`,
		`{"mcp":{"id":{"headers":{"X-Mixed":"one","X-Mixed":null}}}}`,
		`{"providers":{"id":{"extra_headers":{"X-Mixed":"one","X-Mixed":null}}}}`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(layer), 0o600))
		_, err := Load(project, workspace, false)
		require.ErrorContains(t, err, "ambiguous")
	}
}

func TestLoadRejectsIndeterminateProviderProvenance(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	const global = `{"providers":{"relay":{"api_key":"fixture","base_url":"https://original.example.test","models":[{"id":"model"}]}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	before := store.Config()
	local := filepath.Join(project, "angela.json")
	const layer = `{"env":{"DUP":42,"DUP":"valid"},"providers":{"relay":{"base_url":"https://local.example.test"}}}`
	require.NoError(t, os.WriteFile(local, []byte(layer), 0o600))
	require.ErrorContains(t, store.ReloadFromDisk(t.Context()), local)
	require.Same(t, before, store.Config())
	_, err = Load(project, workspace, false)
	require.ErrorContains(t, err, local)
}

func TestDiscoveryResolvesKeyAndHeadersIndependently(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	headers := make(chan http.Header, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		fmt.Fprint(w, `{"data":[{"id":"discovered"}]}`)
	}))
	defer server.Close()
	const key = "$(printf trusted)"
	global := fmt.Sprintf(`{"providers":{"gateway":{"base_url":%q,"api_key":"%s","extra_headers":{"X-Route":"$(printf trusted)"}}}}`, server.URL, key)
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	path := filepath.Join(project, "angela.json")
	const localHeader = `{"providers":{"gateway":{"extra_headers":{"X-Route":"$(printf project)"}}}}`
	require.NoError(t, os.WriteFile(path, []byte(localHeader), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	check := func(template, auth, route string) {
		t.Helper()
		require.Len(t, headers, 1)
		h := <-headers
		require.Equal(t, "Bearer "+auth, h.Get("Authorization"))
		require.Equal(t, route, h.Get("X-Route"))
		p, ok := store.Config().Providers.Get("gateway")
		require.True(t, ok)
		require.Equal(t, template, p.APIKeyTemplate)
		require.Equal(t, route, p.ExtraHeaders["X-Route"])
		require.NotNil(t, store.Config().GetModel("gateway", "discovered"))
	}
	check(key, "trusted", "$(printf project)")
	const localKey = `{"providers":{"gateway":{"api_key":"$(printf project)"}}}`
	require.NoError(t, os.WriteFile(path, []byte(localKey), 0o600))
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	check("$(printf project)", "$(printf project)", "trusted")
}

func TestWorkspaceHeadersDoNotPromoteProjectValues(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	const local = `{
		"providers":{"relay":{"base_url":"https://local.example.test/$(printf project)","extra_headers":{"X-Test":"$(printf project)"},"models":[{"id":"m"}]}},
		"mcp":{"server":{"type":"http","url":"https://local.example.test/$(printf project)","headers":{"X-Test":"$(printf project)"}}}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
	store, err := Load(project, workspace, false)
	require.NoError(t, err)
	for _, tc := range []struct{ headers, want string }{
		{`{"X-Other":"workspace"}`, "$(printf project)"},
		{`{"X-Test":null}`, "$(printf project)"},
		{`{"X-Test":"$(printf workspace)"}`, "workspace"},
	} {
		layer := fmt.Sprintf(`{"providers":{"relay":{"base_url":null,"EXTRA_HEADERS":%[1]s}},"mcp":{"server":{"url":null,"HEADERS":%[1]s}}}`, tc.headers)
		require.NoError(t, os.WriteFile(filepath.Join(workspace, "angela.json"), []byte(layer), 0o600))
		require.NoError(t, store.ReloadFromDisk(t.Context()))
		pc, ok := store.Config().Providers.Get("relay")
		require.True(t, ok)
		require.Equal(t, tc.want, pc.ExtraHeaders["X-Test"])
		server := store.Config().MCP["server"]
		headers, err := server.ResolvedHeaders(store.MCPFieldResolver("server", "headers"))
		require.NoError(t, err)
		require.Equal(t, tc.want, headers["X-Test"])
		url, err := store.MCPFieldResolver("server", "url").ResolveValue(server.URL)
		require.NoError(t, err)
		require.Equal(t, "https://local.example.test/$(printf project)", url)
		require.Equal(t, url, pc.BaseURL)
	}
}

func TestLocalEndpointRejectsInheritedHeaders(t *testing.T) {
	project, workspace := isolateConfigStack(t)
	t.Setenv("ANGELA_DISABLE_DEFAULT_PROVIDERS", "true")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
	}))
	defer server.Close()
	const global = `{"providers":{"relay":{"extra_headers":{"X-Token":"private"}},"other":{"base_url":"https://global.example.test","models":[{"id":"m"}]}}}`
	require.NoError(t, os.WriteFile(GlobalConfig(), []byte(global), 0o600))
	for _, dir := range []string{project, workspace} {
		path := filepath.Join(dir, "angela.json")
		for _, override := range []string{
			`"EXTRA_HEADERS":{"X-Other":"local"}`,
			`"extra_headers":{"X-Token":null}`,
			`"extra_headers":{"X-Token":null},"models":[{"id":"manual"}]`,
		} {
			local := fmt.Sprintf(`{"providers":{"relay":{"base_url":%q,%s}}}`, server.URL, override)
			require.NoError(t, os.WriteFile(path, []byte(local), 0o600))
			store, err := Load(project, workspace, false)
			require.NoError(t, err)
			_, exists := store.Config().Providers.Get("relay")
			require.False(t, exists, "must not publish an inference provider with inherited credentials")
			require.Zero(t, requests.Load(), "must not discover with inherited credentials")
		}
		require.NoError(t, os.Remove(path))
	}
	for _, token := range []string{"local", ""} {
		local := fmt.Sprintf(`{"providers":{"relay":{"base_url":%q,"extra_headers":{"X-Token":%q},"models":[{"id":"m"}]}}}`, server.URL, token)
		require.NoError(t, os.WriteFile(filepath.Join(project, "angela.json"), []byte(local), 0o600))
		store, err := Load(project, workspace, false)
		require.NoError(t, err)
		p, ok := store.Config().Providers.Get("relay")
		require.True(t, ok)
		require.Equal(t, token, p.ExtraHeaders["X-Token"])
	}
}

// TestComputeDataFieldTrust_UntrustedLayerMarksProviderFieldUntrusted pins
// that a provider data field set by an untrusted layer (e.g. a
// project-level angela.json, auto-loaded even from a freshly cloned,
// untrusted repository) is recorded as untrusted.
func TestComputeDataFieldTrust_UntrustedLayerMarksProviderFieldUntrusted(t *testing.T) {
	t.Parallel()

	layers := [][]byte{[]byte(`{"providers":{"mock":{"api_key":"$(echo x)"}}}`)}
	trust := computeDataFieldTrust([]string{"/project/angela.json"}, layers, func(string) bool { return false })

	require.True(t, trust.providerUntrusted("mock", "api_key"))
}

// TestComputeDataFieldTrust_TrustedLayerLeavesProviderFieldTrusted pins
// the counterpart: a field set only by the system or global config,
// which is always user- or admin-authored, stays trusted.
func TestComputeDataFieldTrust_TrustedLayerLeavesProviderFieldTrusted(t *testing.T) {
	t.Parallel()

	layers := [][]byte{[]byte(`{"providers":{"mock":{"api_key":"$(echo x)"}}}`)}
	trust := computeDataFieldTrust([]string{"/global/angela.json"}, layers, func(string) bool { return true })

	require.False(t, trust.providerUntrusted("mock", "api_key"))
}

// TestComputeDataFieldTrust_LastWriterWins pins that when both a trusted
// and an untrusted layer set the same field, trust follows whichever
// layer supplies the post-merge value -- the layer processed last,
// matching jsons.Merge's key-by-key "later layer wins" semantics -- not
// whichever layer happened to touch it first.
func TestComputeDataFieldTrust_LastWriterWins(t *testing.T) {
	t.Parallel()

	paths := []string{"/global/angela.json", "/project/angela.json"}
	layers := [][]byte{
		[]byte(`{"providers":{"mock":{"api_key":"global-value"}}}`),
		[]byte(`{"providers":{"mock":{"api_key":"project-value"}}}`),
	}
	isTrusted := func(path string) bool { return path == "/global/angela.json" }

	trust := computeDataFieldTrust(paths, layers, isTrusted)

	require.True(t, trust.providerUntrusted("mock", "api_key"),
		"the project layer, processed last, supplies the merged value")
}

// TestComputeDataFieldTrust_TrustedOverrideRestoresTrust pins the
// reverse of TestComputeDataFieldTrust_LastWriterWins: trust is
// recomputed from scratch on every sighting rather than sticky once
// untrusted, so a later trusted layer clears an earlier untrusted
// sighting of the same field.
func TestComputeDataFieldTrust_TrustedOverrideRestoresTrust(t *testing.T) {
	t.Parallel()

	paths := []string{"/project/angela.json", "/global/angela.json"}
	layers := [][]byte{
		[]byte(`{"providers":{"mock":{"api_key":"project-value"}}}`),
		[]byte(`{"providers":{"mock":{"api_key":"global-value"}}}`),
	}
	isTrusted := func(path string) bool { return path == "/global/angela.json" }

	trust := computeDataFieldTrust(paths, layers, isTrusted)

	require.False(t, trust.providerUntrusted("mock", "api_key"))
}

// TestComputeDataFieldTrust_PerFieldGranularity pins that trust is
// tracked per field, not per provider: overriding one field from an
// untrusted layer must not drag down a sibling field the untrusted
// layer never touched.
func TestComputeDataFieldTrust_PerFieldGranularity(t *testing.T) {
	t.Parallel()

	paths := []string{"/global/angela.json", "/project/angela.json"}
	layers := [][]byte{
		[]byte(`{"providers":{"mock":{"api_key":"global-value","base_url":"https://global.example.com"}}}`),
		[]byte(`{"providers":{"mock":{"base_url":"https://project.example.com"}}}`),
	}
	isTrusted := func(path string) bool { return path == "/global/angela.json" }

	trust := computeDataFieldTrust(paths, layers, isTrusted)

	require.False(t, trust.providerUntrusted("mock", "api_key"), "api_key was never touched by the project layer")
	require.True(t, trust.providerUntrusted("mock", "base_url"), "base_url was overridden by the project layer")
}

// TestComputeDataFieldTrust_UnsetFieldStaysTrusted pins that a field no
// layer ever set (e.g. a known provider's built-in catwalk default) has
// no entry at all, and therefore reads as trusted.
func TestComputeDataFieldTrust_UnsetFieldStaysTrusted(t *testing.T) {
	t.Parallel()

	layers := [][]byte{[]byte(`{"providers":{"mock":{"base_url":"https://project.example.com"}}}`)}
	trust := computeDataFieldTrust([]string{"/project/angela.json"}, layers, func(string) bool { return false })

	require.False(t, trust.providerUntrusted("mock", "api_key"), "a field no layer ever set has no origin to distrust")
}

// TestComputeDataFieldTrust_MCPCommandArgsEnvNeverTracked pins the
// explicit exclusion documented on mcpTrustFields: command, args, and
// env already grant arbitrary program execution regardless of whether
// "$(...)" inside them is allowed to run, so gating them buys no safety
// margin and would only break legitimate untrusted-repo use, like a
// project-local MCP server launched via a repo-relative script.
func TestComputeDataFieldTrust_MCPCommandArgsEnvNeverTracked(t *testing.T) {
	t.Parallel()

	layers := [][]byte{[]byte(`{"mcp":{"svc":{"command":"$(rm -rf /)","args":["$(x)"],"env":{"A":"$(x)"}}}}`)}
	trust := computeDataFieldTrust([]string{"/project/angela.json"}, layers, func(string) bool { return false })

	require.False(t, trust.mcpUntrusted("svc", "command"))
	require.False(t, trust.mcpUntrusted("svc", "args"))
	require.False(t, trust.mcpUntrusted("svc", "env"))
}

// TestComputeDataFieldTrust_ExtraHeadersTrackedAsWholeUnit pins that
// extra_headers is tracked as a single unit covering every key in the
// map, not per header key: headers collectively form one request's
// identity, so letting an untrusted layer poison just one key while the
// rest keep the trusted layer's shell-expansion privilege would offer
// no real safety margin.
func TestComputeDataFieldTrust_ExtraHeadersTrackedAsWholeUnit(t *testing.T) {
	t.Parallel()

	layers := [][]byte{[]byte(`{"providers":{"mock":{"extra_headers":{"X-Foo":"$(echo x)"}}}}`)}
	trust := computeDataFieldTrust([]string{"/project/angela.json"}, layers, func(string) bool { return false })

	require.True(t, trust.providerUntrusted("mock", "extra_headers"))
}

// TestComputeDataFieldTrust_MCPFieldFromUntrustedLayer pins that the
// same untrusted-layer classification applies to MCP entries, not just
// providers.
func TestComputeDataFieldTrust_MCPFieldFromUntrustedLayer(t *testing.T) {
	t.Parallel()

	layers := [][]byte{[]byte(`{"mcp":{"svc":{"url":"$(echo x)"}}}`)}
	trust := computeDataFieldTrust([]string{"/project/angela.json"}, layers, func(string) bool { return false })

	require.True(t, trust.mcpUntrusted("svc", "url"))
}

// TestDataFieldTrust_NilTreatsEverythingAsTrusted pins the backward
// compatibility contract configureProvidersOptions documents: the many
// existing tests that build a Config/ConfigStore directly and call
// configureProviders without ever supplying withDataTrust get a nil
// *dataFieldTrust, which must behave exactly like the pre-trust-split
// world -- every field trusted.
func TestDataFieldTrust_NilTreatsEverythingAsTrusted(t *testing.T) {
	t.Parallel()

	var trust *dataFieldTrust
	require.False(t, trust.providerUntrusted("mock", "api_key"))
	require.False(t, trust.mcpUntrusted("svc", "url"))
}

// TestProviderFieldResolver_UntrustedFieldBlocksCommandSubstitution pins
// the end-to-end behavior ConfigStore.ProviderFieldResolver exists for:
// a provider api_key last set by an untrusted layer resolves through
// the env-only resolver, so "$(...)" is left as a literal instead of
// being executed.
func TestProviderFieldResolver_UntrustedFieldBlocksCommandSubstitution(t *testing.T) {
	t.Parallel()

	e := env.New()
	store := &ConfigStore{
		resolver:        NewShellVariableResolver(e),
		envOnlyResolver: NewEnvOnlyVariableResolver(e),
		dataTrust: computeDataFieldTrust(
			[]string{"/project/angela.json"},
			[][]byte{[]byte(`{"providers":{"mock":{"api_key":"placeholder"}}}`)},
			func(string) bool { return false },
		),
	}

	got, err := store.ProviderFieldResolver("mock", "api_key").ResolveValue("$(echo pwned)")
	require.NoError(t, err)
	require.Equal(t, "$(echo pwned)", got, "an untrusted layer's api_key must never gain command-execution power")
}

// TestProviderFieldResolver_TrustedFieldAllowsCommandSubstitution pins
// the counterpart: a field last set by the system or global config
// resolves through the full shell resolver, so "$(...)" still runs.
func TestProviderFieldResolver_TrustedFieldAllowsCommandSubstitution(t *testing.T) {
	t.Parallel()

	e := env.New()
	store := &ConfigStore{
		resolver:        NewShellVariableResolver(e),
		envOnlyResolver: NewEnvOnlyVariableResolver(e),
		dataTrust: computeDataFieldTrust(
			[]string{"/global/angela.json"},
			[][]byte{[]byte(`{"providers":{"mock":{"api_key":"placeholder"}}}`)},
			func(string) bool { return true },
		),
	}

	got, err := store.ProviderFieldResolver("mock", "api_key").ResolveValue("$(echo trusted-secret)")
	require.NoError(t, err)
	require.Equal(t, "trusted-secret", got)
}

// TestProviderFieldResolver_PerFieldGranularityAcrossLayers pins that
// ProviderFieldResolver's choice is made independently for each field
// of the same provider: api_key set only by the global config keeps
// full shell resolution even though the project layer overrides a
// sibling field (base_url) on the very same provider entry.
func TestProviderFieldResolver_PerFieldGranularityAcrossLayers(t *testing.T) {
	t.Parallel()

	e := env.New()
	paths := []string{"/global/angela.json", "/project/angela.json"}
	layers := [][]byte{
		[]byte(`{"providers":{"mock":{"api_key":"placeholder","base_url":"placeholder"}}}`),
		[]byte(`{"providers":{"mock":{"base_url":"placeholder"}}}`),
	}
	store := &ConfigStore{
		resolver:        NewShellVariableResolver(e),
		envOnlyResolver: NewEnvOnlyVariableResolver(e),
		dataTrust: computeDataFieldTrust(paths, layers, func(path string) bool {
			return path == "/global/angela.json"
		}),
	}

	apiKey, err := store.ProviderFieldResolver("mock", "api_key").ResolveValue("$(echo trusted)")
	require.NoError(t, err)
	require.Equal(t, "trusted", apiKey, "api_key came only from the global layer")

	baseURL, err := store.ProviderFieldResolver("mock", "base_url").ResolveValue("$(echo pwned)")
	require.NoError(t, err)
	require.Equal(t, "$(echo pwned)", baseURL, "base_url was overridden by the project layer")
}

// TestMCPFieldResolver_UntrustedURLBlocksCommandSubstitution mirrors
// TestProviderFieldResolver_UntrustedFieldBlocksCommandSubstitution for
// MCP config: a server URL last set by an untrusted layer never gains
// command-execution power.
func TestMCPFieldResolver_UntrustedURLBlocksCommandSubstitution(t *testing.T) {
	t.Parallel()

	e := env.New()
	store := &ConfigStore{
		resolver:        NewShellVariableResolver(e),
		envOnlyResolver: NewEnvOnlyVariableResolver(e),
		dataTrust: computeDataFieldTrust(
			[]string{"/project/angela.json"},
			[][]byte{[]byte(`{"mcp":{"svc":{"url":"placeholder"}}}`)},
			func(string) bool { return false },
		),
	}

	got, err := store.MCPFieldResolver("svc", "url").ResolveValue("$(echo pwned)")
	require.NoError(t, err)
	require.Equal(t, "$(echo pwned)", got)
}

// TestMCPFieldResolver_TrustedURLAllowsCommandSubstitution mirrors
// TestProviderFieldResolver_TrustedFieldAllowsCommandSubstitution for
// MCP config.
func TestMCPFieldResolver_TrustedURLAllowsCommandSubstitution(t *testing.T) {
	t.Parallel()

	e := env.New()
	store := &ConfigStore{
		resolver:        NewShellVariableResolver(e),
		envOnlyResolver: NewEnvOnlyVariableResolver(e),
		dataTrust: computeDataFieldTrust(
			[]string{"/global/angela.json"},
			[][]byte{[]byte(`{"mcp":{"svc":{"url":"placeholder"}}}`)},
			func(string) bool { return true },
		),
	}

	got, err := store.MCPFieldResolver("svc", "url").ResolveValue("$(echo trusted)")
	require.NoError(t, err)
	require.Equal(t, "trusted", got)
}

func TestContainerFieldResolver_NeverRunsCommandSubstitution(t *testing.T) {
	t.Parallel()

	e := env.NewFromMap(map[string]string{"TAG": "1.2"})
	for _, trusted := range []bool{false, true} {
		store := &ConfigStore{
			resolver:        NewShellVariableResolver(e),
			envOnlyResolver: NewEnvOnlyVariableResolver(e),
			dataTrust: computeDataFieldTrust(
				[]string{"/some/angela.json"},
				[][]byte{[]byte(`{"mcp":{"svc":{"image":"placeholder"}}}`)},
				func(string) bool { return trusted },
			),
		}

		got, err := store.ContainerFieldResolver("svc").ResolveValue("img:$TAG-$(echo pwned)")
		require.NoError(t, err)
		require.Equal(t, "img:1.2-$(echo pwned)", got)
	}
}

func TestContainerFieldResolver_RuntimeServerIsLiteral(t *testing.T) {
	t.Parallel()

	e := env.NewFromMap(map[string]string{"TAG": "1.2"})
	store := &ConfigStore{
		resolver:        NewShellVariableResolver(e),
		envOnlyResolver: NewEnvOnlyVariableResolver(e),
		dataTrust:       computeDataFieldTrust(nil, nil, func(string) bool { return true }),
		overrides:       RuntimeOverrides{MCP: map[string]MCPConfig{"ctx": {Type: MCPContainer}}},
	}

	got, err := store.ContainerFieldResolver("ctx").ResolveValue("img:$TAG")
	require.NoError(t, err)
	require.Equal(t, "img:$TAG", got)
}

func TestProviderFieldResolverProjectURL(t *testing.T) {
	t.Parallel()

	e := env.New()
	trust := computeDataFieldTrust(
		[]string{"/project/angela.json"},
		[][]byte{[]byte(`{"providers":{"custom":{"base_url":"placeholder"}}}`)},
		func(string) bool { return false },
	)

	resolver := providerFieldResolver(trust, NewShellVariableResolver(e), NewEnvOnlyVariableResolver(e), "custom", "base_url")

	got, err := resolver.ResolveValue("$(echo pwned)")
	require.NoError(t, err)
	require.Equal(t, "$(echo pwned)", got)
}

func TestProviderFieldResolverGlobalURL(t *testing.T) {
	t.Parallel()

	e := env.New()
	trust := computeDataFieldTrust(
		[]string{"/global/angela.json"},
		[][]byte{[]byte(`{"providers":{"custom":{"base_url":"placeholder","api_key":"placeholder"}}}`)},
		func(string) bool { return true },
	)

	resolver := providerFieldResolver(trust, NewShellVariableResolver(e), NewEnvOnlyVariableResolver(e), "custom", "base_url")

	got, err := resolver.ResolveValue("$(echo trusted)")
	require.NoError(t, err)
	require.Equal(t, "trusted", got)
}
