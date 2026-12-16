package engines

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/websearch"
)

func TestDefault_ReturnsEnginesInFixedOrder(t *testing.T) {
	t.Parallel()
	engines := Default(Options{})
	ids := make([]string, len(engines))
	for i, e := range engines {
		ids[i] = e.ID()
	}
	require.Equal(t, []string{"bing", "ddg", "exa", "ddg-lite", "anysearch", "tavily", "firecrawl", "searxng", "deepseek"}, ids)
}

func TestRESTEndpoints(t *testing.T) {
	t.Parallel()

	opts := Options{HTTPClient: &http.Client{}, APIKeys: map[string]string{"exa": "key"}}
	require.Equal(t, "https://api.exa.ai/search", newExaEngine(opts).restEndpoint)
	require.Equal(t, "https://api.tavily.com/search", newTavilyEngine(opts).endpoint)
	require.Equal(t, "https://api.anysearch.com/v1/search", newAnysearchEngine(opts).endpoint)
	require.Equal(t, "https://api.firecrawl.dev/v2/search", newFirecrawlEngine(opts).endpoint)

	opts.BaseURLs = map[string]string{
		"exa":       "https://proxy.example/exa/",
		"tavily":    "https://proxy.example/tavily",
		"anysearch": "https://proxy.example/any///",
		"firecrawl": "https://proxy.example/fire/crawl/",
	}
	require.Equal(t, "https://proxy.example/exa/search", newExaEngine(opts).restEndpoint)
	require.Equal(t, "https://proxy.example/tavily/search", newTavilyEngine(opts).endpoint)
	require.Equal(t, "https://proxy.example/any/v1/search", newAnysearchEngine(opts).endpoint)
	require.Equal(t, "https://proxy.example/fire/crawl/v2/search", newFirecrawlEngine(opts).endpoint)

	opts.APIKeys = nil
	exa := newExaEngine(opts)
	require.Equal(t, "https://mcp.exa.ai/mcp", exa.mcpEndpoint)
	require.Same(t, opts.HTTPClient, exa.client)
}

func TestCustomRESTTargetDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxy/search" || r.Header.Get("x-api-key") != "test-key" {
			t.Errorf("unexpected request to %s", r.URL.Path)
			return
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	client := srv.Client()
	exa := newExaEngine(Options{
		HTTPClient: client,
		BaseURLs:   map[string]string{"exa": srv.URL + "/proxy"},
		APIKeys:    map[string]string{"exa": "test-key"},
	})
	_, err := exa.Search(t.Context(), websearch.Request{Query: "golang"})
	require.ErrorContains(t, err, "HTTP 307")
	require.Nil(t, client.CheckRedirect)
}

func TestTierDays(t *testing.T) {
	t.Parallel()

	require.Zero(t, tierDays(nil))
	require.InDelta(t, 3, tierDays(&websearch.TimeRange{Days: 3}), 0)

	daysAgo := func(n int) time.Time { return time.Now().AddDate(0, 0, -n) }
	require.InDelta(t, 10, tierDays(&websearch.TimeRange{After: daysAgo(10)}), 0.01)
	require.InDelta(t, 2464, tierDays(&websearch.TimeRange{After: daysAgo(2464)}), 0.01)
}

// TestTierDays_AbsoluteDateIsNotCollapsedToAWeek pins that an absolute
// date far in the past maps to a wide tier instead of "week".
func TestTierDays_AbsoluteDateIsNotCollapsedToAWeek(t *testing.T) {
	t.Parallel()

	old := &websearch.TimeRange{After: time.Now().AddDate(-5, 0, 0)}
	require.Equal(t, "year", websearch.ApproximateTier(tierDays(old)))

	recent := &websearch.TimeRange{After: time.Now().AddDate(0, 0, -20)}
	require.Equal(t, "month", websearch.ApproximateTier(tierDays(recent)))
}

func TestDefault_BuildsAClientWhenNoneProvided(t *testing.T) {
	t.Parallel()
	engines := Default(Options{})
	require.NotEmpty(t, engines)
}
