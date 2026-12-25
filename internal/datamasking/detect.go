package datamasking

import (
	"cmp"
	"iter"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

var marker = regexp.MustCompile(`\[~M[A-Za-z0-9_-]{12}\]`)

type rule struct {
	pattern  *regexp.Regexp
	boundary string
}

const (
	digits     = "0123456789"
	identifier = digits + "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-"
)

type byteSet [256]bool

func byteSetOf(chars string) byteSet {
	var set byteSet
	for i := range chars {
		set[chars[i]] = true
	}
	return set
}

func (set *byteSet) runs(s string) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		for i := 0; i < len(s); {
			if !set[s[i]] {
				i++
				continue
			}
			start := i
			for i < len(s) && set[s[i]] {
				i++
			}
			if !yield(start, i) {
				return
			}
		}
	}
}

var (
	identifiers = byteSetOf(identifier)
	numbers     = byteSetOf(digits)
	dotted      = byteSetOf(digits + ".")
	hexColon    = byteSetOf(digits + "abcdefABCDEF:")
	apiToken    = regexp.MustCompile(`^(?:sk-[A-Za-z0-9_-]{16,}|(?:AKIA|ASIA|CAK)[A-Z0-9]{16}|gh[oprsu]_[a-zA-Z0-9]{20,}|github_pat_[a-zA-Z0-9_]{20,}|xox[abprs]-[a-zA-Z0-9-]{10,}|AIza[a-zA-Z0-9_-]{35}|glpat-[a-zA-Z0-9_-]{20,}|hf_[a-zA-Z0-9]{20,})$`)
	idCard      = regexp.MustCompile(`^[1-9]\d{5}(19|20)\d\d(0[1-9]|1[012])(0[1-9]|[12]\d|3[01])\d{3}[\dXx]$`)
	connection  = regexp.MustCompile("^(?:postgres(?:ql)?|mariadb|mysql|mongodb(?:\\+srv)?|rediss?|amqps?|sqlserver|mssql)://[^\\s\"'`<>]+")
)

var rules = []rule{
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----[\s\S]*?-----END [A-Z0-9 ]+-----`), ""},
	{regexp.MustCompile(`Asia/(Shanghai|Hong_Kong|Tokyo|Taipei|Singapore)`), identifier + "/"},
	{regexp.MustCompile(`zh[-_]CN|zh-Hans`), identifier + "/"},
	{regexp.MustCompile(`eyJ[\w-]{10,}\.[\w-]{10,}\.[\w-]{10,}`), identifier},
	{marker, ""},
}

type span struct{ start, end int }

func coversValue(hits []span, value string) bool {
	return len(hits) == 1 && hits[0] == (span{0, len(value)})
}

func allowed(v string) bool {
	switch v {
	case "localhost", "127.0.0.1", "0.0.0.0", "::1":
		return true
	}
	return false
}

func matches(s string) []span {
	hits := credentialHits(s)
	for _, r := range rules {
		for _, loc := range r.pattern.FindAllStringIndex(s, -1) {
			i, j := loc[0], loc[1]
			if i > 0 && strings.IndexByte(r.boundary, s[i-1]) >= 0 || j < len(s) && strings.IndexByte(r.boundary, s[j]) >= 0 {
				continue
			}
			hits = append(hits, span{i, j})
		}
	}
	for pos := 0; pos < len(s); {
		i := strings.Index(s[pos:], "://")
		if i < 0 {
			break
		}
		start := pos + i
		pos = start + len("://")
		for start > 0 && (s[start-1] >= 'a' && s[start-1] <= 'z' || s[start-1] == '+') {
			start--
		}
		if v := connection.FindString(s[start:]); v != "" {
			pos = start + len(v)
			hits = append(hits, span{start, pos})
		}
	}
	for i, j := range identifiers.runs(s) {
		if j-i >= 15 && apiToken.MatchString(s[i:j]) {
			hits = append(hits, span{i, j})
		}
	}
	for i, j := range numbers.runs(s) {
		switch j - i {
		case 11:
			if s[i] == '1' && s[i+1] >= '3' {
				hits = append(hits, span{i, j})
			}
		case 17, 18:
			end := i + 18
			if end <= len(s) && (end == len(s) || !numbers[s[end]]) && idCard.MatchString(s[i:end]) {
				hits = append(hits, span{i, end})
			}
		}
	}
	if strings.Contains(s, ".") {
		for i, j := range dotted.runs(s) {
			// NOTE: Sentence-ending dots aren't part of an address.
			v := strings.Trim(s[i:j], ".")
			if len(v) >= 7 && len(v) <= 15 && strings.Count(v, ".") == 3 && validAddress(v) {
				start := i + strings.Index(s[i:j], v)
				hits = append(hits, span{start, start + len(v)})
			}
		}
	}
	if strings.Contains(s, ":") {
		for i, j := range hexColon.runs(s) {
			v := s[i:j]
			if len(v) <= 39 && (strings.Contains(v, "::") || strings.Count(v, ":") == 7) && validAddress(v) {
				hits = append(hits, span{i, j})
			}
		}
	}
	return hits
}

func validAddress(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil && !allowed(s)
}

func merge(hits []span) []span {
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
