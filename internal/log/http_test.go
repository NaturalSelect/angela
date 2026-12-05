package log

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHTTPRoundTripLogger(t *testing.T) {
	// Create a test server that returns a 500 error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Custom-Header", "test-value")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error": "Internal server error", "code": 500}`))
	}))
	defer server.Close()

	// Create HTTP client with logging
	client := NewHTTPClient()

	// Make a request
	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		server.URL,
		strings.NewReader(`{"test": "data"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret-token")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Verify response
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("Expected status code 500, got %d", resp.StatusCode)
	}
}

func TestFormatHeaders(t *testing.T) {
	headers := http.Header{
		"Content-Type":  []string{"application/json"},
		"Authorization": []string{"Bearer secret-token"},
		"X-API-Key":     []string{"api-key-123"},
		"User-Agent":    []string{"test-agent"},
	}

	formatted := formatHeaders(headers)

	// Check that sensitive headers are redacted
	if formatted["Authorization"][0] != "[REDACTED]" {
		t.Error("Authorization header should be redacted")
	}
	if formatted["X-API-Key"][0] != "[REDACTED]" {
		t.Error("X-API-Key header should be redacted")
	}

	// Check that non-sensitive headers are preserved
	if formatted["Content-Type"][0] != "application/json" {
		t.Error("Content-Type header should be preserved")
	}
	if formatted["User-Agent"][0] != "test-agent" {
		t.Error("User-Agent header should be preserved")
	}
}

// TestHTTPRoundTripLoggerSummarizesEncodedBody is not parallel because it
// swaps the default logger.
func TestHTTPRoundTripLoggerSummarizesEncodedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	send := func(body, encoding string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(body))
		require.NoError(t, err)
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		resp, err := NewHTTPClient().Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	payload := "\x1f\x8bsecret-binary-payload"
	send(payload, "gzip")
	require.Contains(t, logs.String(), fmt.Sprintf("<%d bytes, Content-Encoding: gzip>", len(payload)))
	require.NotContains(t, logs.String(), "secret-binary-payload")

	logs.Reset()
	send(`{"plain":"body"}`, "")
	require.Contains(t, logs.String(), `plain`)
	require.NotContains(t, logs.String(), "Content-Encoding")
}

// TestHTTPRoundTripLoggerPassesAnUpgradedConnectionThrough is not parallel
// because it swaps the default logger.
func TestHTTPRoundTripLoggerPassesAnUpgradedConnectionThrough(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		go func() {
			<-release
			conn.Close()
		}()
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nX-Handshake: seen\r\n\r\n"))
		_, _ = io.Copy(conn, rw)
	}))
	defer server.Close()

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")

	status, body := doInBackground(t, req)
	require.Equal(t, http.StatusSwitchingProtocols, status)

	stream, ok := body.(io.ReadWriteCloser)
	require.True(t, ok, "The upgraded body must stay writable, got %T", body)
	_, err = stream.Write([]byte("ping"))
	require.NoError(t, err)
	echo := make([]byte, len("ping"))
	_, err = io.ReadFull(stream, echo)
	require.NoError(t, err)
	require.Equal(t, "ping", string(echo))

	require.Contains(t, logs.String(), "status_code=101")
	require.Contains(t, logs.String(), "X-Handshake")
}

// TestHTTPRoundTripLoggerStreamsTheResponseBody is not parallel because it
// swaps the default logger.
func TestHTTPRoundTripLoggerStreamsTheResponseBody(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: last\n\n")
	}))
	t.Cleanup(server.Close)
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseServer)

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	status, body := doInBackground(t, req)
	require.Equal(t, http.StatusOK, status)

	first := make([]byte, len("data: first\n\n"))
	_, err = io.ReadFull(body, first)
	require.NoError(t, err)
	require.Equal(t, "data: first\n\n", string(first))
	require.Contains(t, logs.String(), "status_code=200", "The headers should be logged without waiting for the body")
	require.NotContains(t, logs.String(), "data: first", "The body is logged once the caller is done with it")

	releaseServer()
	rest, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, "data: last\n\n", string(rest))
	require.NoError(t, body.Close())

	require.Contains(t, logs.String(), "data: first")
	require.Contains(t, logs.String(), "data: last")
}

// doInBackground sends req through the logging client and returns the
// status and body once the headers arrive, failing the test if they do not. A
// reply held back until its body ends would otherwise hang the test.
// NOTE: The sending goroutine keeps the response and closes its body when the test ends.
func doInBackground(t *testing.T, req *http.Request) (status int, body io.ReadCloser) {
	t.Helper()

	responses := make(chan *http.Response, 1)
	failures := make(chan error, 1)
	finished := make(chan struct{})
	t.Cleanup(func() { close(finished) })
	go func() {
		resp, err := NewHTTPClient().Do(req)
		if err != nil {
			failures <- err
			return
		}
		defer resp.Body.Close()
		responses <- resp
		<-finished
	}()

	select {
	case resp := <-responses:
		return resp.StatusCode, resp.Body
	case err := <-failures:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("The response never arrived, so the logger is reading its body to the end first")
	}
	return 0, nil
}
