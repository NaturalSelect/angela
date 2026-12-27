package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/env"
	"github.com/NaturalSelect/angela/internal/oauth"
	mcpoauth "github.com/NaturalSelect/angela/internal/oauth/mcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"go.uber.org/mock/gomock"
	"golang.org/x/oauth2"
)

// shellResolverWithPath builds a shell resolver whose env carries PATH
// plus any caller-supplied overrides. Without PATH, $(cat), $(echo),
// etc. can't find their binaries in a test process where the shell env
// is otherwise empty.
func shellResolverWithPath(t *testing.T, overrides map[string]string) config.VariableResolver {
	t.Helper()
	m := map[string]string{"PATH": os.Getenv("PATH")}
	maps.Copy(m, overrides)
	return config.NewShellVariableResolver(env.NewFromMap(m))
}

func TestMCPSession_CancelOnClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server"}, nil)
	serverSession, err := server.Connect(context.Background(), serverTransport, nil)
	require.NoError(t, err)
	defer serverSession.Close()

	ctx, cancel := context.WithCancel(context.Background())

	client := mcp.NewClient(&mcp.Implementation{Name: "angela-test"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)

	sess := &ClientSession{ClientSession: clientSession, cancel: cancel}

	// Verify the context is not cancelled before close.
	require.NoError(t, ctx.Err())

	err = sess.Close()
	require.NoError(t, err)

	// After Close, the context must be cancelled.
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

// TestCreateTransport_URLResolution pins that m.URL goes through the
// same resolver seam as command, args, env, and headers. Covers both
// the HTTP and SSE branches, success and failure, so a regression in
// ResolvedURL wiring is caught at the transport layer rather than only
// at the config layer.
func TestCreateTransport_URLResolution(t *testing.T) {
	t.Parallel()

	shell := config.NewShellVariableResolver(env.NewFromMap(map[string]string{
		"MCP_HOST": "mcp.example.com",
	}))

	t.Run("http success expands $VAR", func(t *testing.T) {
		t.Parallel()
		m := config.MCPConfig{
			Type: config.MCPHttp,
			URL:  "https://$MCP_HOST/api",
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, shell)
		require.NoError(t, err)
		require.NotNil(t, tr)
		sct, ok := tr.(*mcp.StreamableClientTransport)
		require.True(t, ok, "expected StreamableClientTransport, got %T", tr)
		require.Equal(t, "https://mcp.example.com/api", sct.Endpoint)
	})

	t.Run("sse success expands $(cmd)", func(t *testing.T) {
		t.Parallel()
		m := config.MCPConfig{
			Type: config.MCPSSE,
			URL:  "https://$(echo mcp.example.com)/events",
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, shell)
		require.NoError(t, err)
		sse, ok := tr.(*mcp.SSEClientTransport)
		require.True(t, ok, "expected SSEClientTransport, got %T", tr)
		require.Equal(t, "https://mcp.example.com/events", sse.Endpoint)
	})

	t.Run("http failing $(cmd) surfaces error, no transport created", func(t *testing.T) {
		t.Parallel()
		// Under lenient nounset, unset $VAR expands to "" silently,
		// so the only way a URL resolution *errors* is a failing
		// $(cmd). Mirror the SSE subtest so both transports share
		// coverage for the url-resolve-failure path.
		m := config.MCPConfig{
			Type: config.MCPHttp,
			URL:  "https://$(false)/api",
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, shellResolverWithPath(t, nil))
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "url:")
		require.Contains(t, err.Error(), "$(false)")
	})

	t.Run("http unset var expands empty", func(t *testing.T) {
		t.Parallel()
		// Pinning test for the new lenient-nounset default: an
		// unset bare $VAR in the URL is *not* an error. It
		// expands to "" and, here, leaves a syntactically weird
		// but non-empty URL that the existing non-empty guard
		// still lets through. Guards against a future regression
		// that flips strict-by-default back on.
		m := config.MCPConfig{
			Type: config.MCPHttp,
			URL:  "https://$MCP_MISSING_HOST/api",
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, shell)
		require.NoError(t, err)
		sct, ok := tr.(*mcp.StreamableClientTransport)
		require.True(t, ok)
		require.Equal(t, "https:///api", sct.Endpoint)
	})

	t.Run("sse failing $(cmd) surfaces error, no transport created", func(t *testing.T) {
		t.Parallel()
		m := config.MCPConfig{
			Type: config.MCPSSE,
			URL:  "https://$(false)/events",
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, shell)
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "url:")
		require.Contains(t, err.Error(), "$(false)")
	})

	t.Run("http empty-after-resolve still fails the non-empty guard", func(t *testing.T) {
		t.Parallel()
		// ${MCP_EMPTY:-} resolves to the empty string (no error),
		// then the existing TrimSpace guard in createTransport must
		// reject it so we never spawn a transport against "".
		m := config.MCPConfig{
			Type: config.MCPHttp,
			URL:  "${MCP_EMPTY:-}",
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, shell)
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "non-empty 'url'")
	})

	t.Run("identity resolver round-trips template verbatim", func(t *testing.T) {
		t.Parallel()
		// No local expansion, no error on unset vars.
		tmpl := "https://$MCP_MISSING_HOST/api"
		m := config.MCPConfig{Type: config.MCPHttp, URL: tmpl}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, config.IdentityResolver())
		require.NoError(t, err)
		sct, ok := tr.(*mcp.StreamableClientTransport)
		require.True(t, ok)
		require.Equal(t, tmpl, sct.Endpoint)
	})
}

