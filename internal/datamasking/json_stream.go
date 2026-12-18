package datamasking

import (
	"encoding/json"
	"strconv"
	"strings"
)

type JSONStream struct {
	containers []byte
	inString   bool
	key        bool
	pending    string
}

// NOTE: Only string values may be restored, never object keys or JSON syntax.
func (s *JSONStream) Restore(m *Masker, delta string) string {
	if len(m.sent) == 0 {
		return delta
	}
	text := s.pending + delta
	var out strings.Builder
	start, i := 0, 0
	for i < len(text) {
		b := text[i]
		if !s.inString {
			s.consumeSyntax(b)
			i++
			continue
		}
		if b == '"' {
			s.inString = false
			i++
			continue
		}
		if !s.key && (b == '[' || b == '\\') {
			token, size, partial := jsonMarker(text[i:])
			if partial {
				break
			}
			if original, ok := m.sent[token]; size > 0 && ok {
				encoded, _ := json.Marshal(original)
				out.WriteString(text[start:i])
				out.Write(encoded[1 : len(encoded)-1])
				i += size
				start = i
				continue
			}
		}
		if b == '\\' {
			if i+1 == len(text) {
				break
			}
			i++
		}
		i++
	}
	s.pending = strings.Clone(text[i:])
	if start == 0 {
		return text[:i]
	}
	out.WriteString(text[start:i])
	return out.String()
}

func (s *JSONStream) consumeSyntax(b byte) {
	n := len(s.containers)
	switch b {
	case '{', '[':
		s.containers = append(s.containers, b)
		s.key = b == '{'
	case '}', ']':
		if n != 0 {
			s.containers = s.containers[:n-1]
		}
	case ',':
		s.key = n > 0 && s.containers[n-1] == '{'
	case ':':
		s.key = false
	case '"':
		s.inString = true
	}
}

func (s *JSONStream) Flush() string {
	tail := s.pending
	s.pending = ""
	return tail
}

// NOTE: A marker byte may arrive as a six-byte JSON Unicode escape.
func jsonMarker(raw string) (token string, size int, partial bool) {
	var decoded [len(prefix) + encodedLen + 1]byte
	for i := range decoded {
		if size == len(raw) {
			return "", 0, true
		}
		b := raw[size]
		size++
		if b == '\\' {
			if size < len(raw) && raw[size] != 'u' {
				return "", 0, false
			}
			if len(raw)-size < 5 {
				return "", 0, true
			}
			v, err := strconv.ParseUint(raw[size+1:size+5], 16, 8)
			if err != nil {
				return "", 0, false
			}
			b = byte(v)
			size += 5
		}
		switch {
		case i < len(prefix):
			if b != prefix[i] {
				return "", 0, false
			}
		case i == len(decoded)-1:
			if b != ']' {
				return "", 0, false
			}
		default:
			if strings.IndexByte(identifier, b) < 0 {
				return "", 0, false
			}
		}
		decoded[i] = b
	}
	return string(decoded[:]), size, false
}
