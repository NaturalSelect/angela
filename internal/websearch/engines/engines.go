// Package engines provides concrete websearch.Engine implementations,
// ported from DDDMUC/dsh-free-search (MIT License), a deepseek-harness
// plugin providing free/keyless web search fallback chains.
package engines

import (
	"net/http"
	"strings"
	"time"

	"github.com/NaturalSelect/angela/internal/browserhttp"
	"github.com/NaturalSelect/angela/internal/websearch"
)

// Options configures the engines Default builds.
type Options struct {
	// HTTPClient is used for all outbound requests; nil builds a
	// browserhttp client with its default timeout.
	HTTPClient *http.Client
	// APIKeys maps an engine id to its already-resolved credential
	// ($VAR expansion and env-var fallback both happen upstream of
	// this package). Absent/empty means "no key" — most engines below
	// have a keyless mode for that case.
	APIKeys  map[string]string
	BaseURLs map[string]string
	// BingMarket is the market/locale for Bing results, e.g. "en-US".
	// Empty uses "en-US".
	BingMarket string
	// SearxngInstances overrides the built-in public instance list.
	SearxngInstances []string
}

// NOTE: MultiSearch takes the first three, so keep their backends distinct.
func Default(opts Options) []websearch.Engine {
	if opts.HTTPClient == nil {
		opts.HTTPClient = browserhttp.NewClient(browserhttp.Options{})
	}
	return []websearch.Engine{
		newBingEngine(opts),
		newDDGHTMLEngine(opts),
		newExaEngine(opts),
		newDDGLiteEngine(opts),
		newAnysearchEngine(opts),
		newTavilyEngine(opts),
		newFirecrawlEngine(opts),
		newSearxngEngine(opts),
		newDeepSeekEngine(opts),
	}
}

func (opts Options) restTarget(id, defaultBaseURL, path string) (string, *http.Client) {
	baseURL, ok := opts.BaseURLs[id]
	if !ok {
		return defaultBaseURL + path, opts.HTTPClient
	}

	// NOTE: Only the configured proxy is trusted to receive the key.
	client := *opts.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return strings.TrimRight(baseURL, "/") + path, &client
}

// namedTierLetter maps websearch.ApproximateTier's output to the
// single-letter day/week/month/year code DuckDuckGo's df parameter
// expects (shared by the ddg and ddg-lite engines).
var namedTierLetter = map[string]string{
	"day":   "d",
	"week":  "w",
	"month": "m",
	"year":  "y",
}

func daysAgoUTC(days float64) time.Time {
	return time.Now().UTC().Add(-time.Duration(days * float64(24*time.Hour)))
}

// tierDays returns the day count used to approximate a TimeRange to a
// named day/week/month/year tier, for engines that only support fixed
// tiers (DDG, Tavily, SearXNG). An absolute After date is converted to
// the number of days between it and now.
func tierDays(tr *websearch.TimeRange) float64 {
	if tr == nil {
		return 0
	}
	if tr.After.IsZero() {
		return tr.Days
	}
	return time.Since(tr.After).Hours() / 24
}
