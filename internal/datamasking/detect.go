package datamasking

import (
	"cmp"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

const label = `(?i:password|passwd|pwd|secret|api_?key|secret_key|access_token)`

var (
	sensitiveKey = regexp.MustCompile(label + `$`)
	ipv4         = regexp.MustCompile(`(?:\d{1,3}\.){3}\d{1,3}`)
	marker       = regexp.MustCompile(`\[~M[A-Za-z0-9_-]{12}\]`)
)

type rule struct {
	pattern  *regexp.Regexp
	boundary string
}

const (
	digits     = "0123456789"
	identifier = digits + "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-"
	hexColon   = digits + "abcdefABCDEF:"
)

var rules = []rule{
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----[\s\S]*?-----END [A-Z0-9 ]+-----`), ""},
	{regexp.MustCompile(`Asia/(Shanghai|Hong_Kong|Tokyo|Taipei|Singapore)`), identifier + "/"},
	{regexp.MustCompile(`zh[-_]CN|zh-Hans`), identifier + "/"},
	{regexp.MustCompile("(?:postgres(?:ql)?|mariadb|mysql|mongodb(?:\\+srv)?|rediss?|amqps?|sqlserver|mssql)://[^\\s\"'`<>]+"), ""},
	{regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}|A(KIA|SIA)[A-Z0-9]{16}|gh[oprsu]_[a-zA-Z0-9]{20,}|github_pat_[a-zA-Z0-9_]{20,}|xox[abprs]-[a-zA-Z0-9-]{10,}|AIza[a-zA-Z0-9_-]{35}|glpat-[a-zA-Z0-9_-]{20,}|hf_[a-zA-Z0-9]{20,}`), identifier},
	{regexp.MustCompile(`eyJ[\w-]{10,}\.[\w-]{10,}\.[\w-]{10,}`), identifier},
	{regexp.MustCompile(`(?i)\bBearer\s+(?P<value>[\w.~+/=-]{16,})`), ""},
	{regexp.MustCompile(label + `["']?\s*[:=]\s*["']?(?P<value>[^\s"',;{}]{6,})`), ""},
	{regexp.MustCompile(`[1-9]\d{5}(19|20)\d\d(0[1-9]|1[012])(0[1-9]|[12]\d|3[01])\d{3}[\dXx]`), digits},
	{regexp.MustCompile(`1[3-9]\d{9}`), digits},
	{ipv4, digits},
	{regexp.MustCompile(`[[:xdigit:]]{0,4}:[[:xdigit:]:]*:[[:xdigit:]:]*`), hexColon},
	{marker, ""},
}

type span struct{ start, end int }

func allowed(v string) bool {
	switch v {
	case "localhost", "127.0.0.1", "0.0.0.0", "::1":
		return true
	}
	return false
}

func matches(s string) []span {
	var hits []span
	for _, r := range rules {
		group := max(0, r.pattern.SubexpIndex("value")) * 2
		for _, loc := range r.pattern.FindAllStringSubmatchIndex(s, -1) {
			i, j := loc[group], loc[group+1]
			if i > 0 && strings.IndexByte(r.boundary, s[i-1]) >= 0 || j < len(s) && strings.IndexByte(r.boundary, s[j]) >= 0 || allowed(s[i:j]) {
				continue
			}
			if r.pattern == ipv4 {
				// NOTE: A sentence-ending dot is not another octet.
				if i >= 2 && s[i-1] == '.' && strings.IndexByte(digits, s[i-2]) >= 0 ||
					j+1 < len(s) && s[j] == '.' && strings.IndexByte(digits, s[j+1]) >= 0 {
					continue
				}
			}
			if r.pattern == ipv4 || r.boundary == hexColon {
				if _, err := netip.ParseAddr(s[i:j]); err != nil {
					continue
				}
			}
			hits = append(hits, span{i, j})
		}
	}
	// NOTE: A nested match must not expose the rest of a connection string.
	slices.SortFunc(hits, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	merged := hits[:0]
	for _, hit := range hits {
		if n := len(merged); n > 0 && hit.start < merged[n-1].end {
			merged[n-1].end = max(merged[n-1].end, hit.end)
		} else {
			merged = append(merged, hit)
		}
	}
	return merged
}
