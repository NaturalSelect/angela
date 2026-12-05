package log

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// NewHTTPClient creates an HTTP client that logs requests and responses at debug level.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Transport: &HTTPRoundTripLogger{Transport: http.DefaultTransport},
	}
}

// HTTPRoundTripLogger is an http.RoundTripper that logs requests and responses.
type HTTPRoundTripLogger struct {
	Transport http.RoundTripper
}

// RoundTrip implements http.RoundTripper interface with logging.
func (h *HTTPRoundTripLogger) RoundTrip(req *http.Request) (*http.Response, error) {
	var err error
	var save io.ReadCloser
	save, req.Body, err = drainBody(req.Body)
	if err != nil {
		slog.Error(
			"HTTP request failed",
			"method", req.Method,
			"url", req.URL,
			"error", err,
		)
		return nil, err
	}

	if slog.Default().Enabled(req.Context(), slog.LevelDebug) {
		slog.Debug(
			"HTTP Request",
			"method", req.Method,
			"url", req.URL,
			"body", requestBodyForLog(req.Header, save),
		)
	}

	start := time.Now()
	resp, err := h.Transport.RoundTrip(req)
	duration := time.Since(start)
	if err != nil {
		slog.Error(
			"HTTP request failed",
			"method", req.Method,
			"url", req.URL,
			"duration_ms", duration.Milliseconds(),
			"error", err,
		)
		return resp, err
	}

	logResponse(req, resp, duration)
	// NOTE: An upgraded body is the live connection and must reach the caller unread.
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.Body != nil && slog.Default().Enabled(req.Context(), slog.LevelDebug) {
		resp.Body = &loggedBody{ReadCloser: resp.Body, req: req}
	}
	return resp, nil
}

// logResponse logs the status and headers of a response at debug level.
func logResponse(req *http.Request, resp *http.Response, duration time.Duration) {
	if !slog.Default().Enabled(req.Context(), slog.LevelDebug) {
		return
	}
	slog.Debug(
		"HTTP Response",
		"status_code", resp.StatusCode,
		"status", resp.Status,
		"headers", formatHeaders(resp.Header),
		"content_length", resp.ContentLength,
		"duration_ms", duration.Milliseconds(),
	)
}

// loggedBody passes the bytes through as they arrive and logs them once the
// caller closes the body.
// NOTE: Reading ahead would hold back a streaming response, so its watchdogs would see no data.
type loggedBody struct {
	io.ReadCloser
	req *http.Request

	mu      sync.Mutex
	seen    bytes.Buffer
	logOnce sync.Once
}

func (b *loggedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	b.seen.Write(p[:n])
	b.mu.Unlock()
	return n, err
}

func (b *loggedBody) Close() error {
	err := b.ReadCloser.Close()
	b.logOnce.Do(b.log)
	return err
}

func (b *loggedBody) log() {
	b.mu.Lock()
	defer b.mu.Unlock()
	slog.Debug(
		"HTTP Response Body",
		"method", b.req.Method,
		"url", b.req.URL,
		"body", bodyToString(io.NopCloser(bytes.NewReader(b.seen.Bytes()))),
	)
}

// requestBodyForLog logs an encoded request body as its size, since the
// compressed bytes are binary and would flood the log.
func requestBodyForLog(header http.Header, body io.ReadCloser) string {
	encoding := header.Get("Content-Encoding")
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return bodyToString(body)
	}
	size, err := io.Copy(io.Discard, body)
	if err != nil {
		slog.Error("Failed to read body", "error", err)
		return ""
	}
	return fmt.Sprintf("<%d bytes, Content-Encoding: %s>", size, encoding)
}

func bodyToString(body io.ReadCloser) string {
	if body == nil {
		return ""
	}
	src, err := io.ReadAll(body)
	if err != nil {
		slog.Error("Failed to read body", "error", err)
		return ""
	}
	var b bytes.Buffer
	if json.Indent(&b, bytes.TrimSpace(src), "", "  ") != nil {
		// not json probably
		return string(src)
	}
	return b.String()
}

// formatHeaders formats HTTP headers for logging, filtering out sensitive information.
func formatHeaders(headers http.Header) map[string][]string {
	filtered := make(map[string][]string)
	for key, values := range headers {
		lowerKey := strings.ToLower(key)
		// Filter out sensitive headers
		if strings.Contains(lowerKey, "authorization") ||
			strings.Contains(lowerKey, "api-key") ||
			strings.Contains(lowerKey, "token") ||
			strings.Contains(lowerKey, "secret") {
			filtered[key] = []string{"[REDACTED]"}
		} else {
			filtered[key] = values
		}
	}
	return filtered
}

func drainBody(b io.ReadCloser) (r1, r2 io.ReadCloser, err error) {
	if b == nil || b == http.NoBody {
		return http.NoBody, http.NoBody, nil
	}
	var buf bytes.Buffer
	if _, err = buf.ReadFrom(b); err != nil {
		return nil, b, err
	}
	if err = b.Close(); err != nil {
		return nil, b, err
	}
	return io.NopCloser(&buf), io.NopCloser(bytes.NewReader(buf.Bytes())), nil
}