// TestCreateTransport_StdioResolution pins that command, args, and env
// for stdio MCPs go through the same resolver seam as the other
// transports. Covers both success (expansion produced the expected
// exec.Cmd) and failure (any one field erroring prevents transport
// creation).
func TestCreateTransport_StdioResolution(t *testing.T) {
	t.Parallel()

	t.Run("success expands command, args, and env", func(t *testing.T) {
		t.Parallel()
		r := shellResolverWithPath(t, map[string]string{
			"MY_TOKEN": "hunter2",
		})
		m := config.MCPConfig{
			Type:    config.MCPStdio,
			Command: "forgejo-mcp",
			Args:    []string{"--token", "$MY_TOKEN", "--host", "$(echo example.com)"},
			Env: map[string]string{
				"SECRET":    "$(echo shh)",
				"PLAIN":     "literal",
				"REFERENCE": "$MY_TOKEN",
			},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.NoError(t, err)
		require.NotNil(t, tr)

		ct, ok := tr.(*mcp.CommandTransport)
		require.True(t, ok, "expected CommandTransport, got %T", tr)

		// exec.Cmd.Args[0] is the command name; the rest are positional
		// args as passed.
		require.Equal(t, []string{"forgejo-mcp", "--token", "hunter2", "--host", "example.com"}, ct.Command.Args)

		// Env is os.Environ() + resolved entries (sorted). Check the
		// resolved entries are present with their expanded values.
		require.Contains(t, ct.Command.Env, "SECRET=shh")
		require.Contains(t, ct.Command.Env, "PLAIN=literal")
		require.Contains(t, ct.Command.Env, "REFERENCE=hunter2")
	})

	t.Run("env resolution failure surfaces error, no transport created", func(t *testing.T) {
		t.Parallel()
		r := shellResolverWithPath(t, nil)
		m := config.MCPConfig{
			Type:    config.MCPStdio,
			Command: "forgejo-mcp",
			Env:     map[string]string{"TOKEN": "$(false)"},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "env TOKEN")
	})

	t.Run("failing env command is a hard error", func(t *testing.T) {
		t.Parallel()
		// Under lenient nounset a bare $UNSET expands to ""
		// silently — see the pinning subtest below. The remaining
		// failure mode for env resolution is a $(cmd) that exits
		// non-zero, which must still error out and prevent exec so
		// we never hand a broken credential to the child process.
		r := shellResolverWithPath(t, nil)
		m := config.MCPConfig{
			Type:    config.MCPStdio,
			Command: "forgejo-mcp",
			Env:     map[string]string{"FORGEJO_ACCESS_TOKEN": "$(exit 5)"},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "env FORGEJO_ACCESS_TOKEN")
	})

	t.Run("unset env var expands empty", func(t *testing.T) {
		t.Parallel()
		// Pinning test for the lenient-nounset default: a bare
		// $UNSET in an env value expands to "" without error, and
		// the empty entry is kept on the resulting exec.Cmd (env
		// entries, unlike headers, are not dropped — see design
		// decision #18). Guards against a regression that flips
		// strict-by-default back on and silently breaks users
		// with configs like FORGEJO_ACCESS_TOKEN=$FORGEJO_TOKEN.
		r := shellResolverWithPath(t, nil)
		m := config.MCPConfig{
			Type:    config.MCPStdio,
			Command: "forgejo-mcp",
			Env:     map[string]string{"FORGEJO_ACCESS_TOKEN": "$FORGEJO_TOKEN_UNSET"},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.NoError(t, err)
		ct, ok := tr.(*mcp.CommandTransport)
		require.True(t, ok)
		require.Contains(t, ct.Command.Env, "FORGEJO_ACCESS_TOKEN=")
	})

	t.Run("args resolution failure surfaces error, no transport created", func(t *testing.T) {
		t.Parallel()
		r := shellResolverWithPath(t, nil)
		m := config.MCPConfig{
			Type:    config.MCPStdio,
			Command: "forgejo-mcp",
			Args:    []string{"--token", "$(false)"},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "arg 1")
	})

	t.Run("command resolution failure surfaces error, no transport created", func(t *testing.T) {
		t.Parallel()
		r := shellResolverWithPath(t, nil)
		m := config.MCPConfig{
			Type:    config.MCPStdio,
			Command: "$(false)",
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "invalid mcp command")
	})

	t.Run("identity resolver round-trips templates verbatim", func(t *testing.T) {
		t.Parallel()
		// No local expansion, no error on unset vars.
		m := config.MCPConfig{
			Type:    config.MCPStdio,
			Command: "forgejo-mcp",
			Args:    []string{"--token", "$MCP_MISSING"},
			Env:     map[string]string{"TOKEN": "$(vault read -f token)"},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, config.IdentityResolver())
		require.NoError(t, err)
		ct, ok := tr.(*mcp.CommandTransport)
		require.True(t, ok)
		require.Equal(t, []string{"forgejo-mcp", "--token", "$MCP_MISSING"}, ct.Command.Args)
		require.Contains(t, ct.Command.Env, "TOKEN=$(vault read -f token)")
	})
}

// TestCreateTransport_HeadersResolution pins that a single failing
// header aborts HTTP/SSE transport creation and that the successful
// resolver passes every expanded header through to the round tripper.
func TestCreateTransport_HeadersResolution(t *testing.T) {
	t.Parallel()

	t.Run("http headers success expands $(cmd)", func(t *testing.T) {
		t.Parallel()
		r := shellResolverWithPath(t, map[string]string{
			"GITHUB_TOKEN": "gh-secret",
		})
		m := config.MCPConfig{
			Type: config.MCPHttp,
			URL:  "https://mcp.example.com/api",
			Headers: map[string]string{
				"Authorization": "$(echo Bearer $GITHUB_TOKEN)",
				"X-Static":      "kept",
			},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.NoError(t, err)

		sct, ok := tr.(*mcp.StreamableClientTransport)
		require.True(t, ok)
		rt, ok := sct.HTTPClient.Transport.(*headerRoundTripper)
		require.True(t, ok, "expected headerRoundTripper, got %T", sct.HTTPClient.Transport)
		require.Equal(t, map[string]string{
			"Authorization": "Bearer gh-secret",
			"X-Static":      "kept",
		}, rt.headers)
	})

	t.Run("http failing header surfaces error, no transport", func(t *testing.T) {
		t.Parallel()
		r := shellResolverWithPath(t, nil)
		m := config.MCPConfig{
			Type:    config.MCPHttp,
			URL:     "https://mcp.example.com/api",
			Headers: map[string]string{"Authorization": "$(false)"},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "header Authorization")
	})

	t.Run("sse failing header surfaces error, no transport", func(t *testing.T) {
		t.Parallel()
		// Under lenient nounset a bare $MISSING expands to "",
		// which ResolvedHeaders drops — no error. The failing
		// $(cmd) path is the remaining way this can fail loudly;
		// cover it on the SSE branch to mirror the HTTP subtest.
		r := shellResolverWithPath(t, nil)
		m := config.MCPConfig{
			Type:    config.MCPSSE,
			URL:     "https://mcp.example.com/events",
			Headers: map[string]string{"Authorization": "$(false)"},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.Error(t, err)
		require.Nil(t, tr)
		require.Contains(t, err.Error(), "header Authorization")
	})

	t.Run("sse unset var header drops silently", func(t *testing.T) {
		t.Parallel()
		// Pinning test for empty-header drop + lenient nounset:
		// a header whose value resolves to "" (here because the
		// bare $VAR is unset) is omitted from the round tripper
		// rather than sent as "X-Header:". Guards against a
		// regression that either re-introduces strict-by-default
		// or stops dropping empty headers.
		r := shellResolverWithPath(t, nil)
		m := config.MCPConfig{
			Type:    config.MCPSSE,
			URL:     "https://mcp.example.com/events",
			Headers: map[string]string{"Authorization": "$MISSING_TOKEN"},
		}
		clients := NewClientSet()
		tr, _, err := clients.createTransport(t.Context(), nil, "test", m, r)
		require.NoError(t, err)
		sse, ok := tr.(*mcp.SSEClientTransport)
		require.True(t, ok)
		rt, ok := sse.HTTPClient.Transport.(*headerRoundTripper)
		require.True(t, ok)
		require.NotContains(t, rt.headers, "Authorization")
	})
}

// TestCreateSession_ResolutionFailureUpdatesState pins the user-visible
// half of the regression fix: when any of command/args/env/headers/url
// fails to resolve, createSession must publish StateError to the state
// map so angela_info and the TUI's MCP status card can render a real
// error instead of the MCP silently sitting in "starting" or being
// spawned with an empty credential.
func TestCreateSession_ResolutionFailureUpdatesState(t *testing.T) {
	r := shellResolverWithPath(t, nil)

	tests := []struct {
		name            string
		mcpName         string
		cfg             config.MCPConfig
		wantErrContains string
	}{
		{
			name:    "stdio env failure",
			mcpName: "test-stdio-env-fail",
			cfg: config.MCPConfig{
				Type:    config.MCPStdio,
				Command: "echo",
				Env:     map[string]string{"FORGEJO_ACCESS_TOKEN": "$(false)"},
			},
			wantErrContains: "env FORGEJO_ACCESS_TOKEN",
		},
		{
			// Args that reference an unset bare $VAR no longer
			// error out under lenient nounset; the only remaining
			// failure mode for arg resolution is a failing $(cmd).
			name:    "stdio args failure",
			mcpName: "test-stdio-args-fail",
			cfg: config.MCPConfig{
				Type:    config.MCPStdio,
				Command: "echo",
				Args:    []string{"--token", "$(false)"},
			},
			wantErrContains: "arg 1",
		},
		{
			// Likewise for URL: bare $UNSET expands to ""
			// silently, so we need a failing $(cmd) to exercise
			// the "url:" wrap from ResolvedURL.
			name:    "http url failure",
			mcpName: "test-http-url-fail",
			cfg: config.MCPConfig{
				Type: config.MCPHttp,
				URL:  "https://$(false)/api",
			},
			wantErrContains: "url:",
		},
		{
			// A URL whose shell expansion yields the empty
			// string (here via ${VAR:-}) is not a ResolvedURL
			// error, but the non-empty guard in createTransport
			// must still reject it so the state card renders an
			// error instead of spawning a transport against "".
			name:    "http empty-resolved url",
			mcpName: "test-http-url-empty",
			cfg: config.MCPConfig{
				Type: config.MCPHttp,
				URL:  "${MCP_URL_EMPTY:-}",
			},
			wantErrContains: "non-empty 'url'",
		},
		{
			name:    "http header failure",
			mcpName: "test-http-header-fail",
			cfg: config.MCPConfig{
				Type:    config.MCPHttp,
				URL:     "https://mcp.example.com/api",
				Headers: map[string]string{"Authorization": "$(false)"},
			},
			wantErrContains: "header Authorization",
		},
		{
			name:    "sse url failure",
			mcpName: "test-sse-url-fail",
			cfg: config.MCPConfig{
				Type: config.MCPSSE,
				URL:  "https://$(false)/events",
			},
			wantErrContains: "url:",
		},
		{
			// Bare $MISSING in a header resolves to "" silently
			// and is then dropped. The "header Authorization"
			// wrap only surfaces on a $(cmd) failure; that is
			// what this subtest now pins for the SSE path.
			name:    "sse header failure",
			mcpName: "test-sse-header-fail",
			cfg: config.MCPConfig{
				Type:    config.MCPSSE,
				URL:     "https://mcp.example.com/events",
				Headers: map[string]string{"Authorization": "$(false)"},
			},
			wantErrContains: "header Authorization",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clients := NewClientSet()

			sess, err := clients.createSession(t.Context(), nil, tc.mcpName, tc.cfg, clients.currentGen(tc.mcpName), r, false)
			require.Error(t, err)
			require.Nil(t, sess)
			require.Contains(t, err.Error(), tc.wantErrContains)

			info, ok := clients.GetState(tc.mcpName)
			require.True(t, ok, "state entry must be written for %q", tc.mcpName)
			require.Equal(t, StateError, info.State, "expected StateError, got %s", info.State)
			require.Error(t, info.Error, "state must carry the failure error")
			require.Contains(t, info.Error.Error(), tc.wantErrContains)
			require.Nil(t, info.Client, "no client session on failure")
		})
	}
}

func TestReconcile(t *testing.T) {
	t.Parallel()

	base := config.MCPConfig{
		Type: config.MCPHttp,
		URL:  "https://example.com/mcp",
	}
	changed := func() config.MCPConfig { m := base; m.URL = "https://other.com/mcp"; return m }()
	disabled := func() config.MCPConfig { m := base; m.Disabled = true; return m }()
	ptr := func(m config.MCPConfig) *config.MCPConfig { return &m }

	// server seeds the running state reconcile diffs against: a state, the
	// config the server last connected with (Config), and, for a server
	// mid-connect, the config that attempt is connecting with (PendingConfig).
	type server struct {
		state   State
		config  config.MCPConfig
		pending *config.MCPConfig
	}

	tests := []struct {
		name    string
		servers map[string]server
		current config.MCPs
		want    map[string]reinitAction
	}{
		{
			name:    "new server starts",
			current: config.MCPs{"a": base},
			want:    map[string]reinitAction{"a": reinitStart},
		},
		{
			name:    "removed server is cleaned up",
			servers: map[string]server{"gone": {state: StateConnected, config: base}},
			current: config.MCPs{},
			want:    map[string]reinitAction{"gone": reinitRemove},
		},
		{
			name:    "unchanged connected server is skipped",
			servers: map[string]server{"a": {state: StateConnected, config: base}},
			current: config.MCPs{"a": base},
			want:    map[string]reinitAction{},
		},
		{
			name:    "changed config restarts",
			servers: map[string]server{"a": {state: StateConnected, config: base}},
			current: config.MCPs{"a": changed},
			want:    map[string]reinitAction{"a": reinitStart},
		},
		{
			name:    "disabled server is disabled",
			servers: map[string]server{"a": {state: StateConnected, config: base}},
			current: config.MCPs{"a": disabled},
			want:    map[string]reinitAction{"a": reinitDisable},
		},
		{
			name:    "already disabled server is skipped",
			servers: map[string]server{"a": {state: StateDisabled}},
			current: config.MCPs{"a": disabled},
			want:    map[string]reinitAction{},
		},
		{
			// Regression: disabling clears the recorded config, so a server
			// left disabled with an unchanged config must restart on re-enable
			// rather than being skipped as "already initialized".
			name:    "re-enabled server restarts despite unchanged config",
			servers: map[string]server{"a": {state: StateDisabled}},
			current: config.MCPs{"a": base},
			want:    map[string]reinitAction{"a": reinitStart},
		},
		{
			name:    "errored server restarts",
			servers: map[string]server{"a": {state: StateError, config: base}},
			current: config.MCPs{"a": base},
			want:    map[string]reinitAction{"a": reinitStart},
		},
		{
			name:    "starting server connecting with current config is left alone",
			servers: map[string]server{"a": {state: StateStarting, pending: ptr(base)}},
			current: config.MCPs{"a": base},
			want:    map[string]reinitAction{},
		},
		{
			// Regression: a config change that lands while a server is still
			// connecting must restart it, otherwise the in-flight attempt
			// connects with the old config and the change is silently lost.
			name:    "starting server with changed config restarts",
			servers: map[string]server{"a": {state: StateStarting, pending: ptr(base)}},
			current: config.MCPs{"a": changed},
			want:    map[string]reinitAction{"a": reinitStart},
		},
		{
			name: "mixed scenario",
			servers: map[string]server{
				"keep":    {state: StateConnected, config: base},
				"remove":  {state: StateConnected, config: base},
				"restart": {state: StateConnected, config: base},
			},
			current: config.MCPs{
				"keep":    base,
				"restart": changed,
				"new":     base,
			},
			want: map[string]reinitAction{
				"remove":  reinitRemove,
				"restart": reinitStart,
				"new":     reinitStart,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			running := make(map[string]ClientInfo, len(tc.servers))
			for name, s := range tc.servers {
				running[name] = ClientInfo{
					Name:          name,
					State:         s.state,
					Config:        s.config,
					PendingConfig: s.pending,
				}
			}
			cfg := config.NewTestStore(&config.Config{MCP: tc.current})
			got := reconcile(cfg, tc.current, running)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestMCPConfigEqual(t *testing.T) {
	t.Parallel()

	base := config.MCPConfig{
		Type:    config.MCPHttp,
		URL:     "https://example.com/mcp",
		Headers: map[string]string{"Authorization": "Bearer tok"},
		Timeout: 30,
	}

	tests := []struct {
		name string
		a, b config.MCPConfig
		want bool
	}{
		{"identical", base, base, true},
		{"different URL", base, func() config.MCPConfig { m := base; m.URL = "https://other.com/mcp"; return m }(), false},
		{"different headers", base, func() config.MCPConfig {
			m := base
			m.Headers = map[string]string{"Authorization": "Bearer other"}
			return m
		}(), false},
		{"different timeout", base, func() config.MCPConfig { m := base; m.Timeout = 60; return m }(), false},
		{"different type", base, func() config.MCPConfig { m := base; m.Type = config.MCPStdio; return m }(), false},
		{"disabled vs enabled", base, func() config.MCPConfig { m := base; m.Disabled = true; return m }(), false},
		{"oauth flag", base, func() config.MCPConfig { m := base; m.OAuth = true; return m }(), false},
		{"container image", base, func() config.MCPConfig { m := base; m.Image = "mcp/time"; return m }(), false},
		{"container volumes", base, func() config.MCPConfig { m := base; m.Volumes = []string{"./data:/data:ro"}; return m }(), false},
		{"container compose file", base, func() config.MCPConfig { m := base; m.Compose = "./compose.yaml"; return m }(), false},
		{"container compose service", base, func() config.MCPConfig { m := base; m.Service = "mcp"; return m }(), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, ConfigEqual(tc.a, tc.b))
		})
	}
}

// NOTE: Every MCP configuration field must participate in restart decisions.
func TestMCPConfigEqualExhaustive(t *testing.T) {
	t.Parallel()

	typ := reflect.TypeOf(config.MCPConfig{})
	for i := range typ.NumField() {
		name := typ.Field(i).Name
		// Build two configs that differ only in this field and assert the
		// difference is detected.
		a := config.MCPConfig{}
		b := config.MCPConfig{}
		setDistinct(typ.Field(i).Type, reflect.ValueOf(&a).Elem().Field(i))
		require.False(t, ConfigEqual(a, b),
			"ConfigEqual ignores field %q", name)
	}
}

// setDistinct assigns a non-zero value of the given type so two structs
// differ in exactly one field.
func setDistinct(typ reflect.Type, field reflect.Value) {
	switch typ.Kind() {
	case reflect.String:
		field.SetString("x")
	case reflect.Bool:
		field.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		field.SetInt(1)
	case reflect.Slice:
		field.Set(reflect.MakeSlice(typ, 1, 1))
	case reflect.Map:
		m := reflect.MakeMap(typ)
		m.SetMapIndex(reflect.Zero(typ.Key()), reflect.Zero(typ.Elem()))
		field.Set(m)
	case reflect.Pointer:
		field.Set(reflect.New(typ.Elem()))
	default:
		panic("setDistinct: unhandled kind " + typ.Kind().String())
	}
}

// TestFailIfCurrent pins that only the attempt that still owns a server may
// record its failure. A stale attempt writing StateError would recreate the
// state entry of a server that removeServer already deleted.
func TestFailIfCurrent(t *testing.T) {
	t.Parallel()

	t.Run("current attempt records the error", func(t *testing.T) {
		t.Parallel()

		clients := NewClientSet()
		const name = "test-fail-if-current-live"
		clients.gens.Set(name, 4)

		clients.failIfCurrent(name, 4, errors.New("boom"))

		info, ok := clients.states.Get(name)
		require.True(t, ok)
		require.Equal(t, StateError, info.State)
	})

	t.Run("stale attempt leaves a removed server removed", func(t *testing.T) {
		t.Parallel()

		clients := NewClientSet()
		const name = "test-fail-if-current-stale"
		clients.gens.Set(name, 4)
		clients.removeServer(name)

		clients.failIfCurrent(name, 4, errors.New("boom"))

		_, ok := clients.states.Get(name)
		require.False(t, ok, "a stale failure must not resurrect the removed server")
	})
}

// awaitSignal fails the test instead of hanging it when a goroutine the test
// is choreographing never reaches its checkpoint.
func awaitSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the in-flight call to reach its checkpoint")
	}
}

func awaitResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for MCP operation")
		return nil
	}
}

// stubNewSession replaces the session constructor for this client set.
func (clients *ClientSet) stubNewSession(t *testing.T, fn func() (*ClientSession, error)) {
	t.Helper()
	clients.newSession = func(context.Context, *config.ConfigStore, string, config.MCPConfig, uint64, config.VariableResolver, bool) (*ClientSession, error) {
		return fn()
	}
}

// requireNothingRegistered asserts that no trace of the server is left in any
// shared registry, which is what a removed server must look like.
func (clients *ClientSet) requireNothingRegistered(t *testing.T, name string) {
	t.Helper()
	_, ok := clients.allTools.Get(name)
	require.False(t, ok, "tools of a removed server must not be registered")
	_, ok = clients.allPrompts.Get(name)
	require.False(t, ok, "prompts of a removed server must not be registered")
	_, ok = clients.allResources.Get(name)
	require.False(t, ok, "resources of a removed server must not be registered")
	_, ok = clients.sessions.Get(name)
	require.False(t, ok, "a removed server must have no session")
	_, ok = clients.states.Get(name)
	require.False(t, ok, "a removed server must have no state entry")
}

// TestInitClient_SupersededMidConnectSkipsOAuthRecovery pins that an attempt
// superseded mid-connect does not run the OAuth recovery path. That path
// writes StateNeedsAuth and clears the saved token, which for a removed
// server would conjure a phantom entry and for a restarted one would wipe
// the token the newer attempt is relying on.
func TestInitClient_SupersededMidConnectSkipsOAuthRecovery(t *testing.T) {
	clients := NewClientSet()
	const name = "test-init-client-stale-oauth"
	clients.cleanupServer(t, name)

	m := config.MCPConfig{
		Type:  config.MCPHttp,
		URL:   "https://example.com/mcp",
		OAuth: true,
	}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})

	clients.stubNewSession(t, func() (*ClientSession, error) {
		clients.removeServer(name)
		return nil, &oauth2.RetrieveError{ErrorCode: "invalid_grant"}
	})

	err := clients.initClient(t.Context(), cfg, name, m, clients.currentGen(name), cfg.Resolver())
	require.Error(t, err, "a stale attempt reports its failure instead of swallowing it")
	require.True(t, isOAuthInitErr(err), "the failure must look like an OAuth error for this test to mean anything: %v", err)

	_, ok := clients.states.Get(name)
	require.False(t, ok, "a stale attempt must not write state for a removed server")
}

