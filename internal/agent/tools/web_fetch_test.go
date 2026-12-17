package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func runWebFetch(t *testing.T, tool fantasy.AgentTool, session, target string) fantasy.ToolResponse {
	t.Helper()
	input, err := json.Marshal(WebFetchParams{URL: target})
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, session)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call-" + session, Name: toolnames.WebFetch, Input: string(input)})
	require.NoError(t, err)
	return resp
}

func TestWebFetchDeepSeek(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_DEEPSEEK_FETCH_BASE_URL", "https://proxy.example/private///")
	t.Setenv("ANGELA_DEEPSEEK_FETCH_API_KEY", "fetch-key")
	const global = `{"tools":{"web_fetch":{"engine":"deepseek","base_url":"$DEEPSEEK_FETCH_BASE_URL","api_key":"$DEEPSEEK_FETCH_API_KEY"}}}`
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(global), 0o600))
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	const target = "https://docs.example/a%2fb?q=hello+world&q=2&sig=%2F%3d"
	const markdown = "# Page\n\n\n<aside>keep me</aside>  \n"
	var methods []string
	body := markdown
	fallback := false
	client := &http.Client{Transport: sourcegraphRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		methods = append(methods, req.Method)
		if req.Method == http.MethodGet {
			require.Equal(t, target, req.URL.String())
			require.Empty(t, req.Header.Get("Authorization"))
			return fetchResponse(200, body), nil
		}
		defer req.Body.Close()
		require.Equal(t, "https://proxy.example/private/v1/tools/fetch", req.URL.String())
		require.Equal(t, "Bearer fetch-key", req.Header.Get("Authorization"))
		require.Equal(t, "application/json", req.Header.Get("Content-Type"))
		payload, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.JSONEq(t, `{"url":"`+target+`"}`, string(payload))
		if fallback {
			return fetchResponse(429, "private failure"), nil
		}
		page, err := json.Marshal(map[string]string{"title": "unused", "content": body})
		require.NoError(t, err)
		return fetchResponse(200, string(page)), nil
	})}
	dir := t.TempDir()
	remote := NewWebFetchTool(dir, client, store.Config().Tools.WebFetch)
	direct := NewWebFetchTool(dir, client, config.ToolWebFetch{})
	want := "Fetch a web URL and return content as markdown. Large pages (>50KB) are saved to a temp file for grep/read."
	if ghAvailable {
		want += " For GitHub content when an exact repo, issue, or PR link is provided, use `gh` CLI in bash instead."
	}
	require.Equal(t, want+"\n", strings.ReplaceAll(direct.Info().Description, "\r\n", "\n"))
	info := remote.Info()
	require.Contains(t, info.Description, "query parameters")
	require.Contains(t, info.Description, "direct request")
	info.Description = direct.Info().Description
	require.Equal(t, direct.Info(), info)
	require.True(t, info.Parallel)
	require.Equal(t, []string{"url"}, info.Required)

	resp := runWebFetch(t, remote, "small", target+"#local")
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, "Fetched content from "+target+":\n\n"+markdown, resp.Content)
	require.Equal(t, []string{"POST"}, methods)
	body = strings.Repeat("é", 25000)
	resp = runWebFetch(t, remote, "boundary", target)
	require.Contains(t, resp.Content, body)
	body += "!"
	for _, session := range []string{"remote", "fallback"} {
		methods = nil
		fallback = session == "fallback"
		resp = runWebFetch(t, remote, session, target+"#local")
		require.False(t, resp.IsError, resp.Content)
		if fallback {
			require.Equal(t, []string{"POST", "GET"}, methods)
			require.Contains(t, resp.Content, "Fetched directly instead")
			require.NotContains(t, resp.Content, "private failure")
		} else {
			require.Equal(t, []string{"POST"}, methods)
		}
		files, err := filepath.Glob(filepath.Join(dir, session, "page-*.md"))
		require.NoError(t, err)
		require.Len(t, files, 1)
		require.Contains(t, resp.Content, files[0])
		page, err := os.ReadFile(files[0])
		require.NoError(t, err)
		require.Equal(t, body, string(page))
	}
	methods = nil
	resp = runWebFetch(t, direct, "direct", target)
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, []string{"GET"}, methods)
}

