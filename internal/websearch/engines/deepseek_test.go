package engines

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/websearch"
)

func testDeepSeekEngine(t *testing.T, handler http.HandlerFunc) *deepSeekEngine {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return newDeepSeekEngine(Options{
		HTTPClient: srv.Client(),
		BaseURLs:   map[string]string{"deepseek": srv.URL + "/proxy/"},
		APIKeys:    map[string]string{"deepseek": "test-key"},
	})
}

func TestDeepSeekEngine_Search(t *testing.T) {
	t.Parallel()
	require.Equal(t, "https://api.deepseek.com/v1/tools/search", newDeepSeekEngine(Options{}).endpoint)
	var method, path string
	var headers http.Header
	var body []byte
	e := testDeepSeekEngine(t, func(w http.ResponseWriter, r *http.Request) {
		method, path, headers = r.Method, r.URL.Path, r.Header.Clone()
		body, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{"results":[
			{"url":"https://example.com/a","title":"标题","date":"2026-03-02","snippet":"摘要","summary":"other"},
			{"url":"https://example.com/b","summary":"备用摘要"},
			{"title":"missing URL"}
		]}`)
	})
	require.Equal(t, "deepseek", e.ID())
	require.True(t, e.SupportsTimeRange())
	results, err := e.Search(t.Context(), websearch.Request{
		Query: "中文搜索", MaxResults: 7,
		TimeRange: &websearch.TimeRange{After: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)},
	})
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, method)
	require.Equal(t, "/proxy/v1/tools/search", path)
	require.Equal(t, "Bearer test-key", headers.Get("Authorization"))
	require.Equal(t, "application/json", headers.Get("Content-Type"))
	require.JSONEq(t, `{"query":"中文搜索 after:2026-03-01","count":7}`, string(body))
	require.Equal(t, []websearch.Source{
		{URL: "https://example.com/a", Title: "标题", PublishedAt: "2026-03-02", Snippet: "摘要"},
		{URL: "https://example.com/b", Snippet: "备用摘要"},
	}, results)
}

func TestDeepSeekEngine_QueryBoundsAndRelativeDate(t *testing.T) {
	t.Parallel()
	var body []byte
	e := testDeepSeekEngine(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{"results":[]}`)
	})
	query := strings.Repeat("字", 10000)
	results, err := e.Search(t.Context(), websearch.Request{Query: query})
	require.NoError(t, err)
	require.Empty(t, results)
	require.JSONEq(t, `{"query":"`+query+`","count":10}`, string(body))

	weekAgo := func() string { return time.Now().UTC().AddDate(0, 0, -7).Format(time.DateOnly) }
	before := weekAgo()
	_, err = e.Search(t.Context(), websearch.Request{
		Query: "golang", MaxResults: 99, TimeRange: &websearch.TimeRange{Days: 7},
	})
	require.NoError(t, err)
	var sent map[string]any
	require.NoError(t, json.Unmarshal(body, &sent))
	require.EqualValues(t, 50, sent["count"])
	require.Contains(t, []string{"golang after:" + before, "golang after:" + weekAgo()}, sent["query"])
}

func TestDeepSeekEngine_NoRequest(t *testing.T) {
	t.Parallel()
	e := testDeepSeekEngine(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request")
	})
	req := websearch.Request{Query: "golang"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := e.Search(ctx, req)
	require.ErrorIs(t, err, context.Canceled)
	ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = e.Search(ctx, req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = e.Search(t.Context(), websearch.Request{Query: " ", TimeRange: &websearch.TimeRange{Days: 1}})
	require.ErrorContains(t, err, "query is required")
	_, err = e.Search(t.Context(), websearch.Request{Query: strings.Repeat("字", 10000), TimeRange: &websearch.TimeRange{Days: 1}})
	require.ErrorContains(t, err, "10000")
	e.apiKey = ""
	_, err = e.Search(t.Context(), req)
	require.ErrorIs(t, err, websearch.ErrNotConfigured)
}

func TestDeepSeekEngine_Errors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"unauthorized", 401, "test-key", "HTTP 401"},
		{"payment required", 402, "test-key", "HTTP 402"},
		{"rate limited", 429, "test-key", "HTTP 429"},
		{"server error", 500, "test-key", "HTTP 500"},
		{"invalid JSON", 200, "test-key", "invalid response"},
		{"missing results", 200, `{"error":"test-key"}`, "invalid response"},
		{"null results", 200, `{"results":null}`, "invalid response"},
		{"trailing data", 200, `{"results":[]} test-key`, "invalid response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			e := testDeepSeekEngine(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := e.Search(t.Context(), websearch.Request{Query: "golang"})
			require.ErrorContains(t, err, "deepseek:")
			require.ErrorContains(t, err, tc.want)
			require.NotErrorIs(t, err, websearch.ErrNotConfigured)
			require.NotContains(t, err.Error(), "test-key")
			require.EqualValues(t, 1, calls.Load())
		})
	}
}