// TestInitClient_StaleOnEntryLeavesNoState covers the window between a
// goroutine being launched and it starting to run: a removal landing there
// must not be undone by the attempt's opening StateStarting write, which
// nothing would ever clear.
func TestInitClient_StaleOnEntryLeavesNoState(t *testing.T) {
	clients := NewClientSet()
	const name = "test-init-client-stale-entry"
	clients.cleanupServer(t, name)

	m := config.MCPConfig{Type: config.MCPStdio}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})

	launchedGen := clients.currentGen(name)
	clients.removeServer(name)

	clients.stubNewSession(t, func() (*ClientSession, error) {
		t.Error("a stale attempt must not build a session")
		return nil, errors.New("unexpected")
	})

	err := clients.initClient(t.Context(), cfg, name, m, launchedGen, cfg.Resolver())
	require.ErrorIs(t, err, context.Canceled)
	clients.requireNothingRegistered(t, name)
}

func TestBeginAttempt_RechecksSnapshotAfterReconcile(t *testing.T) {
	t.Parallel()
	const name = config.DockerMCPName
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	old := config.MCPConfig{Type: config.MCPHttp, URL: "https://old.example", OAuth: true}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: old}})
	ctx := t.Context()

	// NOTE: Removal can finish without seeing a state or bumping gen.
	snapshot := cfg.Config().MCP[name]
	cfg.RemoveDockerMCPInMemory()
	clients.Reinitialize(ctx, cfg)
	_, _, err := clients.beginAttempt(ctx, cfg, name, snapshot, nil)
	require.ErrorIs(t, err, context.Canceled)
	clients.requireNothingRegistered(t, name)
	require.Zero(t, clients.currentGen(name))

	current := config.MCPConfig{Type: config.MCPStdio, Command: "new"}
	cfg.AddRuntimeMCP(config.MCPs{name: current})
	winner, winnerCtx := liveSession(t, "new_tool")
	clients.stubNewSession(t, func() (*ClientSession, error) { return winner, nil })
	require.NoError(t, clients.InitializeSingle(ctx, name, cfg))
	gen := clients.currentGen(name)
	clients.stubNewSession(t, func() (*ClientSession, error) {
		t.Error("a stale dispatch must not create a session")
		return nil, errors.New("unexpected connect")
	})
	var wg sync.WaitGroup
	clients.goInitClient(ctx, cfg, name, snapshot, gen, &wg)
	wg.Wait()
	clients.stopServer(name, cfg, reinitDisable)
	clients.stopServer(name, cfg, reinitRemove)
	require.Equal(t, gen, clients.currentGen(name))
	require.NoError(t, winnerCtx.Err())
	info, _ := clients.GetState(name)
	require.Equal(t, current, info.Config)
	require.Same(t, winner, info.Client)
}

func TestStaleReconciliationCannotSupersedeSignIn(t *testing.T) {
	t.Parallel()
	for _, initial := range []string{"needs auth", "new", "removed"} {
		t.Run(initial, func(t *testing.T) {
			t.Parallel()
			const name = "login"
			clients := NewClientSet()
			clients.cleanupServer(t, name)
			m := config.MCPConfig{Type: config.MCPHttp, URL: "http://127.0.0.1/mcp", OAuth: true}
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})
			ctx := t.Context()
			switch initial {
			case "needs auth":
				clients.stubNewSession(t, func() (*ClientSession, error) { return nil, mcpoauth.ErrInteractiveAuthRequired })
				require.NoError(t, clients.InitializeSingle(ctx, name, cfg))
				info, _ := clients.GetState(name)
				require.Equal(t, StateNeedsAuth, info.State)
			case "removed":
				clients.removeServer(name)
			}

			// NOTE: Sign-in starts after the decision, before
			// admission, with no change to the raw config.
			current, running, gens := clients.reconcileSnapshot(cfg)
			require.Equal(t, clients.currentGen(name), gens[name])
			require.Equal(t, reinitStart, reconcile(cfg, current, running)[name])
			finish, cancel, err := clients.BeginAuth(cfg, name)
			require.NoError(t, err)
			defer cancel()
			login := clients.attemptDone(name)
			require.NotNil(t, login)
			gen := clients.currentGen(name)
			clients.stubNewSession(t, func() (*ClientSession, error) {
				t.Error("stale dispatch started a new connection")
				return nil, errors.New("unexpected connect")
			})
			var wg sync.WaitGroup
			clients.goInitClient(ctx, cfg, name, current[name], gens[name], &wg)
			wg.Wait()
			require.Equal(t, gen, clients.currentGen(name))
			require.Equal(t, login, clients.attemptDone(name))

			attached := clients.Attach(ctx, cfg, []string{name})
			winner, _ := liveSession(t, "authenticated")
			clients.stubNewSession(t, func() (*ClientSession, error) { return winner, nil })
			require.NoError(t, finish(ctx))
			awaitSignal(t, attached)
			info, _ := clients.GetState(name)
			require.Same(t, winner, info.Client)
		})
	}
}

func TestInitialize_CancelsPendingList(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ action, method string }{
		{"disable", "tools/list"},
		{"remove", "prompts/list"},
		{"replace", "tools/list"},
		{"reconfigure", "prompts/list"},
		{"close", "prompts/list"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			t.Parallel()
			const name = config.DockerMCPName
			clients := NewClientSet()
			clients.cleanupServer(t, name)
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: {Type: config.MCPStdio}}})
			listing, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			pending := liveSessionIntercept(t, "old", "prompt", "res://old", func(ctx context.Context, method string) error {
				if method == tc.method {
					close(listing)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return nil
			})
			closed := make(chan struct{})
			cancel := pending.cancel
			pending.cancel = func() { cancel(); close(closed) }
			clients.stubNewSession(t, func() (*ClientSession, error) { return pending, nil })
			ctx := t.Context()
			go clients.Initialize(ctx, cfg)
			awaitSignal(t, listing)
			done := clients.attemptDone(name)
			require.NotNil(t, done)

			switch tc.action {
			case "disable":
				require.NoError(t, clients.DisableSingle(cfg, name))
			case "remove":
				cfg.RemoveDockerMCPInMemory()
				clients.Reinitialize(ctx, cfg)
			case "replace", "reconfigure":
				winner, _ := liveSession(t, "winner")
				clients.stubNewSession(t, func() (*ClientSession, error) { return winner, nil })
				if tc.action == "replace" {
					require.NoError(t, clients.InitializeSingle(ctx, name, cfg))
				} else {
					cfg.RemoveDockerMCPInMemory()
					cfg.AddRuntimeMCP(config.MCPs{name: {Type: config.MCPStdio, Command: "new"}})
					clients.Reinitialize(ctx, cfg)
					if replacement := clients.attemptDone(name); replacement != nil {
						awaitSignal(t, replacement)
					}
				}
			case "close":
				require.NoError(t, clients.Close(ctx))
				require.ErrorIs(t, clients.InitializeSingle(ctx, name, cfg), context.Canceled)
			}

			// NOTE: The test releases the server only after startup settles.
			awaitSignal(t, closed)
			awaitSignal(t, done)
			waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			require.NoError(t, clients.WaitForInit(waitCtx))
			require.Nil(t, clients.attemptDone(name))
			switch tc.action {
			case "disable":
				info, ok := clients.GetState(name)
				require.True(t, ok)
				require.Equal(t, StateDisabled, info.State)
			case "replace", "reconfigure":
				require.Equal(t, "winner", clients.allTools.Copy()[name][0].Name)
			default:
				clients.requireNothingRegistered(t, name)
			}
		})
	}
}

func TestBeginAuth_SupersededAttemptCannotSettleSuccessor(t *testing.T) {
	t.Parallel()
	const name = "login"
	clients := NewClientSet()
	m := config.MCPConfig{Type: config.MCPHttp, URL: "https://example.test", OAuth: true}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})
	started := make(chan struct{})
	clients.newSession = func(ctx context.Context, _ *config.ConfigStore, _ string, _ config.MCPConfig, _ uint64, _ config.VariableResolver, _ bool) (*ClientSession, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	first := make(chan error, 1)
	go func() { first <- clients.AuthenticateMCP(t.Context(), cfg, name) }()
	awaitSignal(t, started)
	finish, cancel, err := clients.BeginAuth(cfg, name)
	require.NoError(t, err)
	defer cancel()
	second := clients.attemptDone(name)
	require.NotNil(t, second)
	require.ErrorIs(t, awaitResult(t, first), context.Canceled)
	require.Equal(t, second, clients.attemptDone(name))
	require.NoError(t, clients.DisableSingle(cfg, name))
	require.ErrorIs(t, finish(t.Context()), context.Canceled)
	awaitSignal(t, second)
	info, _ := clients.GetState(name)
	require.Equal(t, StateDisabled, info.State)
}

func TestInitializeSingle_SupersedesPendingConnection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		label string
		renew bool
		fail  bool
	}{
		{"late failure", false, true},
		{"late success", false, false},
		{"late renewal failure", true, true},
		{"late renewal success", true, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			const name = "overlap"
			clients := NewClientSet()
			clients.cleanupServer(t, name)
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: {Type: config.MCPStdio}}})
			listing, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			// NOTE: Delay completed replies so both late success and failure
			// reach the generation checks despite cancellation.
			older := liveSessionIntercept(t, "old_tool", "old_prompt", "res://old", nil, func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
					result, err := next(ctx, method, req)
					if method == "prompts/list" {
						close(listing)
						<-release
						if tc.fail {
							return nil, errors.New("old prompts failed")
						}
					}
					return result, err
				}
			})
			var closed atomic.Int32
			cancel := older.cancel
			older.cancel = func() { closed.Add(1); cancel() }
			winner := liveSessionWithCapabilities(t, "new_tool", "new_prompt", "res://new")
			var calls atomic.Int32
			clients.stubNewSession(t, func() (*ClientSession, error) {
				if calls.Add(1) == 1 {
					return older, nil
				}
				return winner, nil
			})
			ctx := t.Context()
			first := make(chan error, 1)
			if tc.renew {
				dead, _ := liveSession(t, "dead")
				require.NoError(t, dead.Close())
				clients.sessions.Set(name, dead)
				go func() {
					_, err := clients.getOrRenewClient(ctx, cfg, name)
					first <- err
				}()
			} else {
				go func() { first <- clients.InitializeSingle(ctx, name, cfg) }()
			}
			awaitSignal(t, listing)

			// NOTE: The newer attempt must finish before the first can return.
			second := make(chan error, 1)
			go func() { second <- clients.InitializeSingle(ctx, name, cfg) }()
			require.NoError(t, awaitResult(t, second))
			_, err := clients.ListResources(ctx, cfg, name)
			require.NoError(t, err)
			unblock()
			err = awaitResult(t, first)
			if tc.fail {
				require.ErrorContains(t, err, "old prompts failed")
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.EqualValues(t, 1, closed.Load())
			require.EqualValues(t, 2, calls.Load())
			info, ok := clients.GetState(name)
			require.True(t, ok)
			require.Equal(t, StateConnected, info.State)
			require.NoError(t, info.Error)
			require.Same(t, winner, info.Client)
			require.Same(t, winner, clients.sessions.Copy()[name])
			require.Equal(t, Counts{Tools: 1, Prompts: 1, Resources: 1}, info.Counts)
			require.Equal(t, "new_tool", clients.allTools.Copy()[name][0].Name)
			require.Equal(t, "new_prompt", clients.allPrompts.Copy()[name][0].Name)
			require.Equal(t, "res://new", clients.allResources.Copy()[name][0].URI)
			require.NoError(t, winner.Ping(ctx, nil))
		})
	}
}

