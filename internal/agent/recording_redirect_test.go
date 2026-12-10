package agent

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// rewriteTransport sends the requests for one base URL to another while the
// caller keeps seeing the first. The cassette recorder stores the URL it is
// handed and matches on it when replaying, so redirecting underneath the
// recorder is what lets a recording use any gateway and still produce
// cassettes that replay everywhere.
type rewriteTransport struct {
	from *url.URL
	to   *url.URL
	next http.RoundTripper
}

func (t rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rest, ok := strings.CutPrefix(req.URL.Path, strings.TrimRight(t.from.Path, "/"))
	if req.URL.Host != t.from.Host || !ok {
		return t.next.RoundTrip(req)
	}

	req = req.Clone(req.Context())
	req.URL.Scheme = t.to.Scheme
	req.URL.Host = t.to.Host
	req.URL.Path = strings.TrimRight(t.to.Path, "/") + rest
	req.URL.RawPath = ""
	req.Host = t.to.Host
	return t.next.RoundTrip(req)
}

// redirectRecordingTraffic points the live calls of a recording run at the
// gateway named by ANGELA_TEST_RECORD_BASE_URL, which stands in for
// recordedBaseURL. Replays never reach the network, so they ignore it.
// NOTE: The cassette recorder takes http.DefaultTransport when it is created, so this has to run before any recorder exists.
func redirectRecordingTraffic() error {
	raw := os.Getenv("ANGELA_TEST_RECORD_BASE_URL")
	if raw == "" {
		return nil
	}
	to, err := url.Parse(raw)
	if err != nil || to.Scheme == "" || to.Host == "" {
		return fmt.Errorf("ANGELA_TEST_RECORD_BASE_URL %q is not an absolute URL", raw)
	}
	from, err := url.Parse(recordedBaseURL)
	if err != nil {
		return err
	}
	http.DefaultTransport = rewriteTransport{from: from, to: to, next: http.DefaultTransport}
	return nil
}
