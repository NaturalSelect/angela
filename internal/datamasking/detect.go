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
	{regexp.MustCompile(`(?:\d{1,3}\.){3}\d{1,3}`), digits + "."},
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
			if r.boundary == digits+"." || r.boundary == hexColon {
				if _, err := netip.ParseAddr(s[i:j]); err != nil {
					continue
				}
			}
			// NOTE: Earlier rules win, including over lower-priority enclosing hits.
			k, _ := slices.BinarySearchFunc(hits, i, func(h span, x int) int { return cmp.Compare(h.start, x) })
			if r.pattern == marker {
				// NOTE: A literal marker inside a secret must not expose its edges.
				if k > 0 && hits[k-1].end > i {
					k--
				}
				end := k
				for end < len(hits) && hits[end].start < j {
					i = min(i, hits[end].start)
					j = max(j, hits[end].end)
					end++
				}
				hits = slices.Replace(hits, k, end, span{i, j})
				continue
			}
			if k > 0 && hits[k-1].end > i || k < len(hits) && hits[k].start < j {
				continue
			}
			hits = slices.Insert(hits, k, span{i, j})
		}
	}
	return hits
}