func TestInitializeSingle_ClosesDisplacedSessionOutsideCommit(t *testing.T) {
	t.Parallel()
	const name = "replace"
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: {Type: config.MCPStdio}}})
	old, oldCtx := liveSession(t, "old")
	winner, winnerCtx := liveSession(t, "new")
	var established context.Context
	clients.newSession = func(ctx context.Context, _ *config.ConfigStore, _ string, _ config.MCPConfig, _ uint64, _ config.VariableResolver, _ bool) (*ClientSession, error) {
		established = ctx
		return old, nil
	}
	require.NoError(t, clients.InitializeSingle(t.Context(), name, cfg))
	clients.allResources.Set(name, []*Resource{{URI: "res://old"}})
	clients.stubNewSession(t, func() (*ClientSession, error) {
		require.NoError(t, established.Err(), "settlement and supersession must not kill the published session")
		require.Same(t, old, clients.sessions.Copy()[name])
		usable, err := clients.getOrRenewClient(t.Context(), cfg, name)
		require.NoError(t, err)
		require.Same(t, old, usable, "the same config may keep serving until the swap")
		return winner, nil
	})
	cancel := old.cancel
	old.cancel = func() {
		cancel()
		mu := clients.commitLock(name)
		require.True(t, mu.TryLock(), "Close must run outside the commit lock")
		defer mu.Unlock()
		info, _ := clients.GetState(name)
		require.Same(t, winner, info.Client, "the replacement must be published before Close")
	}
	require.NoError(t, clients.InitializeSingle(t.Context(), name, cfg))
	require.ErrorIs(t, oldCtx.Err(), context.Canceled)
	require.ErrorIs(t, established.Err(), context.Canceled)
	require.NoError(t, winnerCtx.Err())
	require.Empty(t, clients.allResources.Copy())
	require.NoError(t, winner.Ping(t.Context(), nil))
}

func TestReinitialize_DetachesChangedConfigBeforeReplacement(t *testing.T) {
	t.Parallel()
	const name = "reconfigure"
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	m := config.MCPConfig{Type: config.MCPStdio, Command: "server"}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})
	pinged, resume := make(chan struct{}), make(chan struct{})
	resumePing := sync.OnceFunc(func() { close(resume) })
	defer resumePing()
	var delayPing bool
	old := liveSessionIntercept(t, "write", "prompt", "res://old", nil, func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if method == "ping" && delayPing && err == nil {
				close(pinged)
				<-resume
			}
			return result, err
		}
	})
	clients.stubNewSession(t, func() (*ClientSession, error) { return old, nil })
	ctx := t.Context()
	require.NoError(t, clients.InitializeSingle(ctx, name, cfg))
	_, err := clients.ListResources(ctx, cfg, name)
	require.NoError(t, err)
	info, _ := clients.GetState(name)
	require.Equal(t, Counts{Tools: 1, Prompts: 1, Resources: 1}, info.Counts)

	cancel := old.cancel
	closed := make(chan struct{})
	old.cancel = func() {
		cancel()
		mu := clients.commitLock(name)
		if mu.TryLock() {
			mu.Unlock()
		} else {
			t.Error("Close must run outside the commit lock")
		}
		close(closed)
	}
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	replacement := liveSessionWithCapabilities(t, "write", "new_prompt", "res://new")
	clients.stubNewSession(t, func() (*ClientSession, error) {
		close(started)
		<-release
		return replacement, nil
	})

	// NOTE: Even a caller with the old config must notice detachment.
	delayPing = true
	ping := make(chan error, 1)
	go func() {
		_, err := clients.getOrRenewClient(ctx, cfg, name)
		ping <- err
	}()
	awaitSignal(t, pinged)
	m.DisabledTools = []string{"write"}
	updated := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})
	go clients.Reinitialize(ctx, updated)
	awaitSignal(t, started)
	done := clients.attemptDone(name)
	require.NotNil(t, done)
	info, _ = clients.GetState(name)
	require.Equal(t, StateStarting, info.State)
	require.Equal(t, &m, info.PendingConfig)
	require.Empty(t, clients.allTools.Copy())
	require.Empty(t, clients.allPrompts.Copy())
	require.Empty(t, clients.allResources.Copy())
	require.Empty(t, clients.sessions.Copy())
	resumePing()
	require.ErrorIs(t, awaitResult(t, ping), context.Canceled)
	_, err = clients.RunTool(ctx, updated, name, "write", `{}`)
	require.Error(t, err)
	awaitSignal(t, closed)

	unblock()
	awaitSignal(t, done)
	info, _ = clients.GetState(name)
	require.Same(t, replacement, info.Client)
	require.Empty(t, clients.allTools.Copy())
	require.Equal(t, "new_prompt", clients.allPrompts.Copy()[name][0].Name)
}

// TestConnectAndRegister_RemovedWhileListing holds the server inside its
// tools/list reply while the server is removed. The reply must not land in
// the registries afterwards: nothing would ever clear it, and the model
// would be offered tools of a server that no longer exists.
func TestConnectAndRegister_RemovedWhileListing(t *testing.T) {
	tests := []struct {
		name         string
		removeDuring bool
	}{
		{"removed while listing registers nothing", true},
		{"untouched server registers its tools", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clients := NewClientSet()
			const name = "test-connect-removed-listing"
			clients.cleanupServer(t, name)

			listing, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			sess := liveSessionIntercept(t, "send_message", "a_prompt", "res://thing",
				func(ctx context.Context, method string) error {
					if method != "tools/list" {
						return nil
					}
					once.Do(func() { close(listing) })
					select {
					case <-release:
					case <-ctx.Done():
					}
					return nil
				})
			clients.stubNewSession(t, func() (*ClientSession, error) { return sess, nil })

			m := config.MCPConfig{Type: config.MCPStdio}
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})

			gen := clients.currentGen(name)
			done := make(chan error, 1)
			go func() {
				_, err := clients.connectAndRegister(t.Context(), cfg, name, m, gen, cfg.Resolver(), false)
				done <- err
			}()

			awaitSignal(t, listing)
			if tc.removeDuring {
				clients.removeServer(name)
			}
			close(release)
			err := <-done

			if !tc.removeDuring {
				require.NoError(t, err)
				tools, ok := clients.allTools.Get(name)
				require.True(t, ok)
				require.Len(t, tools, 1)
				return
			}
			require.ErrorIs(t, err, context.Canceled)
			clients.requireNothingRegistered(t, name)
		})
	}
}

// TestConnectAndRegister_ListTimeoutAppliesToEditorServersOnly holds
// tools/list past the server's timeout. A config-file server documents that
// timeout as a connection timeout, so it must still connect; only a server an
// editor passed is cut off.
func TestConnectAndRegister_ListTimeoutAppliesToEditorServersOnly(t *testing.T) {
	tests := []struct {
		name    string
		runtime bool
	}{
		{"config file server waits for a slow list", false},
		{"editor server is cut off", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clients := NewClientSet()
			const name = "test-connect-list-timeout"
			clients.cleanupServer(t, name)

			m := config.MCPConfig{Type: config.MCPStdio, Timeout: 1}
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{}})
			if tc.runtime {
				cfg.AddRuntimeMCP(map[string]config.MCPConfig{name: m})
			} else {
				cfg = config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})
			}

			listing, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			sess := liveSessionIntercept(t, "send_message", "a_prompt", "res://thing",
				func(ctx context.Context, method string) error {
					if method != "tools/list" {
						return nil
					}
					once.Do(func() { close(listing) })
					select {
					case <-release:
					case <-ctx.Done():
					}
					return nil
				})
			clients.stubNewSession(t, func() (*ClientSession, error) { return sess, nil })

			done := make(chan error, 1)
			go func() {
				_, err := clients.connectAndRegister(t.Context(), cfg, name, m, clients.currentGen(name), cfg.Resolver(), false)
				done <- err
			}()

			awaitSignal(t, listing)
			time.Sleep(1500 * time.Millisecond)
			close(release)
			err := <-done

			if tc.runtime {
				require.ErrorContains(t, err, "listing tools timed out")
				return
			}
			require.NoError(t, err)
			tools, ok := clients.allTools.Get(name)
			require.True(t, ok)
			require.Len(t, tools, 1)
		})
	}
}

// TestGetOrRenewClient_RemovedWhileListing is the renewal-side counterpart:
// the rebuilt session lists tools, prompts, and resources while the server is
// removed, and none of those replies may reach the registries.
func TestGetOrRenewClient_RemovedWhileListing(t *testing.T) {
	clients := NewClientSet()
	const name = "test-renew-removed-listing"
	clients.cleanupServer(t, name)

	m := config.MCPConfig{Type: config.MCPStdio}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})

	dead, _ := liveSession(t, "send_message")
	require.NoError(t, dead.Close())
	clients.sessions.Set(name, dead)
	clients.updateState(name, StateConnected, nil, dead, Counts{})

	listing, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	replacement := liveSessionIntercept(t, "send_message", "a_prompt", "res://thing",
		func(ctx context.Context, method string) error {
			if method != "tools/list" {
				return nil
			}
			once.Do(func() { close(listing) })
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		})
	clients.stubNewSession(t, func() (*ClientSession, error) { return replacement, nil })

	done := make(chan error, 1)
	go func() {
		_, err := clients.getOrRenewClient(t.Context(), cfg, name)
		done <- err
	}()

	defer close(release)
	awaitSignal(t, listing)
	clients.removeServer(name)

	require.ErrorIs(t, awaitResult(t, done), context.Canceled)
	clients.requireNothingRegistered(t, name)
}

func TestRunTool_StdioRenewalOutlivesTurn(t *testing.T) {
	const helper = "ANGELA_TEST_MCP_STDIO_RENEWAL"
	if os.Getenv(helper) == "1" {
		server := mcp.NewServer(&mcp.Implementation{Name: "stdio"}, nil)
		mcp.AddTool(server, &mcp.Tool{Name: "read"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
		require.NoError(t, server.Run(t.Context(), &mcp.StdioTransport{}))
		return
	}
	t.Parallel()
	const name = "renew"
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	bin, err := os.Executable()
	require.NoError(t, err)
	m := config.MCPConfig{
		Type:    config.MCPStdio,
		Command: bin,
		Args:    []string{"-test.run=^TestRunTool_StdioRenewalOutlivesTurn$"},
		Env:     map[string]string{helper: "1"},
	}
	cfg := config.NewTestStore(&config.Config{})
	cfg.AddRuntimeMCP(config.MCPs{name: m})
	dead, _ := liveSession(t, "read")
	require.NoError(t, dead.Close())
	clients.sessions.Set(name, dead)
	clients.updateState(name, StateConnected, nil, dead, Counts{}, withConfig(m))

	// NOTE: Check the parent context to avoid racing OS signal delivery.
	var lifetime context.Context
	clients.newSession = func(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, resolver config.VariableResolver, channels bool) (*ClientSession, error) {
		lifetime = ctx
		return clients.createSession(ctx, cfg, name, m, gen, resolver, channels)
	}
	turn, cancel := context.WithCancel(t.Context())
	defer cancel()
	result, err := clients.RunTool(turn, cfg, name, "read", `{}`)
	require.NoError(t, err)
	require.Equal(t, "ok", result.Content)
	cancel()
	require.NoError(t, lifetime.Err())
	info, _ := clients.GetState(name)
	require.NoError(t, pingSession(t.Context(), info.Client, 5*time.Second))
	require.NoError(t, clients.DisableSingle(cfg, name))
	require.ErrorIs(t, lifetime.Err(), context.Canceled)
}

func TestGetOrRenewClient_CanceledBeforeRenewalCommit(t *testing.T) {
	t.Parallel()
	const name = "renew"
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	m := config.MCPConfig{Type: config.MCPStdio}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})
	dead, _ := liveSession(t, "read")
	require.NoError(t, dead.Close())
	clients.sessions.Set(name, dead)
	clients.updateState(name, StateConnected, nil, dead, Counts{}, withConfig(m))
	turn, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lifetime context.Context
	pending := liveSessionIntercept(t, "read", "prompt", "res://test", nil, func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if method == "resources/list" && err == nil {
				cancel()
				awaitSignal(t, lifetime.Done())
			}
			return result, err
		}
	})
	clients.newSession = func(ctx context.Context, _ *config.ConfigStore, _ string, _ config.MCPConfig, _ uint64, _ config.VariableResolver, _ bool) (*ClientSession, error) {
		lifetime = ctx
		return pending, nil
	}
	_, err := clients.getOrRenewClient(turn, cfg, name)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, clients.sessions.Copy())
	require.Empty(t, clients.allTools.Copy())
}

