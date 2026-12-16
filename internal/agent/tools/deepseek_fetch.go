package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/NaturalSelect/angela/internal/browserhttp"
)

type deepSeekFetcher struct {
	client   *http.Client
	endpoint string
	apiKey   string
}

func newDeepSeekFetcher(client *http.Client, baseURL, apiKey string) *deepSeekFetcher {
	base := cmp.Or(baseURL, "https://api.deepseek.com")
	return &deepSeekFetcher{
		client:   browserhttp.WithoutRedirects(client),
		endpoint: strings.TrimRight(base, "/") + "/v1/tools/fetch",
		apiKey:   apiKey,
	}
}

func shouldFallbackToDirect(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, errFetchTimeout) {
		return true
	}
	var status fetchStatusError
	return errors.As(err, &status) && (status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 && status < 600)
}

func (f *deepSeekFetcher) fetch(ctx context.Context, target string) (string, error) {
	if strings.TrimSpace(f.apiKey) == "" {
		return "", errors.New("missing DeepSeek Fetch API key")
	}
	payload, err := json.Marshal(map[string]string{"url": target})
	if err != nil {
		return "", fmt.Errorf("encoding fetch request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", errors.New("invalid fetch service URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.apiKey)
	resp, err := f.client.Do(req)
	if err != nil {
		return "", safeFetchError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fetchStatusError(resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWebFetchSize+1))
	if err != nil {
		return "", safeFetchError(err)
	}
	if len(body) > maxWebFetchSize {
		return "", errors.New("response exceeds 5 MiB")
	}
	var page struct {
		Content string `json:"content"`
	}
	if !utf8.Valid(body) || json.Unmarshal(body, &page) != nil || strings.TrimSpace(page.Content) == "" {
		return "", errors.New("invalid or empty fetch response")
	}
	return page.Content, nil
}
