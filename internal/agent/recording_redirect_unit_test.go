package agent

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

type captureTransport struct{ got *http.Request }

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.got = req
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

func newRewriteTransport(t *testing.T, to string) (rewriteTransport, *captureTransport) {
	t.Helper()

	from, err := url.Parse(mundusBaseURL)
	require.NoError(t, err)
	target, err := url.Parse(to)
	require.NoError(t, err)
	next := &captureTransport{}
	return rewriteTransport{from: from, to: target, next: next}, next
}

func TestRewriteTransportRedirectsOnlyTheRecordedBaseURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		target   string
		request  string
		wantURL  string
		wantHost string
	}{
		{
			name:     "gateway with its own path",
			target:   "https://gw.example/openai/v1/",
			request:  "https://ai.mundus.cc/v1/chat/completions",
			wantURL:  "https://gw.example/openai/v1/chat/completions",
			wantHost: "gw.example",
		},
		{
			name:     "gateway at the root and a port",
			target:   "http://127.0.0.1:8080",
			request:  "https://ai.mundus.cc/v1/chat/completions",
			wantURL:  "http://127.0.0.1:8080/chat/completions",
			wantHost: "127.0.0.1:8080",
		},
		{
			name:     "query string is kept",
			target:   "https://gw.example/v1",
			request:  "https://ai.mundus.cc/v1/models?limit=5",
			wantURL:  "https://gw.example/v1/models?limit=5",
			wantHost: "gw.example",
		},
		{
			name:     "another host passes through",
			target:   "https://gw.example/v1",
			request:  "https://example.com/v1/chat/completions",
			wantURL:  "https://example.com/v1/chat/completions",
			wantHost: "example.com",
		},
		{
			name:     "the recorded host outside the base path passes through",
			target:   "https://gw.example/v1",
			request:  "https://ai.mundus.cc/other/chat",
			wantURL:  "https://ai.mundus.cc/other/chat",
			wantHost: "ai.mundus.cc",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			transport, next := newRewriteTransport(t, tt.target)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tt.request, http.NoBody)
			require.NoError(t, err)

			resp, err := transport.RoundTrip(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			require.Equal(t, tt.wantURL, next.got.URL.String())
			require.Equal(t, tt.wantHost, next.got.Host)
			require.Equal(t, tt.request, req.URL.String(), "The caller's request must not change")
		})
	}
}