func TestGetOrRenewClient_CanceledPingKeepsSession(t *testing.T) {
	t.Parallel()
	for _, target := range []int32{1, 2} {
		t.Run(fmt.Sprintf("ping_%d", target), func(t *testing.T) {
			t.Parallel()
			const name = "healthy"
			clients := NewClientSet()
			clients.cleanupServer(t, name)
			m := config.MCPConfig{Type: config.MCPStdio}
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var pings atomic.Int32
			sess := liveSessionIntercept(t, "tool", "prompt", "res://test", func(ctx context.Context, method string) error {
				if method != "ping" {
					return nil
				}
				n := pings.Add(1)
				if n < target {
					return errors.New("transient ping error")
				}
				if n == target {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
					}
					return errors.New("ping interrupted")
				}
				return nil
			})
			clients.sessions.Set(name, sess)
			clients.allTools.Set(name, []*Tool{{Name: "tool"}})
			clients.updateState(name, StateConnected, nil, sess, Counts{Tools: 1}, withConfig(m))
			clients.stubNewSession(t, func() (*ClientSession, error) {
				t.Error("a canceled request must not renew a shared session")
				return nil, errors.New("unexpected renewal")
			})
			if target == 1 {
				// NOTE: Cancellation must not wait for a competing renewal.
				mu := clients.renewLock(name)
				mu.Lock()
				defer mu.Unlock()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := clients.getOrRenewClient(ctx, cfg, name)
				done <- err
			}()
			awaitSignal(t, entered)
			cancel()
			unblock()
			require.ErrorIs(t, awaitResult(t, done), context.Canceled)
			require.Equal(t, target, pings.Load())
			require.Zero(t, clients.currentGen(name))
			info, _ := clients.GetState(name)
			require.Equal(t, StateConnected, info.State)
			require.Same(t, sess, clients.sessions.Copy()[name])
			require.Len(t, clients.allTools.Copy()[name], 1)
			require.NoError(t, sess.Ping(t.Context(), nil))
		})
	}
}

func TestGetOrRenewClient_RejectsCompletedPingAfterConfigChange(t *testing.T) {
	t.Parallel()
	for _, target := range []int{1, 2} {
		t.Run(fmt.Sprintf("ping_%d", target), func(t *testing.T) {
			t.Parallel()
			const name = "changed"
			clients := NewClientSet()
			clients.cleanupServer(t, name)
			cfg := config.NewTestStore(&config.Config{})
			m := config.MCPConfig{Type: config.MCPStdio, Command: "old"}
			cfg.AddRuntimeMCP(config.MCPs{name: m})
			var pings int
			sess := liveSessionIntercept(t, "tool", "prompt", "res://test", nil, func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
					result, err := next(ctx, method, req)
					if method == "ping" && err == nil {
						pings++
						if pings < target {
							return nil, errors.New("transient ping failure")
						}
						// NOTE: The ping reply can arrive before reconciliation.
						cfg.AddRuntimeMCP(config.MCPs{name: {Type: config.MCPStdio, Command: "new"}})
					}
					return result, err
				}
			})
			clients.stubNewSession(t, func() (*ClientSession, error) { return sess, nil })
			require.NoError(t, clients.InitializeSingle(t.Context(), name, cfg))
			got, err := clients.getOrRenewClient(t.Context(), cfg, name)
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, got)
			_, err = clients.getOrRenewClient(t.Context(), cfg, name)
			require.Error(t, err, "the obsolete session must not be reused before reconciliation")
			require.Equal(t, target, pings)
		})
	}
}

func TestGetOrRenewClient_ConfigChangedDuringPing(t *testing.T) {
	t.Parallel()
	const name = "changed"
	clients := NewClientSet()
	clients.cleanupServer(t, name)
	cfg := config.NewTestStore(&config.Config{})
	cfg.AddRuntimeMCP(config.MCPs{name: {Type: config.MCPStdio, Command: "old"}})
	var pings atomic.Int32
	sess := liveSessionIntercept(t, "tool", "prompt", "res://test", func(_ context.Context, method string) error {
		if method != "ping" {
			return nil
		}
		if pings.Add(1) == 2 {
			cfg.AddRuntimeMCP(config.MCPs{name: {Type: config.MCPStdio, Command: "new"}})
		}
		return errors.New("ping failed")
	})
	clients.sessions.Set(name, sess)
	clients.stubNewSession(t, func() (*ClientSession, error) {
		t.Error("a renewal must not reuse an obsolete config")
		return nil, errors.New("unexpected renewal")
	})
	_, err := clients.getOrRenewClient(t.Context(), cfg, name)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, clients.currentGen(name))
	require.Same(t, sess, clients.sessions.Copy()[name])
}

// TestGetOrRenewClient_RemovedDuringPing removes the server while the
// renewal's own health check is in flight. The failed ping must not write
// StateError, which would recreate the entry removeServer just deleted, and
// the renewal must not then rebuild a session from the removed config.
func TestGetOrRenewClient_RemovedDuringPing(t *testing.T) {
	clients := NewClientSet()
	const name = "test-renew-removed-ping"
	clients.cleanupServer(t, name)

	m := config.MCPConfig{Type: config.MCPStdio}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})

	inPing, release := make(chan struct{}), make(chan struct{})
	var pings atomic.Int32
	sick := liveSessionIntercept(t, "send_message", "a_prompt", "res://thing",
		func(ctx context.Context, method string) error {
			if method != "ping" {
				return nil
			}
			// NOTE: The first ping is the lock-free fast path. The second is
			// the one under the renewal lock, which is held open here.
			if pings.Add(1) == 1 {
				return errors.New("ping failed")
			}
			close(inPing)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return errors.New("ping failed")
		})
	clients.sessions.Set(name, sick)
	clients.updateState(name, StateConnected, nil, sick, Counts{})

	var rebuilt atomic.Bool
	clients.stubNewSession(t, func() (*ClientSession, error) {
		rebuilt.Store(true)
		return nil, errors.New("must not rebuild a removed server")
	})

	done := make(chan error, 1)
	go func() {
		_, err := clients.getOrRenewClient(t.Context(), cfg, name)
		done <- err
	}()

	awaitSignal(t, inPing)
	gen := clients.currentGen(name)
	removed := make(chan struct{})
	go func() {
		clients.removeServer(name)
		close(removed)
	}()
	// NOTE: Removal closes the session, and closing waits for the held
	// ping. Release it only once the generation has moved.
	require.Eventually(t, func() bool { return clients.currentGen(name) != gen },
		5*time.Second, time.Millisecond)
	close(release)
	awaitSignal(t, removed)

	require.Error(t, <-done)
	require.False(t, rebuilt.Load(), "a removed server must not be rebuilt")
	clients.requireNothingRegistered(t, name)
}

// TestTeardown_WaitsForInFlightPublish pins that a publish is atomic with
// respect to teardown. If teardown could run between a publish's generation
// check and its writes, it would find nothing to clear and the writes would
// then resurrect the removed server for good.
func TestTeardown_WaitsForInFlightPublish(t *testing.T) {
	clients := NewClientSet()
	const name = "test-teardown-vs-publish"
	clients.cleanupServer(t, name)

	publishing, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	gen := clients.currentGen(name)
	committed := make(chan bool, 1)
	go func() {
		committed <- clients.commitIfCurrent(name, gen, func() {
			clients.allTools.Set(name, []*Tool{{Name: "t"}})
			clients.states.Set(name, ClientInfo{Name: name, State: StateConnected})
			close(publishing)
			<-release
		})
	}()
	awaitSignal(t, publishing)

	removed := make(chan struct{})
	go func() {
		clients.removeServer(name)
		close(removed)
	}()

	select {
	case <-removed:
		t.Fatal("teardown must wait for a publish that already passed its generation check")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	awaitSignal(t, removed)
	require.True(t, <-committed)
	clients.requireNothingRegistered(t, name)
}

// TestCommitIfCurrent_RejectsStaleGeneration covers the other side of the
// ordering: a publish that starts after the teardown must not run at all.
func TestCommitIfCurrent_RejectsStaleGeneration(t *testing.T) {
	clients := NewClientSet()
	const name = "test-commit-stale"
	clients.cleanupServer(t, name)

	gen := clients.currentGen(name)
	clients.removeServer(name)

	ran := clients.commitIfCurrent(name, gen, func() {
		t.Error("a stale publish must not run")
	})
	require.False(t, ran)
	clients.requireNothingRegistered(t, name)
}

// TestTeardown_ConcurrentBumpsAreNotLost pins that every teardown advances
// the generation. Staleness checks rely on it as a fence, so a bump lost to
// a read-modify-write race would let an attempt that should read as stale
// pass.
func TestTeardown_ConcurrentBumpsAreNotLost(t *testing.T) {
	clients := NewClientSet()
	const name = "test-teardown-concurrent"
	clients.cleanupServer(t, name)

	const teardowns = 64
	start := clients.currentGen(name)

	var wg sync.WaitGroup
	for range teardowns {
		wg.Go(func() { clients.teardown(name) })
	}
	wg.Wait()

	require.Equal(t, start+teardowns, clients.currentGen(name))
}

// TestRefresh_RemovedWhileListing holds the refreshed list in flight while
// the server is removed. A list-changed refresh finishing afterwards must
// not write state or registries for a server that no longer exists.
func TestRefresh_RemovedWhileListing(t *testing.T) {
	tests := []struct {
		label   string
		method  string
		refresh func(ctx context.Context, clients *ClientSet, cfg *config.ConfigStore, name string)
	}{
		{"tools", "tools/list", func(ctx context.Context, clients *ClientSet, cfg *config.ConfigStore, name string) {
			clients.RefreshTools(ctx, cfg, name)
		}},
		{"prompts", "prompts/list", func(ctx context.Context, clients *ClientSet, _ *config.ConfigStore, name string) {
			clients.RefreshPrompts(ctx, name)
		}},
		{"resources", "resources/list", func(ctx context.Context, clients *ClientSet, _ *config.ConfigStore, name string) {
			clients.RefreshResources(ctx, name)
		}},
		{"list-resources", "resources/list", func(ctx context.Context, clients *ClientSet, cfg *config.ConfigStore, name string) {
			_, _ = clients.ListResources(ctx, cfg, name)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.label, func(t *testing.T) {
			clients := NewClientSet()
			name := "test-refresh-removed-" + tc.label
			clients.cleanupServer(t, name)

			listing, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			sess := liveSessionIntercept(t, "send_message", "a_prompt", "res://thing",
				func(ctx context.Context, method string) error {
					if method != tc.method {
						return nil
					}
					once.Do(func() { close(listing) })
					select {
					case <-release:
					case <-ctx.Done():
					}
					return nil
				})
			cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: {Type: config.MCPStdio}}})
			clients.sessions.Set(name, sess)
			clients.updateState(name, StateConnected, nil, sess, Counts{})

			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.refresh(t.Context(), clients, cfg, name)
			}()

			awaitSignal(t, listing)
			gen := clients.currentGen(name)
			removed := make(chan struct{})
			go func() {
				clients.removeServer(name)
				close(removed)
			}()
			// NOTE: The session is registered here, so removal closes it,
			// and closing waits for the held reply. Release only once the
			// generation has moved, so the reply still lands after removal.
			require.Eventually(t, func() bool { return clients.currentGen(name) != gen },
				5*time.Second, time.Millisecond)
			close(release)
			awaitSignal(t, removed)
			awaitSignal(t, done)

			clients.requireNothingRegistered(t, name)
		})
	}
}

