package tools

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/template"
	"unicode/utf8"

	"charm.land/fantasy"
	"golang.org/x/net/idna"

	"github.com/NaturalSelect/angela/internal/browserhttp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

//go:embed web_fetch.md.tpl
var webFetchDescriptionTmpl []byte

var webFetchDescriptionTpl = template.Must(
	template.New("webFetchDescription").
		Parse(string(webFetchDescriptionTmpl)),
)

type webFetchTool struct {
	fantasy.AgentTool
	remote *deepSeekFetcher
}

func NewWebFetchTool(scratchDir string, client *http.Client, cfg config.ToolWebFetch) fantasy.AgentTool {
	if client == nil {
		client = browserhttp.NewClient(browserhttp.Options{})
	}
	t := &webFetchTool{}
	baseURL, key, enabled := cfg.DeepSeek()
	if enabled {
		t.remote = newDeepSeekFetcher(client, baseURL, key)
	}
	description := renderTemplate(webFetchDescriptionTpl, struct {
		GhAvailable bool
		DeepSeek    bool
	}{GhAvailable: ghAvailable, DeepSeek: enabled})
	t.AgentTool = NewParallelTool(toolnames.WebFetch, description,
		func(ctx context.Context, params WebFetchParams, call fantasy.ToolCall) Result {
			if params.URL == "" {
				return Fail("url is required")
			}
			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return Fail("session ID is required for creating a new file")
			}
			route, err := t.routeFor(params.URL)
			if err != nil {
				return Fail(err.Error())
			}
			content, note, err := route.fetch(ctx, client)
			if err != nil {
				return FailErr("Failed to fetch URL", err)
			}
			return webFetchResult(scratchDir, sessionID, displayFetchURL(route.target), content, note)
		})
	return t
}

type webFetchRoute struct {
	target string
	via    *deepSeekFetcher
}

// NOTE: Approval and execution must agree without resolving DNS or reloading config.
func (t *webFetchTool) routeFor(raw string) (webFetchRoute, error) {
	route := webFetchRoute{target: raw}
	if t.remote == nil {
		return route, nil
	}
	route.target, _, _ = strings.Cut(raw, "#")
	u, err := url.Parse(route.target)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return webFetchRoute{}, errors.New("expected an HTTP or HTTPS URL with a host")
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return webFetchRoute{}, errors.New("invalid URL port")
		}
	}
	if utf8.RuneCountInString(route.target) > 8192 {
		return webFetchRoute{}, errors.New("DeepSeek Fetch URL exceeds 8192 characters")
	}
	public, err := publicFetchHost(u)
	if err != nil {
		return webFetchRoute{}, err
	}
	if u.User == nil && public {
		route.via = t.remote
	}
	return route, nil
}

var nonPublicFetchRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("3fff::/20"),
}

var globalFetchIPv6 = netip.MustParsePrefix("2000::/3")

func publicFetchHost(u *url.URL) (bool, error) {
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if strings.HasPrefix(u.Host, "[") != ip.Is6() {
			return false, errors.New("invalid IP literal")
		}
		ip = ip.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || (ip.Is6() && !globalFetchIPv6.Contains(ip)) {
			return false, nil
		}
		for _, prefix := range nonPublicFetchRanges {
			if prefix.Contains(ip) {
				return false, nil
			}
		}
		return true, nil
	}
	name, err := idna.Lookup.ToASCII(host)
	if strings.HasPrefix(u.Host, "[") || name == "" || strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return false, errors.New("invalid URL host")
	}
	name = strings.TrimSuffix(name, ".")
	if !strings.Contains(name, ".") || name == "home.arpa" || strings.Contains(name, "_") {
		return false, nil
	}
	if err != nil {
		return false, errors.New("invalid URL host")
	}
	for _, suffix := range []string{".localhost", ".local", ".localdomain", ".lan", ".internal", ".intranet", ".home", ".home.arpa", ".corp", ".private"} {
		if strings.HasSuffix(name, suffix) {
			return false, nil
		}
	}
	// NOTE: Other URL parsers may interpret shortened or hex IPv4 as local.
	last := name[strings.LastIndexByte(name, '.')+1:]
	_, err = strconv.ParseUint(last, 0, 32)
	return err != nil, nil
}

func displayFetchURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "invalid URL"
	}
	if u.User != nil {
		u.User = nil
		return u.String()
	}
	return raw
}

func (r webFetchRoute) fetch(ctx context.Context, client *http.Client) (content, note string, err error) {
	if r.via == nil {
		content, err = FetchURLAndConvert(ctx, client, r.target)
		return content, "", err
	}
	content, err = r.via.fetch(ctx, r.target)
	if err == nil {
		return content, "", nil
	}
	if !shouldFallbackToDirect(ctx, err) {
		return "", "", fmt.Errorf("DeepSeek Fetch: %w", err)
	}
	direct, directErr := FetchURLAndConvert(ctx, r.via.client, r.target)
	if directErr != nil {
		return "", "", fmt.Errorf("DeepSeek Fetch: %v; direct fallback: %w", err, directErr)
	}
	return direct, fmt.Sprintf("DeepSeek Fetch failed (%s). Fetched directly instead.\n", err), nil
}

func webFetchResult(scratchDir, sessionID, target, content, note string) Result {
	if len(content) <= LargeContentThreshold {
		return Ok(fmt.Sprintf("%sFetched content from %s:\n\n%s", note, target, content))
	}
	sessionScratchDir, err := SessionScratchDir(scratchDir, sessionID)
	if err != nil {
		return Fail(err.Error())
	}
	if err := os.MkdirAll(sessionScratchDir, 0o700); err != nil {
		return FailErr("Failed to create scratch directory", err)
	}
	tempFile, err := os.CreateTemp(sessionScratchDir, "page-*.md")
	if err != nil {
		return FailErr("Failed to create temporary file", err)
	}
	if _, err := tempFile.WriteString(content); err != nil {
		_ = tempFile.Close()
		return FailErr("Failed to write content to file", err)
	}
	if err := tempFile.Close(); err != nil {
		return FailErr("Failed to close temporary file", err)
	}
	return Ok(fmt.Sprintf("%sFetched content from %s (large page)\n\nContent saved to: %s\n\nUse the read and grep tools to analyze this file.", note, target, tempFile.Name()))
}
