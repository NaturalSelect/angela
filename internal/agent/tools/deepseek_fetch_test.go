package tools

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func fetchResponse(status int, body string) *http.Response {
	resp := &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
	if status >= 300 && status < 400 {
		resp.Header.Set("Location", "https://redirect.example/private")
	}
	return resp
}

func TestDeepSeekFetchResponse(t *testing.T) {
	t.Parallel()
	const page = `{"content":"# Markdown"}`
	atLimit := page + strings.Repeat(" ", maxWebFetchSize-len(page))
	for _, tc := range []struct {
		name, body, wantErr string
	}{
		{"optional title", page, ""},
		{"at limit", atLimit, ""},
		{"oversized", atLimit + " ", "exceeds 5 MiB"},
		{"bad UTF-8", "{\"content\":\"\xff\"}", "invalid"},
		{"truncated", `{"content":"private`, "invalid"},
		{"trailing JSON", page + `{}`, "invalid"},
		{"missing", `{"title":"private"}`, "invalid"},
		{"wrong type", `{"content":["private"]}`, "invalid"},
		{"blank", `{"content":"  \t\n"}`, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			client := &http.Client{Transport: sourcegraphRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, http.MethodPost, req.Method)
				defer req.Body.Close()
				require.Equal(t, "https://api.deepseek.com/v1/tools/fetch", req.URL.String())
				return fetchResponse(200, tc.body), nil
			})}
			route := webFetchRoute{target: "https://docs.example", via: newDeepSeekFetcher(client, "", "test-key")}
			content, note, err := route.fetch(t.Context(), client)
			require.Equal(t, 1, calls)
			require.Empty(t, note)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.NotContains(t, err.Error(), "private")
				require.Empty(t, content)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "# Markdown", content)
		})
	}
}

func TestDeepSeekFetchFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		status, direct int
		want           string
	}{
		{"request timeout", 408, 200, "408"},
		{"rate limited", 429, 200, "429"},
		{"server error", 500, 200, "500"},
		{"last server error", 599, 200, "599"},
		{"transport timeout", 0, 200, "timed out"},
		{"read timeout", 200, 200, "timed out"},
		{"cancelled parent", 503, 0, "503"},
		{"transport error", 0, 0, "request failed"},
		{"not OK", 201, 0, "201"},
		{"redirect", 307, 0, "307"},
		{"unauthorized", 401, 0, "401"},
		{"payment required", 402, 0, "402"},
		{"forbidden", 403, 0, "403"},
		{"no document", 404, 0, "404"},
		{"unexpected status", 600, 0, "600"},
		{"direct redirect", 503, 302, "503"},
		{"direct unavailable", 429, 502, "429"},
		{"direct transport error", 503, -1, "503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const target = "https://docs.example/path?token=sensitive"
			var methods []string
			client := &http.Client{Transport: sourcegraphRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				methods = append(methods, req.Method)
				if req.Method == http.MethodGet {
					require.Equal(t, target, req.URL.String())
					require.Empty(t, req.Header.Get("Authorization"))
					if tc.direct == -1 {
						return nil, errors.New("private connection detail")
					}
					resp := fetchResponse(tc.direct, "<p>direct</p>")
					resp.Header.Set("Content-Type", "text/html")
					return resp, nil
				}
				defer req.Body.Close()
				require.Equal(t, "https://proxy.example/private/v1/tools/fetch", req.URL.String())
				switch tc.name {
				case "transport error":
					return nil, errors.New("private: test-key")
				case "transport timeout":
					return nil, context.DeadlineExceeded
				case "read timeout":
					return &http.Response{StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))}, nil
				case "cancelled parent":
					cancel()
				}
				return fetchResponse(tc.status, "private response"), nil
			})}
			route := webFetchRoute{target: target, via: newDeepSeekFetcher(client, "https://proxy.example/private", "test-key")}
			body, note, err := route.fetch(ctx, client)
			require.Nil(t, client.CheckRedirect)
			if tc.direct == 0 {
				require.Equal(t, []string{"POST"}, methods)
			} else {
				require.Equal(t, []string{"POST", "GET"}, methods)
			}
			if tc.direct == 200 {
				require.NoError(t, err)
				require.Equal(t, "direct", body)
				require.Contains(t, note, "Fetched directly instead")
				require.Contains(t, note, tc.want)
				require.NotContains(t, note, "private")
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, body)
			require.Empty(t, note)
			if tc.direct != 0 {
				require.ErrorContains(t, err, "direct fallback:")
				if tc.direct > 0 {
					require.ErrorContains(t, err, fetchStatusError(tc.direct).Error())
				}
			}
			for _, secret := range []string{"private", "sensitive", "test-key", "<p>"} {
				require.NotContains(t, err.Error(), secret)
			}
		})
	}
}