// TestGetOrRenewClient_StaleRebuildSkipsOAuthRecovery is the renewal-side
// counterpart: a rebuild that fails after the server was removed must not
// write a needs-auth entry for it.
func TestGetOrRenewClient_StaleRebuildSkipsOAuthRecovery(t *testing.T) {
	clients := NewClientSet()
	const name = "test-renew-stale-oauth"
	clients.cleanupServer(t, name)

	m := config.MCPConfig{
		Type:  config.MCPHttp,
		URL:   "https://example.com/mcp",
		OAuth: true,
	}
	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: m}})

	dead, _ := liveSession(t, "send_message")
	require.NoError(t, dead.Close())
	clients.sessions.Set(name, dead)
	clients.updateState(name, StateConnected, nil, dead, Counts{})

	clients.stubNewSession(t, func() (*ClientSession, error) {
		clients.removeServer(name)
		return nil, &oauth2.RetrieveError{ErrorCode: "invalid_grant"}
	})

	_, err := clients.getOrRenewClient(t.Context(), cfg, name)
	require.Error(t, err)

	_, ok := clients.states.Get(name)
	require.False(t, ok, "a stale rebuild must not write state for a removed server")
}

// TestRemoveServer proves removeServer fully tears down a server: the live
// session is closed and removed, and unlike DisableSingle the state entry is
// deleted rather than left behind as StateDisabled. The generation is kept and
// bumped so a stale in-flight attempt can never match a reset counter.
func TestRemoveServer(t *testing.T) {
	t.Parallel()

	clients := NewClientSet()
	const name = "test-remove-server"
	clients.cleanupServer(t, name)

	sess, sessCtx := liveSession(t, "send_message")
	clients.sessions.Set(name, sess)
	clients.states.Set(name, ClientInfo{Name: name, State: StateConnected})
	clients.gens.Set(name, 2)

	clients.removeServer(name)

	require.ErrorIs(t, sessCtx.Err(), context.Canceled, "removeServer must close the live session")
	_, ok := clients.sessions.Get(name)
	require.False(t, ok)
	_, ok = clients.states.Get(name)
	require.False(t, ok, "removeServer must delete the state entry entirely")
	gen, ok := clients.gens.Get(name)
	require.True(t, ok, "removeServer must keep the generation entry")
	require.Equal(t, uint64(3), gen, "removeServer must bump the generation")
}

// TestReconcileOnce_RemovesServerGoneFromConfig exercises reconcileOnce's
// reinitRemove branch: a server tracked in states but absent from the
// current config must be fully torn down via removeServer.
func TestReconcileOnce_RemovesServerGoneFromConfig(t *testing.T) {
	clients := NewClientSet()
	const name = "test-reconcile-once-remove"
	clients.cleanupServer(t, name)

	sess, sessCtx := liveSession(t, "send_message")
	clients.sessions.Set(name, sess)
	clients.states.Set(name, ClientInfo{Name: name, State: StateConnected})

	cfg := config.NewTestStore(&config.Config{}) // no MCP servers configured

	clients.reconcileOnce(context.Background(), cfg)

	require.ErrorIs(t, sessCtx.Err(), context.Canceled)
	_, ok := clients.states.Get(name)
	require.False(t, ok, "a server removed from config must have its state entry deleted")
}

// TestReconcileOnce_DisablesServerMarkedDisabledInConfig exercises
// reconcileOnce's reinitDisable branch: a connected server whose config now
// sets Disabled must transition to StateDisabled via DisableSingle.
func TestReconcileOnce_DisablesServerMarkedDisabledInConfig(t *testing.T) {
	clients := NewClientSet()
	const name = "test-reconcile-once-disable"

	sess, sessCtx := liveSession(t, "send_message")
	clients.sessions.Set(name, sess)
	clients.states.Set(name, ClientInfo{Name: name, State: StateConnected, Config: config.MCPConfig{Type: config.MCPStdio}})

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{
		name: {Type: config.MCPStdio, Disabled: true},
	}})

	clients.reconcileOnce(context.Background(), cfg)

	require.ErrorIs(t, sessCtx.Err(), context.Canceled, "disabling must close the live session")
	info, ok := clients.states.Get(name)
	require.True(t, ok, "a disabled server keeps its state entry, unlike a removed one")
	require.Equal(t, StateDisabled, info.State)
}

// TestReinitialize_RemovesServerGoneFromConfig exercises the public entry
// point for the deterministic (non-goroutine-spawning) remove path, proving
// Reinitialize actually invokes reconcileOnce rather than only managing the
// single-flight bookkeeping.
func TestReinitialize_RemovesServerGoneFromConfig(t *testing.T) {
	clients := NewClientSet()
	const name = "test-reinitialize-remove"
	clients.cleanupServer(t, name)

	sess, sessCtx := liveSession(t, "send_message")
	clients.sessions.Set(name, sess)
	clients.states.Set(name, ClientInfo{Name: name, State: StateConnected})

	cfg := config.NewTestStore(&config.Config{})

	clients.Reinitialize(context.Background(), cfg)

	require.ErrorIs(t, sessCtx.Err(), context.Canceled)
	_, ok := clients.states.Get(name)
	require.False(t, ok)
}

// TestBeginAuth_UnknownServer proves BeginAuth rejects a server that is not
// present in the configuration.
func TestBeginAuth_UnknownServer(t *testing.T) {
	clients := NewClientSet()
	cfg := config.NewTestStore(&config.Config{})
	_, _, err := clients.BeginAuth(cfg, "missing")
	require.ErrorContains(t, err, "not found")
}

// TestBeginAuth_NonOAuth proves BeginAuth rejects a server that does not use
// OAuth over HTTP.
func TestBeginAuth_NonOAuth(t *testing.T) {
	clients := NewClientSet()
	cfg := config.NewTestStore(&config.Config{
		MCP: config.MCPs{
			"stdio": {Type: config.MCPStdio},
			"plain": {Type: config.MCPHttp, URL: "https://example.com/mcp"},
		},
	})
	for _, name := range []string{"stdio", "plain"} {
		_, _, err := clients.BeginAuth(cfg, name)
		require.ErrorContains(t, err, "does not use OAuth", "name %q", name)
	}
}

// TestBeginAuth_Concurrent proves only one browser-suppressed flow per
// server may be in progress at a time; a second BeginAuth fails fast while
// the first is outstanding, and succeeds once the first has finished.
func TestBeginAuth_Concurrent(t *testing.T) {
	clients := NewClientSet()
	const name = "oauth-http"
	cfg := config.NewTestStore(&config.Config{
		MCP: config.MCPs{name: {Type: config.MCPHttp, URL: "https://example.com/mcp", OAuth: true}},
	})

	finish, cancel, err := clients.BeginAuth(cfg, name)
	require.NoError(t, err)
	t.Cleanup(cancel)

	// A second flow for the same server must fail fast while the first is
	// still outstanding.
	_, _, err = clients.BeginAuth(cfg, name)
	require.ErrorContains(t, err, "already has an authentication in progress")

	// Finishing the first flow frees the slot for the next caller. Cancel
	// the request context so finish returns promptly without dialing.
	ctx, cancelCtx := context.WithCancel(context.Background())
	cancelCtx()
	_ = finish(ctx)

	_, cancel2, err := clients.BeginAuth(cfg, name)
	require.NoError(t, err)
	cancel2()
}

func TestParseLevel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		level string
		want  slog.Level
	}{
		{"info", slog.LevelInfo},
		{"notice", slog.LevelInfo},
		{"warning", slog.LevelWarn},
		{"debug", slog.LevelDebug},
		{"unknown-level", slog.LevelDebug},
		{"", slog.LevelDebug},
	}
	for _, tt := range tests {
		t.Run(tt.level, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, parseLevel(tt.level))
		})
	}
}

func TestState_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		state State
		want  string
	}{
		{StateDisabled, "disabled"},
		{StateStarting, "starting"},
		{StateConnected, "connected"},
		{StateError, "error"},
		{StateNeedsAuth, "needs auth"},
		{State(999), "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, tt.state.String())
		})
	}
}

func TestGetStates(t *testing.T) {
	t.Parallel()

	clients := NewClientSet()
	const name = "test-getstates"

	clients.updateState(name, StateConnected, nil, nil, Counts{Tools: 2})

	all := clients.GetStates()
	info, ok := all[name]
	require.True(t, ok)
	require.Equal(t, StateConnected, info.State)
	require.Equal(t, Counts{Tools: 2}, info.Counts)
}

// TestArmInitDisarmInit pins ArmInit/DisarmInit's effect on WaitForInit.
func TestArmInitDisarmInit(t *testing.T) {
	clients := NewClientSet()

	clients.DisarmInit()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.NoError(t, clients.WaitForInit(ctx), "disarmed WaitForInit must return immediately")

	clients.ArmInit()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	require.ErrorIs(t, clients.WaitForInit(ctx2), context.DeadlineExceeded, "armed WaitForInit must block until initDone closes")

	clients.DisarmInit()
	require.NoError(t, clients.WaitForInit(context.Background()), "disarming again must unblock WaitForInit immediately")
}

// NOTE: Keep the real trust and runtime resolvers, replacing only storage.
type testOAuthStore struct {
	*config.ConfigStore
	lockDir                         string
	records                         map[oauth.MCPBinding]*oauth.Token
	loads, checks, saves, deletes   int
	loadErr, protectionErr, saveErr error
}

func (s *testOAuthStore) LoadMCPOAuth(name string, binding oauth.MCPBinding) (*oauth.Token, error) {
	s.loads++
	if name != "shared" {
		return nil, errors.New("unexpected server name")
	}
	return s.records[binding], s.loadErr
}

func (s *testOAuthStore) LockDir() string { return s.lockDir }

func (s *testOAuthStore) UpdateMCPOAuth(ctx context.Context, name string, binding oauth.MCPBinding, previous, next *oauth.Token) (*oauth.Token, error) {
	if name != "shared" {
		return nil, errors.New("unexpected server name")
	}
	if previous != nil && !reflect.DeepEqual(previous, s.records[binding]) {
		return s.records[binding], nil
	}
	if next == nil {
		s.deletes++
		delete(s.records, binding)
		return nil, nil
	}
	s.saves++
	if s.saveErr != nil {
		return nil, s.saveErr
	}
	s.records[binding] = next
	return next, nil
}

func (s *testOAuthStore) EnsureOAuthProtection() error {
	s.checks++
	return s.protectionErr
}

func TestMCPTransportOAuthBinding(t *testing.T) {
	t.Parallel()
	const endpoint = "http://127.0.0.1:4321/private"
	binding := oauth.MCPBinding{ServerURL: endpoint, ClientID: "registered", CallbackPort: 41001}
	saved := &oauth.Token{
		AccessToken: "cached", ExpiresAt: time.Now().Add(time.Hour).Unix(),
		Client: &oauth.OAuthClient{ClientID: binding.ClientID, TokenURL: endpoint + "/token"},
	}
	for _, typ := range []config.MCPType{config.MCPHttp, config.MCPSSE} {
		t.Run(string(typ), func(t *testing.T) {
			t.Parallel()
			store := &testOAuthStore{
				lockDir:     t.TempDir(),
				ConfigStore: config.NewTestStore(&config.Config{}),
				records:     map[oauth.MCPBinding]*oauth.Token{binding: saved},
			}
			clients := NewClientSet()
			m := config.MCPConfig{
				Type: typ, OAuth: true, URL: endpoint + "/", OAuthClientID: binding.ClientID,
				OAuthCallbackPort: binding.CallbackPort,
			}
			tr, h, err := clients.createHTTPTransport(t.Context(), store, "shared", m, config.IdentityResolver())
			require.NoError(t, err)
			t.Cleanup(h.Close)
			require.Equal(t, "cached", h.Token().AccessToken)
			if typ == config.MCPHttp {
				require.Same(t, h, tr.(*mcp.StreamableClientTransport).OAuthHandler)
			} else {
				require.Same(t, h, tr.(*mcp.SSEClientTransport).HTTPClient.Transport.(*oauthRoundTripper).handler)
			}
			for _, mutate := range []func(*config.MCPConfig){
				func(m *config.MCPConfig) { m.URL += "another" },
				func(m *config.MCPConfig) { m.OAuthClientID = "another" },
				func(m *config.MCPConfig) { m.OAuthClientID = "" },
				func(m *config.MCPConfig) { m.OAuthCallbackPort++ },
				func(m *config.MCPConfig) { m.OAuthCallbackPort = 0 },
			} {
				changed := m
				mutate(&changed)
				tr, h, err := clients.createHTTPTransport(t.Context(), store, "shared", changed, config.IdentityResolver())
				require.ErrorIs(t, err, mcpoauth.ErrInteractiveAuthRequired)
				require.NotContains(t, err.Error(), "private")
				require.Nil(t, tr)
				require.Nil(t, h)

				_, h, err = clients.createHTTPTransport(mcpoauth.WithInteractive(t.Context()), store, "shared", changed, config.IdentityResolver())
				require.NoError(t, err)
				t.Cleanup(h.Close)
				ts, err := h.TokenSource(t.Context())
				require.NoError(t, err)
				require.Nil(t, ts, "interactive login must start without the old credentials")
			}
			require.Zero(t, store.checks)
			require.Zero(t, store.saves)
			require.Zero(t, store.deletes)
			require.Same(t, saved, store.records[binding])
		})
	}
}

