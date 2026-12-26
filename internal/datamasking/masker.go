package datamasking

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/tidwall/gjson"
)

type mapping struct {
	token      string
	standalone bool
}

type Masker struct {
	tokens  map[string]mapping
	spans   map[field][]span
	err     error
	pending []string
	sent    map[string]string
}

func (m *Masker) detect(ctx context.Context) error {
	for f := range m.spans {
		hits, err := f.detect(ctx)
		if err != nil {
			return err
		}
		m.record(f, hits)
	}
	return nil
}

func (m *Masker) record(f field, hits []span) {
	m.spans[f] = hits
	for _, hit := range hits {
		m.replace(f.value[hit.start:hit.end])
	}
}

const minEchoBytes = 6

// NOTE: A known webhook may contain a separately detected query parameter.
func (m *Masker) includeEchoes(ctx context.Context) error {
	byPrefix := make(map[string][]string)
	var initials byteSet
	for value, entry := range m.tokens {
		if entry.standalone {
			continue
		}
		standalone, err := m.standalone(ctx, value, entry.token != "")
		if err != nil {
			return err
		}
		if standalone {
			entry.standalone = true
			m.tokens[value] = entry
			continue
		}
		initials[value[0]] = true
		prefix := value[:minEchoBytes]
		byPrefix[prefix] = append(byPrefix[prefix], value)
	}
	if len(byPrefix) == 0 {
		return nil
	}
	for f, hits := range m.spans {
		originalCount := len(hits)
		for i := 0; i+minEchoBytes <= len(f.value); i++ {
			if !initials[f.value[i]] {
				continue
			}
			var longest int
			for _, v := range byPrefix[f.value[i:i+minEchoBytes]] {
				if len(v) > longest && strings.HasPrefix(f.value[i:], v) {
					longest = len(v)
				}
			}
			if longest > 0 {
				hits = append(hits, span{i, i + longest})
				i += longest - 1
			}
		}
		if len(hits) == originalCount {
			continue
		}
		m.record(f, merge(hits))
	}
	return nil
}

func (m *Masker) standalone(ctx context.Context, value string, persisted bool) (bool, error) {
	// NOTE: Avoid replacing short values or localhost in unrelated text.
	if len(value) < minEchoBytes || allowed(value) {
		return true, nil
	}
	f := field{value: value}
	hits, ok := m.spans[f]
	if ok {
		return coversValue(hits, value), nil
	}
	// NOTE: Older sessions lack flags. Recheck local rules only.
	if persisted {
		hits = merge(matches(value))
	} else {
		var err error
		hits, err = f.detect(ctx)
		if err != nil {
			return false, err
		}
	}
	return coversValue(hits, value), nil
}

func (m *Masker) replace(value string) string {
	entry, ok := m.tokens[value]
	if m.sent == nil {
		if !ok {
			m.tokens[value] = mapping{}
			m.pending = append(m.pending, value)
		}
		return value
	}
	m.sent[entry.token] = value
	return entry.token
}

func (m *Masker) Text(s string) string {
	if s == "" {
		return s
	}
	if trimmed := strings.TrimSpace(s); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return m.JSON(s)
	}
	return m.maskField("", s)
}

func sensitiveJSONKey(name string) bool {
	return name != "" && (sensitiveKey.MatchString(name) || credentialSuffix.MatchString(name))
}

func (m *Masker) maskField(name, s string) string {
	if s == "" {
		return s
	}
	if sensitiveJSONKey(name) {
		return m.replace(s)
	}
	f := field{name: name, value: s}
	if m.sent == nil {
		m.spans[f] = nil
		return s
	}
	hits := m.spans[f]
	if len(hits) == 0 {
		return s
	}
	if coversValue(hits, s) {
		return m.replace(s)
	}
	var out strings.Builder
	out.Grow(len(s))
	pos := 0
	for _, hit := range hits {
		out.WriteString(s[pos:hit.start])
		out.WriteString(m.replace(s[hit.start:hit.end]))
		pos = hit.end
	}
	out.WriteString(s[pos:])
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
		return m.maskField("", s)
	}
	out, err := transformJSON(s, m.maskField)
	if err != nil {
		m.err = err
	}
	return out
}

func (m *Masker) RestoreJSON(s string) string {
	if !strings.Contains(s, prefix) && !strings.Contains(s, `\u`) || !json.Valid([]byte(s)) {
		return s
	}
	// NOTE: Model output can nest markers deeper than the masking limit.
	var stream JSONStream
	return stream.Restore(m, s) + stream.Flush()
}

const maxJSONDepth = 64

// NOTE: Splice only changed string values to preserve key order and numbers.
func transformJSON(s string, transform func(string, string) string) (string, error) {
	var out strings.Builder
	pos := 0
	var walk func(string, gjson.Result, int) bool
	walk = func(name string, v gjson.Result, depth int) bool {
		if depth > maxJSONDepth {
			return false
		}
		switch v.Type {
		case gjson.JSON:
			// NOTE: Nested keys may not identify the credential.
			inherit := v.IsArray() || sensitiveJSONKey(name)
			ok := true
			v.ForEach(func(key, child gjson.Result) bool {
				childName := key.Str
				if inherit {
					childName = name
				}
				ok = walk(childName, child, depth+1)
				return ok
			})
			return ok
		case gjson.String:
			if next := transform(name, v.Str); next != v.Str {
				encoded, _ := json.Marshal(next)
				out.WriteString(s[pos:v.Index])
				out.Write(encoded)
				pos = v.Index + len(v.Raw)
			}
		}
		return true
	}
	if !walk("", gjson.Parse(s), 0) {
		return s, errors.New("data masking: JSON nesting depth exceeds limit")
	}
	if pos == 0 {
		return s, nil
	}
	out.WriteString(s[pos:])
	return out.String(), nil
}