func TestWebFetchTargets(t *testing.T) {
	t.Parallel()
	var requests []string
	client := &http.Client{Transport: sourcegraphRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, req.Method)
		requests = append(requests, req.URL.String())
		if req.URL.Path == "/error" {
			return nil, errors.New("private transport error")
		}
		return fetchResponse(200, "direct"), nil
	})}
	tool := NewWebFetchTool(t.TempDir(), client, config.ToolWebFetch{Engine: new("deepseek")})
	for _, host := range []string{
		"localhost:8080", "LOCALHOST。", "foo.localhost", "intranet", "internal_web", "db.localdomain", "printer.local.", "app.LAN", "host.internal", "home.arpa", "a.home.arpa",
		"127.0.0.1", "127.1", "10.0.0.1", "100.64.0.2", "172.16.1.1", "192.168.0.1", "169.254.169.254", "0.0.0.0", "224.0.0.1", "192.0.2.1",
		"[::1]", "[::]", "[::ffff:127.0.0.1]", "[fe80::1%25eth0]", "[fd00::1]", "[2001:db8::5]", "[2001:2::5]", "[100::1]", "[3fff::1]",
		"alice:password@docs.example",
	} {
		requests = nil
		target := "http://" + host + "/doc"
		resp := runWebFetch(t, tool, "s", target+"#hidden")
		require.False(t, resp.IsError, "%s: %s", host, resp.Content)
		require.Len(t, requests, 1, host)
		require.NotContains(t, requests[0], "#hidden")
		require.NotContains(t, resp.Content, "alice")
		require.NotContains(t, resp.Content, "password")
	}
	resp := runWebFetch(t, tool, "s", "https://alice:password@docs.example/error?token=secret")
	require.True(t, resp.IsError)
	for _, sensitive := range []string{"alice", "password", "secret", "private transport"} {
		require.NotContains(t, resp.Content, sensitive)
	}
	requests = nil
	const prefix = "https://docs.example/"
	limit := prefix + strings.Repeat("字", 8192-len(prefix))
	for _, target := range []string{limit + "#ok", "http://8.8.8.8", "https://[2606:4700:4700::1111]", "https://文档.example"} {
		resp := runWebFetch(t, tool, "s", target)
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "missing DeepSeek Fetch API key")
	}
	for _, target := range []string{"", "/path", "file:///tmp/file", "https:///path", "http://:123", "http://a.b:70000", "https://a.b/%zz", "https://[bad]/", "https://[8.8.8.8]/", "https://./", "http://a..b/", "http://a.local../", limit + "字"} {
		resp := runWebFetch(t, tool, "s", target)
		require.True(t, resp.IsError)
		require.NotContains(t, resp.Content, "missing DeepSeek Fetch API key")
	}
	require.Empty(t, requests)
}

// TestWebFetchToolScopesLargePagesToSession pins the scratch directory
// layout: a large page must land under a subdirectory named after the
// calling session, not directly under the shared scratch root, so that
// removing one session's cache cannot touch a concurrent session's.
func TestWebFetchToolScopesLargePagesToSession(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("a", LargeContentThreshold+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	scratchRoot := t.TempDir()
	tool := NewWebFetchTool(scratchRoot, srv.Client(), config.ToolWebFetch{})

	fetchAs := func(t *testing.T, sessionID string) string {
		t.Helper()
		resp := runWebFetch(t, tool, sessionID, srv.URL)
		require.False(t, resp.IsError, resp.Content)
		return resp.Content
	}

	respA := fetchAs(t, "session-a")
	respB := fetchAs(t, "session-b")

	entries, err := os.ReadDir(scratchRoot)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	require.ElementsMatch(t, []string{"session-a", "session-b"}, names,
		"large pages must be nested under a per-session directory")

	dirA := filepath.Join(scratchRoot, "session-a")
	dirB := filepath.Join(scratchRoot, "session-b")
	require.Contains(t, respA, dirA)
	require.Contains(t, respB, dirB)

	filesA, err := os.ReadDir(dirA)
	require.NoError(t, err)
	require.Len(t, filesA, 1)

	// Cleaning up one session's cache must not disturb another's, the
	// way coordinator.removeWebFetchScratch does at the end of a delegated run.
	require.NoError(t, os.RemoveAll(dirA))
	_, err = os.Stat(dirA)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(dirB)
	require.NoError(t, err, "session-b's page must survive session-a's cleanup")
}

// TestWebFetchToolRejectsPathTraversalSessionID exercises the guard
// through the actual tool call, not just the helper: a large fetch
// under a malicious session ID must fail outright rather than writing
// its cache somewhere outside scratchRoot.
func TestWebFetchToolRejectsPathTraversalSessionID(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("a", LargeContentThreshold+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	scratchRoot := t.TempDir()
	tool := NewWebFetchTool(scratchRoot, srv.Client(), config.ToolWebFetch{})
	unsafeTarget := filepath.Join(scratchRoot, "..", "evil-marker")

	for _, maliciousID := range []string{
		"../evil-marker",
		"msg-1$$../../evil-marker",
		"a/b",
		`a\b`,
		"..",
		".",
	} {
		t.Run(maliciousID, func(t *testing.T) {
			t.Parallel()

			resp := runWebFetch(t, tool, maliciousID, srv.URL)
			require.True(t, resp.IsError, "an unsafe session id must fail the call instead of writing somewhere unexpected")

			_, statErr := os.Stat(unsafeTarget)
			require.True(t, os.IsNotExist(statErr), "must not have escaped scratchRoot")
		})
	}
}