func TestMCPTransportOAuthCapturesResolvedBinding(t *testing.T) {
	var exchanges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"fresh","refresh_token":"rotated","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)
	for _, clientID := range []string{"", "registered"} {
		binding := oauth.MCPBinding{ServerURL: srv.URL + "/mcp", ClientID: clientID}
		other := oauth.MCPBinding{ServerURL: srv.URL + "/different", ClientID: "new-client"}
		t.Setenv("MCP_TEST_ENDPOINT", binding.ServerURL+"/")
		t.Setenv("MCP_TEST_CLIENT", clientID)
		m := config.MCPConfig{Type: config.MCPHttp, OAuth: true, URL: "$MCP_TEST_ENDPOINT", OAuthClientID: "$MCP_TEST_CLIENT"}
		registered := clientID
		if registered == "" {
			registered = "dynamically-issued"
		}
		saved := &oauth.Token{
			AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Hour).Unix(),
			Client: &oauth.OAuthClient{ClientID: registered, TokenURL: srv.URL + "/token"},
		}
		store := &testOAuthStore{
			lockDir:     t.TempDir(),
			ConfigStore: config.NewTestStore(&config.Config{}),
			records:     map[oauth.MCPBinding]*oauth.Token{binding: saved},
		}
		clients := NewClientSet()
		_, h, err := clients.createHTTPTransport(t.Context(), store, "shared", m, config.IdentityResolver())
		require.NoError(t, err)
		t.Cleanup(h.Close)
		t.Setenv("MCP_TEST_ENDPOINT", other.ServerURL)
		t.Setenv("MCP_TEST_CLIENT", other.ClientID)
		_, _, err = clients.createHTTPTransport(t.Context(), store, "shared", m, config.IdentityResolver())
		require.ErrorIs(t, err, mcpoauth.ErrInteractiveAuthRequired)
		ts, err := h.TokenSource(t.Context())
		require.NoError(t, err)
		_, err = ts.Token()
		require.NoError(t, err)
		require.Equal(t, 1, store.checks)
		require.Equal(t, 1, store.saves)
		require.Len(t, store.records, 1)
		require.Equal(t, "fresh", store.records[binding].AccessToken)
		require.Equal(t, registered, store.records[binding].Client.ClientID)
		store.records[other] = saved
		err = clients.connectionError("shared", clients.currentGen("shared"), h, mcpoauth.ErrInteractiveAuthRequired)
		require.ErrorIs(t, err, mcpoauth.ErrInteractiveAuthRequired)
		require.Equal(t, 1, store.deletes)
		require.NotContains(t, store.records, binding)
		require.Same(t, saved, store.records[other])
	}
	require.Equal(t, int32(2), exchanges.Load())
}

