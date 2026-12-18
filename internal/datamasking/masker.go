package datamasking

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
)

type mapping struct {
	token      string
	standalone bool
}

type Masker struct {
	tokens    map[string]mapping
	spans     map[string][]span
	pending   []string
	sent      map[string]string
	bare      *strings.Replacer
	originals map[string]string
}

func (m *Masker) prepare() {
	m.originals = make(map[string]string)
	var bare []string
	for value, entry := range m.tokens {
		// NOTE: Older rows predate the standalone classification.
		if !entry.standalone && !matchesStandalone(value) {
			m.originals[entry.token] = value
			bare = append(bare, value)
		}
	}
	slices.SortFunc(bare, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	var pairs []string
	for _, value := range bare {
		pairs = append(pairs, value, m.tokens[value].token)
	}
	if len(pairs) > 0 {
		m.bare = strings.NewReplacer(pairs...)
	}
}

func matchesStandalone(value string) bool {
	hits := matches(value)
	return len(hits) == 1 && hits[0] == (span{0, len(value)})
}

func (m *Masker) replace(value string) string {
	entry, ok := m.tokens[value]
	if m.originals == nil {
		if !ok {
			m.tokens[value] = mapping{}
			m.pending = append(m.pending, value)
		}
		return value
	}
	m.sent[entry.token] = value
	return entry.token
}

func (m *Masker) gap(s string) string {
	if m.bare == nil || s == "" {
		return s
	}
	out := m.bare.Replace(s)
	if out != s {
		for _, token := range marker.FindAllString(out, -1) {
			m.sent[token] = m.originals[token]
		}
	}
	return out
}

func (m *Masker) Text(s string) string {
	if s == "" {
		return s
	}
	if trimmed := strings.TrimSpace(s); (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(s)) {
		return m.JSON(s)
	}
	return m.maskString(s)
}

func (m *Masker) maskString(s string) string {
	hits, ok := m.spans[s]
	if !ok {
		hits = matches(s)
		if m.originals == nil {
			m.spans[s] = hits
		}
	}
	if m.originals == nil {
		for _, hit := range hits {
			m.replace(s[hit.start:hit.end])
		}
		return s
	}
	if len(hits) == 0 {
		return m.gap(s)
	}
	var out strings.Builder
	pos := 0
	for _, hit := range hits {
		out.WriteString(m.gap(s[pos:hit.start]))
		out.WriteString(m.replace(s[hit.start:hit.end]))
		pos = hit.end
	}
	out.WriteString(m.gap(s[pos:]))
	return out.String()
}

func (m *Masker) RestoreText(s string) string {
	if !strings.Contains(s, prefix) {
		return s
	}
	return marker.ReplaceAllStringFunc(s, func(token string) string {
		if original, ok := m.sent[token]; ok {
			return original
		}
		return token
	})
}

func SplitPending(s string) (string, string) {
	i := strings.LastIndexByte(s, '[')
	if i >= 0 && len(s)-i < len(prefix)+encodedLen+1 {
		tail := s[i:]
		if strings.HasPrefix(prefix, tail) || strings.HasPrefix(tail, prefix) && strings.Trim(tail[len(prefix):], identifier) == "" {
			return s[:i], tail
		}
	}
	return s, ""
}

func (m *Masker) JSON(s string) string {
	if !json.Valid([]byte(s)) {
		return m.maskString(s)
	}
	return transformJSON(s, func(key, value string) string {
		if sensitiveKey.MatchString(key) && len(value) >= 6 && !allowed(value) {
			return m.replace(value)
		}
		return m.maskString(value)
	})
}

func (m *Masker) RestoreJSON(s string) string {
	if !strings.Contains(s, prefix) && !strings.Contains(s, `\u`) || !json.Valid([]byte(s)) {
		return s
	}
	return transformJSON(s, func(_, value string) string { return m.RestoreText(value) })
}

// NOTE: Splice only changed string values to preserve key order and numbers.
func transformJSON(s string, transform func(string, string) string) string {
	var out strings.Builder
	pos := 0
	var walk func(gjson.Result, gjson.Result) bool
	walk = func(key, v gjson.Result) bool {
		if v.Type == gjson.JSON {
			v.ForEach(walk)
		} else if v.Type == gjson.String {
			if next := transform(key.Str, v.Str); next != v.Str {
				encoded, _ := json.Marshal(next)
				out.WriteString(s[pos:v.Index])
				out.Write(encoded)
				pos = v.Index + len(v.Raw)
			}
		}
		return true
	}
	walk(gjson.Result{}, gjson.Parse(s))
	if pos == 0 {
		return s
	}
	out.WriteString(s[pos:])
	return out.String()
}
