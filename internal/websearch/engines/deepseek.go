package engines

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/NaturalSelect/angela/internal/websearch"
)

type deepSeekEngine struct {
	client   *http.Client
	apiKey   string
	endpoint string
}

func newDeepSeekEngine(opts Options) *deepSeekEngine {
	endpoint, client := opts.restTarget("deepseek", "https://api.deepseek.com", "/v1/tools/search")
	return &deepSeekEngine{client: client, apiKey: opts.APIKeys["deepseek"], endpoint: endpoint}
}

func (e *deepSeekEngine) ID() string { return "deepseek" }

func (e *deepSeekEngine) SupportsTimeRange() bool { return true }

type deepSeekResponse struct {
	Results []struct {
		URL     string `json:"url"`
		Title   string `json:"title"`
		Date    string `json:"date"`
		Snippet string `json:"snippet"`
		Summary string `json:"summary"`
	} `json:"results"`
}

func (e *deepSeekEngine) Search(ctx context.Context, req websearch.Request) ([]websearch.Source, error) {
	if e.apiKey == "" {
		return nil, fmt.Errorf("deepseek: missing search API key: %w", websearch.ErrNotConfigured)
	}
	if strings.TrimSpace(req.Query) == "" {
		return nil, fmt.Errorf("deepseek: query is required")
	}
	if tr := req.TimeRange; tr != nil {
		after := tr.After
		if after.IsZero() {
			after = daysAgoUTC(tr.Days)
		}
		req.Query += " after:" + after.Format(time.DateOnly)
	}
	if utf8.RuneCountInString(req.Query) > 10000 {
		return nil, fmt.Errorf("deepseek: query exceeds 10000 characters")
	}
	count := req.MaxResults
	if count <= 0 {
		count = 10
	}
	body, err := json.Marshal(map[string]any{"query": req.Query, "count": min(count, 50)})
	if err != nil {
		return nil, fmt.Errorf("deepseek: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("deepseek: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+e.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := e.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("deepseek: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("deepseek: API error (HTTP %d)", resp.StatusCode)
	}

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("deepseek: reading response: %w", err)
	}
	var data deepSeekResponse
	if err := json.Unmarshal(payload, &data); err != nil || data.Results == nil {
		return nil, fmt.Errorf("deepseek: invalid response")
	}
	sources := make([]websearch.Source, 0, len(data.Results))
	for _, r := range data.Results {
		if strings.TrimSpace(r.URL) == "" {
			continue
		}
		sources = append(sources, websearch.Source{
			URL: r.URL, Title: r.Title, PublishedAt: r.Date,
			Snippet: cmp.Or(strings.TrimSpace(r.Snippet), r.Summary),
		})
	}
	return sources, nil
}