func TestMCPSSEOAuthStorageFailures(t *testing.T) {
	t.Parallel()
	var exchanges, requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			exchanges.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"fresh","expires_in":3600}`)
			return
		}
		requests.Add(1)
	}))
	t.Cleanup(srv.Close)
	binding := oauth.MCPBinding{ServerURL: srv.URL + "/mcp?private=credential/"}
	m := config.MCPConfig{Type: config.MCPSSE, OAuth: true, URL: binding.ServerURL}
	failure := errors.New(binding.ServerURL)
	store := &testOAuthStore{
		lockDir:     t.TempDir(),
		ConfigStore: config.NewTestStore(&config.Config{}),
		records: map[oauth.MCPBinding]*oauth.Token{binding: {
			AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Hour).Unix(),
			Client: &oauth.OAuthClient{ClientID: "dynamic", TokenURL: srv.URL + "/token"},
		}},
		loadErr: failure, protectionErr: failure, saveErr: failure,
	}
	clients := NewClientSet()
	_, _, err := clients.createHTTPTransport(t.Context(), store, "shared", m, config.IdentityResolver())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
	store.loadErr = nil
	tr, h, err := clients.createHTTPTransport(t.Context(), store, "shared", m, config.IdentityResolver())
	require.NoError(t, err)
	t.Cleanup(h.Close)
	for _, want := range []error{mcpoauth.ErrProtection, mcpoauth.ErrSave} {
		conn, err := tr.Connect(t.Context())
		require.Nil(t, conn)
		require.Error(t, err)
		err = clients.connectionError("shared", clients.currentGen("shared"), h, err)
		require.ErrorIs(t, err, want)
		require.NotContains(t, err.Error(), "private")
		require.Zero(t, store.deletes)
		require.Zero(t, requests.Load())
		if want == mcpoauth.ErrProtection {
			require.Zero(t, exchanges.Load())
			store.protectionErr = nil
		}
	}
	require.Equal(t, int32(1), exchanges.Load())
	require.Equal(t, 1, store.saves)
}

func TestMCPTransportRuntimeOAuthIsIsolated(t *testing.T) {
	t.Parallel()
	binding := oauth.MCPBinding{ServerURL: "http://127.0.0.1:4321/mcp", ClientID: "$(false)"}
	m := config.MCPConfig{Type: config.MCPHttp, OAuth: true, URL: binding.ServerURL, OAuthClientID: binding.ClientID}
	store := &testOAuthStore{
		lockDir:     t.TempDir(),
		ConfigStore: config.NewTestStore(&config.Config{}),
		records: map[oauth.MCPBinding]*oauth.Token{binding: {
			AccessToken: "disk", Client: &oauth.OAuthClient{ClientID: binding.ClientID, TokenURL: binding.ServerURL},
		}},
	}
	store.AddRuntimeMCP(map[string]config.MCPConfig{"shared": m})
	clients := NewClientSet()
	require.NoError(t, clients.InitializeSingle(t.Context(), "shared", store.ConfigStore))
	info, ok := clients.GetState("shared")
	require.True(t, ok)
	require.Equal(t, StateNeedsAuth, info.State)
	require.NoError(t, info.Error)
	_, h, err := clients.createHTTPTransport(mcpoauth.WithInteractive(t.Context()), store, "shared", m, store.Resolver())
	require.NoError(t, err)
	t.Cleanup(h.Close)
	require.Nil(t, h.Token())
	require.NoError(t, h.ClearToken(mcpoauth.ErrInteractiveAuthRequired))
	require.Zero(t, store.loads)
	require.Zero(t, store.saves)
	require.Zero(t, store.deletes)
	require.Equal(t, "disk", store.records[binding].AccessToken)
}

func TestMCPTransportOnlyResolvesOAuthFieldsWhenEnabled(t *testing.T) {
	t.Parallel()
	for _, typ := range []config.MCPType{config.MCPHttp, config.MCPSSE} {
		m := config.MCPConfig{
			Type: typ, URL: "http://127.0.0.1:4321/mcp",
			OAuthClientID: "$(false)", OAuthClientSecret: "$(false)",
		}
		clients := NewClientSet()
		tr, h, err := clients.createTransport(t.Context(), nil, "shared", m, shellResolverWithPath(t, nil))
		require.NoError(t, err)
		require.NotNil(t, tr)
		require.Nil(t, h)
		m.OAuth = true
		_, _, err = clients.createTransport(t.Context(), nil, "shared", m, shellResolverWithPath(t, nil))
		require.ErrorContains(t, err, "oauth_client_id")
		require.NotContains(t, err.Error(), "$(false)")
	}
}

func TestIsOAuthInitErr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"interactive auth required", mcpoauth.ErrInteractiveAuthRequired, true},
		{"wrapped interactive auth required", fmt.Errorf("wrap: %w", mcpoauth.ErrInteractiveAuthRequired), true},
		{"retrieve error invalid_grant", &oauth2.RetrieveError{ErrorCode: "invalid_grant"}, true},
		{"retrieve error invalid_client", &oauth2.RetrieveError{ErrorCode: "invalid_client"}, true},
		{"retrieve error other code", &oauth2.RetrieveError{ErrorCode: "server_error"}, false},
		{"message contains invalid_grant", errors.New("token refresh failed: invalid_grant"), false},
		{"message contains invalid_client", errors.New("register failed: invalid_client"), false},
		{"message contains no token available", errors.New("no token available"), false},
		{"server version error", errors.New("invalid_client_version"), false},
		{"other retrieve error", &oauth2.RetrieveError{ErrorCode: "invalid_client_version"}, false},
		{"unrelated error", errors.New("connection refused"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isOAuthInitErr(tt.err))
		})
	}
}

func TestMcpTimeout(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	interactiveCtx := mcpoauth.WithInteractive(ctx)

	require.Equal(t, 10*time.Second, mcpTimeout(ctx, config.MCPConfig{}), "default with no OAuth is 10s")
	require.Equal(t, 30*time.Second, mcpTimeout(ctx, config.MCPConfig{OAuth: true}), "background OAuth default is 30s")
	require.Equal(t, 5*time.Minute, mcpTimeout(interactiveCtx, config.MCPConfig{OAuth: true}), "interactive OAuth gets a generous default so a human has time to log in")
	require.Equal(t, 5*time.Second, mcpTimeout(ctx, config.MCPConfig{Timeout: 5}), "explicit timeout wins")
	require.Equal(t, 5*time.Second, mcpTimeout(interactiveCtx, config.MCPConfig{Timeout: 5, OAuth: true}), "explicit timeout wins over OAuth default")
}

func TestHeaderRoundTripper(t *testing.T) {
	t.Parallel()

	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	rt := headerRoundTripper{headers: map[string]string{"X-Test": "value", "Authorization": "Bearer tok"}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	resp, err := (&http.Client{Transport: rt}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "value", gotHeaders.Get("X-Test"))
	require.Equal(t, "Bearer tok", gotHeaders.Get("Authorization"))
}

// countingHandler returns 401 for the first n requests, then 200. It lets
// oauthRoundTripper tests exercise the retry-after-Authorize path over a
// real local HTTP server instead of a hand-rolled RoundTripper.
func countingHandler(unauthorizedCount int) (http.HandlerFunc, *int) {
	seen := 0
	return func(w http.ResponseWriter, r *http.Request) {
		seen++
		if seen <= unauthorizedCount {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}, &seen
}

func TestOAuthRoundTripper(t *testing.T) {
	t.Parallel()

	t.Run("valid token attaches Authorization header", func(t *testing.T) {
		t.Parallel()
		var gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		ctrl := gomock.NewController(t)
		h := NewMockOAuthHandler(ctrl)
		h.EXPECT().TokenSource(gomock.Any()).Return(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "secret-tok"}), nil)

		rt := newOAuthRoundTripper(h, http.DefaultTransport, nil)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)

		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "Bearer secret-tok", gotAuth)
	})

	t.Run("nil token source sends request without Authorization header", func(t *testing.T) {
		t.Parallel()
		var gotAuth string
		var sawHeader bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth, sawHeader = r.Header.Get("Authorization"), r.Header.Get("Authorization") != ""
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		ctrl := gomock.NewController(t)
		h := NewMockOAuthHandler(ctrl)
		h.EXPECT().TokenSource(gomock.Any()).Return(nil, nil)

		rt := newOAuthRoundTripper(h, http.DefaultTransport, nil)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)

		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.False(t, sawHeader, "no Authorization header should be set, got %q", gotAuth)
	})

	t.Run("SSE cannot redirect credentials to another origin", func(t *testing.T) {
		t.Parallel()
		original, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:1001/mcp", nil)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:1002/private", nil)
		require.NoError(t, err)
		rt := newOAuthRoundTripper(NewMockOAuthHandler(gomock.NewController(t)), nil, original.URL)
		resp, err := rt.RoundTrip(req)
		if resp != nil {
			defer resp.Body.Close()
		}
		require.Nil(t, resp)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private")
	})

	t.Run("token source error aborts before the request is sent", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		h := NewMockOAuthHandler(ctrl)
		h.EXPECT().TokenSource(gomock.Any()).Return(nil, errors.New("token source boom"))

		base := roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("base transport must not be called when TokenSource errors")
			return nil, nil
		})
		rt := newOAuthRoundTripper(h, base, nil)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.invalid", nil)
		require.NoError(t, err)

		resp, err := rt.RoundTrip(req)
		if resp != nil {
			defer resp.Body.Close()
		}
		require.Error(t, err)
		require.Nil(t, resp)
		require.Contains(t, err.Error(), "oauth token source")
	})

	t.Run("401 then failed Authorize propagates the error", func(t *testing.T) {
		t.Parallel()
		handler, seen := countingHandler(100) // always 401
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		ctrl := gomock.NewController(t)
		h := NewMockOAuthHandler(ctrl)
		h.EXPECT().TokenSource(gomock.Any()).Return(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}), nil).Times(1)
		h.EXPECT().Authorize(gomock.Any(), gomock.Any(), gomock.Any()).Return(mcpoauth.ErrSave)

		rt := newOAuthRoundTripper(h, http.DefaultTransport, nil)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)

		resp, err := rt.RoundTrip(req)
		if resp != nil {
			defer resp.Body.Close()
		}
		require.ErrorIs(t, err, mcpoauth.ErrSave)
		require.Nil(t, resp)
		require.Equal(t, 1, *seen, "no retry should be attempted when Authorize fails")
	})

	t.Run("401 then successful Authorize retries and succeeds", func(t *testing.T) {
		t.Parallel()
		handler, seen := countingHandler(1) // first call 401, second 200
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		ctrl := gomock.NewController(t)
		h := NewMockOAuthHandler(ctrl)
		h.EXPECT().TokenSource(gomock.Any()).Return(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}), nil).Times(2)
		h.EXPECT().Authorize(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

		rt := newOAuthRoundTripper(h, http.DefaultTransport, nil)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)

		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, 2, *seen, "the request must be retried exactly once after a successful Authorize")
	})
}

// roundTripFunc adapts a function to http.RoundTripper, mirroring the
// standard library's http.HandlerFunc pattern.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCreateTransport_UnsupportedType(t *testing.T) {
	t.Parallel()

	clients := NewClientSet()
	tr, oh, err := clients.createTransport(t.Context(), nil, "test", config.MCPConfig{Type: "bogus"}, config.IdentityResolver())
	require.Error(t, err)
	require.Nil(t, tr)
	require.Nil(t, oh)
	require.Contains(t, err.Error(), "unsupported mcp type")
}

// TestStdioCheck uses true/false rather than a command like `go version`:
// stdioCheck re-execs via old.Path plus old.Args, and old.Args conventionally
// includes argv[0] as its own first element, so the recheck always runs with
// one duplicated leading argument. true/false ignore all arguments and exit
// deterministically either way; a subcommand-sensitive binary would not.
//
// The tests pass a generous timeout rather than stdioCheckDefaultTimeout:
// on loaded or slow CI runners (notably Windows), process spawn alone can
// eat into a short timeout and trip the "treat a timed-out recheck as no
// additional info" branch, which would make these assertions flaky rather
// than testing the intended behavior.
const testStdioCheckTimeout = 30 * time.Second

func TestStdioCheck(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("true"); err != nil {
		t.Skip("true binary not found on PATH")
	}

	t.Run("success returns nil", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, stdioCheck(exec.CommandContext(t.Context(), "true"), testStdioCheckTimeout))
	})

	t.Run("failure returns error with captured output", func(t *testing.T) {
		t.Parallel()
		err := stdioCheck(exec.CommandContext(t.Context(), "false"), testStdioCheckTimeout)
		require.Error(t, err)
	})
}

func TestMaybeStdioErr(t *testing.T) {
	t.Parallel()

	t.Run("non-EOF error returned unchanged", func(t *testing.T) {
		t.Parallel()
		orig := errors.New("boom")
		got := maybeStdioErr(orig, &mcp.CommandTransport{Command: exec.CommandContext(t.Context(), "true")}, testStdioCheckTimeout)
		require.Equal(t, orig, got)
	})

	t.Run("EOF with non-command transport returned unchanged", func(t *testing.T) {
		t.Parallel()
		got := maybeStdioErr(io.EOF, &mcp.StreamableClientTransport{Endpoint: "http://example.com"}, testStdioCheckTimeout)
		require.ErrorIs(t, got, io.EOF)
		require.Equal(t, io.EOF, got)
	})

	if _, err := exec.LookPath("true"); err != nil {
		t.Skip("true/false binaries not found on PATH")
	}

	t.Run("EOF with command transport that now succeeds stays plain EOF", func(t *testing.T) {
		t.Parallel()
		got := maybeStdioErr(io.EOF, &mcp.CommandTransport{Command: exec.CommandContext(t.Context(), "true")}, testStdioCheckTimeout)
		require.Equal(t, io.EOF, got, "a successful recheck must not join extra output onto the error")
	})

	t.Run("EOF with command transport that still fails is joined with recheck output", func(t *testing.T) {
		t.Parallel()
		got := maybeStdioErr(io.EOF, &mcp.CommandTransport{Command: exec.CommandContext(t.Context(), "false")}, testStdioCheckTimeout)
		require.ErrorIs(t, got, io.EOF)
		require.NotEqual(t, io.EOF.Error(), got.Error(), "a failing recheck must join its output onto the error")
	})
}

func TestMCPAuthURL_NoHandler(t *testing.T) {
	t.Parallel()
	clients := NewClientSet()
	require.Equal(t, "", clients.MCPAuthURL("test-mcpauthurl-does-not-exist"))
}

func TestPendingAuthMCPs(t *testing.T) {
	clients := NewClientSet()
	const nameA = "test-pending-a"
	const nameB = "test-pending-b"

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{
		nameA: {Type: config.MCPHttp, URL: "https://a.example.com/mcp"},
		nameB: {Type: config.MCPHttp, URL: "https://b.example.com/mcp"},
	}})
	clients.updateState(nameB, StateNeedsAuth, nil, nil, Counts{})
	clients.updateState(nameA, StateNeedsAuth, nil, nil, Counts{})

	got := clients.PendingAuthMCPs(cfg)
	require.Equal(t, []PendingAuthServer{
		{Name: nameA, URL: "https://a.example.com/mcp"},
		{Name: nameB, URL: "https://b.example.com/mcp"},
	}, got, "results must be sorted by name regardless of registration order")
}

func TestAuthenticateMCP_GuardClauses(t *testing.T) {
	t.Parallel()

	clients := NewClientSet()

	cfg := config.NewTestStore(&config.Config{
		MCP: config.MCPs{
			"stdio": {Type: config.MCPStdio},
			"plain": {Type: config.MCPHttp, URL: "https://example.com/mcp"},
		},
	})

	err := clients.AuthenticateMCP(context.Background(), cfg, "missing")
	require.ErrorContains(t, err, "not found")

	for _, name := range []string{"stdio", "plain"} {
		err := clients.AuthenticateMCP(context.Background(), cfg, name)
		require.ErrorContains(t, err, "does not use OAuth", "name %q", name)
	}
}

func TestClose_ClosesSessionsAndShutsDownBroker(t *testing.T) {
	clients := NewClientSet()

	const name = "test-close-session"
	sess, sessCtx := liveSession(t, "do_thing")
	clients.sessions.Set(name, sess)

	require.NoError(t, sessCtx.Err())
	require.NoError(t, clients.Close(context.Background()))
	require.ErrorIs(t, sessCtx.Err(), context.Canceled, "Close must actually close registered sessions, not just drop them")
}

// TestMCPAuthURL_HandlerPresent covers the branch TestMCPAuthURL_NoHandler
// does not: a server with a registered (but not yet resolved) auth handler
// reports whatever AuthURL the handler currently holds, here empty since no
// authorization flow has produced a URL yet.
func TestMCPAuthURL_HandlerPresent(t *testing.T) {
	t.Parallel()

	clients := NewClientSet()
	const name = "test-mcpauthurl-handler-present"
	handler, err := mcpoauth.NewHandler(t.Context(), name, "https://example.com/mcp", nil, nil, mcpoauth.Persistence{}, false, 0)
	require.NoError(t, err)
	t.Cleanup(func() { handler.Close() })
	clients.authURLs.Set(name, handler)

	require.Equal(t, "", clients.MCPAuthURL(name))
}

func TestTeardownClearsMCPData(t *testing.T) {
	t.Parallel()

	clients := NewClientSet()
	const name = "test-clear-mcp-data"

	clients.allTools.Set(name, []*Tool{{Name: "t"}})
	clients.allPrompts.Set(name, []*Prompt{{Name: "p"}})
	clients.allResources.Set(name, []*Resource{{Name: "r", URI: "res://r"}})

	handler, err := mcpoauth.NewHandler(t.Context(), name, "https://example.com/mcp", nil, nil, mcpoauth.Persistence{}, false, 0)
	require.NoError(t, err)
	clients.authURLs.Set(name, handler)

	clients.teardown(name)

	_, ok := clients.allTools.Get(name)
	require.False(t, ok, "tools must be cleared")
	_, ok = clients.allPrompts.Get(name)
	require.False(t, ok, "prompts must be cleared")
	_, ok = clients.allResources.Get(name)
	require.False(t, ok, "resources must be cleared")
	_, ok = clients.authURLs.Get(name)
	require.False(t, ok, "the pending OAuth handler must be closed and removed")
}

// TestTeardown covers both of teardown's paths: closing and removing a live
// session when one is registered, and being a no-op on the session map
// (while still clearing registry data and bumping the generation) when none
// is.
func TestTeardown(t *testing.T) {
	t.Parallel()

	t.Run("closes session, clears data, bumps generation", func(t *testing.T) {
		t.Parallel()

		clients := NewClientSet()
		const name = "test-teardown-with-session"

		sess, sessCtx := liveSession(t, "send_message")
		clients.sessions.Set(name, sess)
		clients.allTools.Set(name, []*Tool{{Name: "send_message"}})
		clients.gens.Set(name, 5)

		clients.teardown(name)

		_, ok := clients.sessions.Get(name)
		require.False(t, ok, "session must be removed")
		require.ErrorIs(t, sessCtx.Err(), context.Canceled, "session must be closed")
		_, ok = clients.allTools.Get(name)
		require.False(t, ok, "tools must be cleared")
		gen, ok := clients.gens.Get(name)
		require.True(t, ok)
		require.Equal(t, uint64(6), gen, "generation must be bumped")
	})

	t.Run("without a session still clears data and bumps generation", func(t *testing.T) {
		t.Parallel()

		clients := NewClientSet()
		const name = "test-teardown-no-session"

		clients.allPrompts.Set(name, []*Prompt{{Name: "p"}})

		clients.teardown(name)

		gen, ok := clients.gens.Get(name)
		require.True(t, ok)
		require.Equal(t, uint64(1), gen)
		_, ok = clients.allPrompts.Get(name)
		require.False(t, ok)
	})
}

// TestDisableSingle proves DisableSingle both tears down the live session
// (via teardown) and records the server as StateDisabled so a later
// reconcile with an unchanged config still restarts it.
func TestDisableSingle(t *testing.T) {
	t.Parallel()

	clients := NewClientSet()
	const name = "test-disable-single"

	sess, sessCtx := liveSession(t, "send_message")
	clients.sessions.Set(name, sess)
	clients.allTools.Set(name, []*Tool{{Name: "send_message"}})
	clients.states.Set(name, ClientInfo{Name: name, State: StateConnected})

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: {Type: config.MCPStdio}}})
	require.NoError(t, clients.DisableSingle(cfg, name))

	require.ErrorIs(t, sessCtx.Err(), context.Canceled, "disabling must close the live session")
	_, ok := clients.sessions.Get(name)
	require.False(t, ok)

	info, ok := clients.GetState(name)
	require.True(t, ok)
	require.Equal(t, StateDisabled, info.State)
}

// TestInitialize_DisabledServerSkipsConnectionAttempt exercises Initialize's
// arm/dispatch/close bookkeeping without spawning a real connection: a
// disabled server takes the updateState(StateDisabled) branch instead of
// goInitClient, so the whole run completes synchronously.
func TestInitialize_DisabledServerSkipsConnectionAttempt(t *testing.T) {
	clients := NewClientSet()

	const name = "test-initialize-disabled"

	cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{
		name: {Type: config.MCPStdio, Disabled: true},
	}})

	clients.Initialize(context.Background(), cfg)

	info, ok := clients.GetState(name)
	require.True(t, ok)
	require.Equal(t, StateDisabled, info.State)

	select {
	case <-clients.initDone:
	default:
		t.Fatal("Initialize must close initDone once every configured server has been dispatched")
	}
}

// TestInitializeSingle covers InitializeSingle's unknown-server guard and
// its runtime-enable contract: a server marked Disabled in config is still
// attempted rather than skipped, since the runtime MCP-enable toggle calls
// InitializeSingle specifically to override a config-level disable for the
// current session (see doc comment on InitializeSingle).
func TestInitializeSingle(t *testing.T) {
	t.Parallel()
	t.Run("unknown server", func(t *testing.T) {
		t.Parallel()
		clients := NewClientSet()
		cfg := config.NewTestStore(&config.Config{})
		err := clients.InitializeSingle(context.Background(), "missing", cfg)
		require.ErrorContains(t, err, "not found")
	})

	t.Run("disabled server is still attempted, not skipped", func(t *testing.T) {
		t.Parallel()
		clients := NewClientSet()
		const name = "test-init-single-disabled"
		cfg := config.NewTestStore(&config.Config{MCP: config.MCPs{name: {
			Type:     config.MCPStdio,
			Command:  "echo",
			Env:      map[string]string{"TOKEN": "$(false)"},
			Disabled: true,
		}}})

		err := clients.InitializeSingle(context.Background(), name, cfg)
		require.ErrorContains(t, err, "env TOKEN")

		info, ok := clients.GetState(name)
		require.True(t, ok)
		require.Equal(t, StateError, info.State, "a Disabled entry must still be attempted, not short-circuited to StateDisabled")
	})
}
