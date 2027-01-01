package agent

import (
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/websearch"
)

type searchTransport func(*http.Request) (int, string)

func (respond searchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	status, body := respond(req)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func testSearchRouter(t *testing.T, search config.ToolWebSearch, respond searchTransport) *websearch.Router {
	t.Helper()
	settings, err := newBuiltinSettings(&config.Config{Options: &config.Options{}, Tools: config.Tools{WebSearch: search}})
	require.NoError(t, err)
	resolved := settings.Tools.WithResolvedWebTools(settings.Web)
	router, err := newWebSearchRouter(&http.Client{Transport: respond}, resolved.WebSearch)
	require.NoError(t, err)
	return router
}

const (
	deepSeekResults = `{"results":[{"url":"https://example.com/go","snippet":"Go search"}]}`
	bingResults     = `<li class="b_algo"><h2><a href="https://example.com/go">golang</a></h2></li>`
)

func TestWebSearchUsesTrustedBaseURLAfterReload(t *testing.T) {
	t.Setenv("ANGELA_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("ANGELA_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("ANGELA_TEST_SEARCH_BASE", "https://proxy.example/ds/")
	const global = `{"tools":{"web_search":{
		"engine":"deepseek", "api_keys":{"deepseek":"key"},
		"base_urls":{"deepseek":"$TEST_SEARCH_BASE"}
	}}}`
	require.NoError(t, os.WriteFile(config.GlobalConfig(), []byte(global), 0o600))
	store, err := config.Load(t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	t.Setenv("ANGELA_TEST_SEARCH_BASE", "https://changed.example")
	require.NoError(t, store.ReloadFromDisk(t.Context()))
	router := testSearchRouter(t, store.Config().Tools.WebSearch, func(req *http.Request) (int, string) {
		require.Equal(t, "https://proxy.example/ds/v1/tools/search", req.URL.String())
		require.Equal(t, "Bearer key", req.Header.Get("Authorization"))
		return 200, deepSeekResults
	})
	result, err := router.Search(t.Context(), websearch.Request{Query: "golang"})
	require.NoError(t, err)
	require.Equal(t, "deepseek", result.Engine)
}

func TestWebSearchDeepSeekKeyPrecedence(t *testing.T) {
	t.Setenv("ANGELA_DEEPSEEK_SEARCH_API_KEY", "environment-key")
	t.Setenv("ANGELA_TEST_SEARCH_KEY", "explicit-key")
	for _, tc := range []struct{ key, want string }{
		{"$TEST_SEARCH_KEY", "explicit-key"},
		{"", "environment-key"},
	} {
		cfg := config.ToolWebSearch{
			Engine:  new("deepseek"),
			APIKeys: map[string]string{"deepseek": tc.key},
		}
		router := testSearchRouter(t, cfg, func(req *http.Request) (int, string) {
			require.Equal(t, "https://api.deepseek.com/v1/tools/search", req.URL.String())
			require.Equal(t, "Bearer "+tc.want, req.Header.Get("Authorization"))
			return 200, deepSeekResults
		})
		result, err := router.Search(t.Context(), websearch.Request{Query: "golang"})
		require.NoError(t, err)
		require.Equal(t, "deepseek", result.Engine)
		require.Empty(t, result.Note)
	}
}

func TestWebSearchDeepSeekFallback(t *testing.T) {
	t.Setenv("ANGELA_DEEPSEEK_API_KEY", "model-only")
	for _, tc := range []struct {
		name, key string
		status    int
		body      string
	}{
		{"no search key", "", 0, ""},
		{"empty results", "key", 200, `{"results":[]}`},
		{"rate limited", "key", 429, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANGELA_DEEPSEEK_SEARCH_API_KEY", tc.key)
			var calls atomic.Int32
			router := testSearchRouter(t, config.ToolWebSearch{Engine: new("deepseek")}, func(req *http.Request) (int, string) {
				if req.URL.Host == "api.deepseek.com" {
					calls.Add(1)
					return tc.status, tc.body
				}
				if req.URL.Host != "www.bing.com" || req.Header.Get("Authorization") != "" {
					t.Errorf("unexpected fallback request to %s", req.URL.Host)
				}
				return 200, bingResults
			})
			req := websearch.Request{Query: "golang"}
			result, err := router.Search(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, "bing", result.Engine)
			require.Contains(t, result.Note, "deepseek")
			multi, err := router.SearchMany(t.Context(), req, []string{"deepseek"})
			require.NoError(t, err)
			require.Empty(t, multi.Used)
			if tc.key == "" {
				require.Zero(t, calls.Load())
				require.Equal(t, []string{"deepseek"}, multi.Skipped)
				require.Empty(t, multi.Failed)
			} else {
				require.EqualValues(t, 2, calls.Load())
				require.Empty(t, multi.Skipped)
				if tc.status == 429 {
					require.Len(t, multi.Failed, 1)
					require.Contains(t, multi.Failed[0], "HTTP 429")
				}
			}
		})
	}
}

func TestWebSearchFallsBackToDeepSeek(t *testing.T) {
	t.Parallel()
	var hosts []string
	cfg := config.ToolWebSearch{APIKeys: map[string]string{"deepseek": "key"}}
	router := testSearchRouter(t, cfg, func(req *http.Request) (int, string) {
		hosts = append(hosts, req.URL.Host)
		if req.URL.Host == "api.deepseek.com" {
			return 200, deepSeekResults
		}
		return 503, ""
	})
	result, err := router.Search(t.Context(), websearch.Request{Query: "golang"})
	require.NoError(t, err)
	require.Equal(t, "deepseek", result.Engine)
	require.Equal(t, "www.bing.com", hosts[0])
	require.Contains(t, result.Note, "bing")
}

func TestMultiSearchDeepSeekSelection(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	cfg := config.ToolWebSearch{Engine: new("deepseek"), APIKeys: map[string]string{"deepseek": "key"}}
	router := testSearchRouter(t, cfg, func(req *http.Request) (int, string) {
		switch req.URL.Host {
		case "api.deepseek.com":
			calls.Add(1)
			return 200, deepSeekResults
		case "www.bing.com":
			if got := req.URL.Query().Get("q"); got != "golang" {
				t.Errorf("unexpected Bing query: %q", got)
			}
			return 200, bingResults
		default:
			return 503, ""
		}
	})
	req := websearch.Request{Query: "golang"}
	defaults, err := router.SearchMany(t.Context(), req, nil)
	require.NoError(t, err)
	require.Zero(t, calls.Load())
	require.Equal(t, []string{"bing"}, defaults.Used)
	req.TimeRange = &websearch.TimeRange{Days: 7}
	multi, err := router.SearchMany(t.Context(), req, []string{"deepseek", "bing"})
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, []string{"deepseek", "bing"}, multi.Used)
	require.Len(t, multi.Sources, 1)
	require.Equal(t, multi.Used, multi.Sources[0].SeenIn)
	require.Equal(t, "golang", multi.Sources[0].Title)
	require.Equal(t, "Go search", multi.Sources[0].Snippet)
}
