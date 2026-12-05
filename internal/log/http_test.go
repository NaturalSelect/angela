package log

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestNewIdleTimeoutClient(t *testing.T) {
	t.Parallel()

	client := NewIdleTimeoutClient()
	require.NotNil(t, client)
	require.IsType(t, &http.Transport{}, client.Transport)
}

// stubRoundTripper is a minimal http.RoundTripper used only to swap out
// http.DefaultTransport for a type that isn't *http.Transport; its
// RoundTrip is never actually invoked in the test below.
type stubRoundTripper struct{}

func (stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, nil
}

// TestNewIdleTimeoutTransport_FallsBackWhenDefaultTransportIsNotHTTPTransport
// covers the !ok branch: when http.DefaultTransport isn't a
// *http.Transport, NewIdleTimeoutTransport must return it unchanged
// rather than panicking on the failed type assertion. Not parallel:
// it temporarily swaps the process-wide http.DefaultTransport, and
// restores it before returning so no other test observes the swap.
func TestNewIdleTimeoutTransport_FallsBackWhenDefaultTransportIsNotHTTPTransport(t *testing.T) {
	orig := http.DefaultTransport
	fake := stubRoundTripper{}
	http.DefaultTransport = fake
	got := NewIdleTimeoutTransport()
	http.DefaultTransport = orig

	require.Equal(t, fake, got, "the !ok fallback must return http.DefaultTransport unchanged")
}

// TestIdleTimeoutConn_ReadPropagatesSetReadDeadlineError covers Read's
// SetReadDeadline error path: an already-closed underlying connection
// makes SetReadDeadline fail, and that error must propagate from Read
// rather than falling through to Conn.Read.
func TestIdleTimeoutConn_ReadPropagatesSetReadDeadlineError(t *testing.T) {
	t.Parallel()
	clientConn, serverConn := net.Pipe()
	require.NoError(t, clientConn.Close())
	t.Cleanup(func() { serverConn.Close() })

	conn := &idleTimeoutConn{Conn: clientConn, timeout: time.Second}
	_, err := conn.Read(make([]byte, 16))
	require.Error(t, err)
}

func TestIdleTimeoutConn_TimesOutWhenNoBytesArrive(t *testing.T) {
	t.Parallel()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		clientConn.Close()
		serverConn.Close()
	})

	conn := &idleTimeoutConn{Conn: clientConn, timeout: 50 * time.Millisecond}

	start := time.Now()
	_, err := conn.Read(make([]byte, 16))
	elapsed := time.Since(start)

	require.Error(t, err)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout(), "expected a timeout error, got %v", err)
	require.Less(t, elapsed, time.Second, "an idle read must time out quickly, not hang")
}

func TestIdleTimeoutConn_PingResetsDeadline(t *testing.T) {
	t.Parallel()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		clientConn.Close()
		serverConn.Close()
	})

	conn := &idleTimeoutConn{Conn: clientConn, timeout: 80 * time.Millisecond}

	// Simulate an upstream that sends a keep-alive ping every 40ms, shorter
	// than the idle timeout, so surviving the loop below requires the
	// deadline to actually reset on each read rather than staying fixed at
	// the first call's start time.
	stopPings := make(chan struct{})
	go func() {
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if _, err := serverConn.Write([]byte("x")); err != nil {
					return
				}
			case <-stopPings:
				return
			}
		}
	}()

	buf := make([]byte, 16)
	deadline := time.Now().Add(300 * time.Millisecond)
	reads := 0
	for time.Now().Before(deadline) {
		_, err := conn.Read(buf)
		require.NoError(t, err, "a ping arriving before the deadline must reset it, not time it out")
		reads++
	}
	close(stopPings)
	require.Greater(t, reads, 1, "expected multiple pings to be read without a timeout")

	// Once pings stop, the connection must still be recognized as dead.
	_, err := conn.Read(buf)
	require.Error(t, err)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout(), "expected a timeout error, got %v", err)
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

	type outcome struct {
		resp *http.Response
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := NewHTTPClient().Do(req)
		done <- outcome{resp, err}
	}()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("The upgrade response never arrived, so its live connection is being read to the end")
	}
	require.NoError(t, got.err)
	t.Cleanup(func() { got.resp.Body.Close() })
	require.Equal(t, http.StatusSwitchingProtocols, got.resp.StatusCode)

	stream, ok := got.resp.Body.(io.ReadWriteCloser)
	require.True(t, ok, "The upgraded body must stay writable, got %T", got.resp.Body)
	_, err = stream.Write([]byte("ping"))
	require.NoError(t, err)
	echo := make([]byte, len("ping"))
	_, err = io.ReadFull(stream, echo)
	require.NoError(t, err)
	require.Equal(t, "ping", string(echo))

	require.Contains(t, logs.String(), "status_code=101")
	require.Contains(t, logs.String(), "X-Handshake")
}
