package datamasking

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/betterleaks/betterleaks/v2/config"
	"github.com/betterleaks/betterleaks/v2/scan"
	"github.com/betterleaks/betterleaks/v2/sources"
)

var loadScanner = sync.OnceValues(func() (*scan.Scanner, error) {
	cfg, err := config.Default()
	if err != nil {
		return nil, err
	}
	// NOTE: Allow comments in untrusted tool output must not disable masking.
	return scan.New(cfg, scan.WithAllowSignatures(), scan.WithPrecompile())
})

type field struct{ name, value string }

func (f field) detect(ctx context.Context) ([]span, error) {
	hits := matches(f.value)
	if coversValue(hits, f.value) {
		return hits, nil
	}
	scanner, err := loadScanner()
	if err != nil {
		return nil, fmt.Errorf("initialize credential scanner: %w", err)
	}
	raw := f.value
	if f.name != "" {
		raw = f.name + " = " + raw
	}
	found, err := scanner.ScanSpans(ctx, sources.Fragment{Raw: raw})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("credential scan failed")
	}
	// NOTE: Field names give generic rules context but are never rewritten.
	offset := len(raw) - len(f.value)
	for _, match := range found {
		start, end := max(offset, match.Start), match.End
		if start >= end {
			continue
		}
		if end-start > 2 && (raw[start] == '"' || raw[start] == '\'') && raw[start] == raw[end-1] {
			start++
			end--
		}
		hits = append(hits, span{start - offset, end - offset})
	}
	return merge(hits), nil
}

const (
	headerName = `(?:proxy[-_]?)?authorization|(?:set[-_]?)?cookie|dsn|connection[-_]?string`
	urlName    = `(?:database|webhook|redis|presigned)[-_]?url`
	keyName    = `[as]k|access[-_]?key(?:[-_]?(?:secret|id))?|(?:private|master|signing|encryption|secret(?:[-_]?access)?)[-_]?key`
	tokenName  = `(?:id|access|auth|refresh|session|security|sts|bot|service[-_]?account)[-_]?token`
	otherName  = `[a-z0-9]*(?:secret|pwd|passwd|password|api[-_]?key)|session[-_]?id|kube[-_]?config|client[-_]?key[-_]?data`
	signedName = `signature|x[-_]?(?:goog|amz)[-_]?(?:credential|signature)`
	quoted     = `"((?:[^"\\\r\n]|\\.)+)(?:"|$)|'((?:[^'\\\r\n]|\\.)+)(?:'|$)`
)

var (
	sensitiveKey = regexp.MustCompile(`(?i)^(?:` + signedName + `|(?:[a-z0-9]+[-_])*(?:` +
		strings.Join([]string{keyName, tokenName, otherName, headerName, urlName}, "|") + `))$`)
	credentialSuffix = regexp.MustCompile(`(?i)(?:password|passwd|pwd|secret|api_?key|secret_key|access_token)$`)
	headerKey        = regexp.MustCompile(`(?i)(?:^|[-_])(?:` + headerName + `)$`)
	urlKey           = regexp.MustCompile(`(?i)(?:^|[-_])(?:` + urlName + `)$`)
	assignment       = regexp.MustCompile(`^(?:` + quoted + `|([^\s"',;&{}\[\]][^\s"',;&{}]*))`)
	flagName         = regexp.MustCompile(`(?i)--([a-z0-9_-]+)[ \t]+`)
	queryParam       = regexp.MustCompile(`[?&]([^\s?&#="'<>]+)=([^\s&#"'<>]+)`)
	urlLogin         = regexp.MustCompile(`(?i)\b(?:https?|git(?:\+https?)?|ssh)://([^\s/"'?#@]+)@`)
	basicAuth        = regexp.MustCompile(`(?i)\bBasic[ \t]+([a-z0-9+/]+={0,2})`)
	bearerAuth       = regexp.MustCompile(`(?i)\bBearer\s+([\w.~+/=-]{16,})`)
	sshKey           = regexp.MustCompile(`\b(?:ssh-(?:ed25519|rsa|dss)|ecdsa-sha2-nistp(?:256|384|521)|sk-(?:ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com)[ \t]+([A-Za-z0-9+/]{16,}={0,2})`)
	loginFlag        = regexp.MustCompile(`(?:^|[\s/;|&])(?:curl(?:[ \t]+[^\s;|&]+)*?[ \t]+(?:-u[ \t]*|--user[= \t]+)|` +
		`redis-cli(?:[ \t]+[^\s;|&]+)*?[ \t]+(?:-a[ \t]*|--pass[= \t]+))(?:` + quoted + `|([^\s"';&|]+))`)
)

func queryCredential(name string) bool {
	switch strings.ToLower(name) {
	case "key", "sig", "token":
		return true
	}
	return sensitiveKey.MatchString(name)
}

func capturedValue(loc []int, offset int) span {
	for i := 2; i < len(loc); i += 2 {
		if loc[i] >= 0 {
			return span{offset + loc[i], offset + loc[i+1]}
		}
	}
	panic("missing credential capture")
}

func credentialHits(s string) []span {
	var hits []span
	if strings.ContainsAny(s, ":=") || strings.Contains(s, "--") {
		hits = assignments(s, hits)
	}
	if strings.ContainsAny(s, "?&") {
		for _, loc := range queryParam.FindAllStringSubmatchIndex(s, -1) {
			name, err := url.QueryUnescape(s[loc[2]:loc[3]])
			if err == nil && queryCredential(name) {
				hits = append(hits, span{loc[4], loc[5]})
			}
		}
	}
	add := func(pattern *regexp.Regexp) {
		for _, loc := range pattern.FindAllStringSubmatchIndex(s, -1) {
			hits = append(hits, capturedValue(loc, 0))
		}
	}
	if strings.Contains(s, "://") && strings.Contains(s, "@") {
		add(urlLogin)
	}
	if strings.Contains(s, "curl") || strings.Contains(s, "redis-cli") {
		add(loginFlag)
	}
	if strings.Contains(s, "ssh-") || strings.Contains(s, "ecdsa-") {
		add(sshKey)
	}
	if strings.ContainsAny(s, "Bb") {
		add(bearerAuth)
		for _, loc := range basicAuth.FindAllStringSubmatchIndex(s, -1) {
			v := strings.TrimRight(s[loc[2]:loc[3]], "=")
			if decoded, err := base64.RawStdEncoding.DecodeString(v); err == nil && bytes.ContainsRune(decoded, ':') {
				hits = append(hits, span{loc[2], loc[3]})
			}
		}
	}
	return hits
}

func nameRune(r rune) bool {
	// NOTE: Case-insensitive ASCII regexes also match long s and Kelvin sign.
	return r == 'ſ' || r == 'K' || r < 128 && identifiers[byte(r)]
}

func headerEnd(value string, quote byte) int {
	for i := 0; i < len(value); i++ {
		if value[i] == quote {
			return i
		}
		if quote == '"' && value[i] == '\\' {
			i++
		}
	}
	return len(value)
}

func assignmentValue(name, tail string, offset int, lineStart bool, quote byte) (span, bool) {
	value := strings.TrimLeft(tail, " \t")
	start := offset + len(tail) - len(value)
	if quote != 0 && headerKey.MatchString(name) {
		end := headerEnd(value, quote)
		return span{start, start + end}, end > 0
	}
	loc := assignment.FindStringSubmatchIndex(value)
	if loc == nil {
		return span{}, false
	}
	hit := capturedValue(loc, start)
	if hit.start != start {
		return hit, true
	}
	switch {
	case headerKey.MatchString(name):
		if i := strings.IndexAny(value, `"'{}`); !lineStart && i >= 0 {
			value = value[:i]
		}
		hit.end = start + len(value)
	case urlKey.MatchString(name):
		if i := strings.IndexAny(value, " \t\"'{}"); i >= 0 {
			value = value[:i]
		}
		hit.end = start + len(value)
	}
	return hit, true
}

func assignments(s string, hits []span) []span {
	var offset int
	ordinary := make(map[string]bool)
	for raw := range strings.Lines(s) {
		line := strings.TrimRight(raw, "\r\n")
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		add := func(name string, pos int, lineStart bool, quote byte) int {
			if len(name) < 2 || ordinary[name] {
				return pos
			}
			if !sensitiveKey.MatchString(name) {
				// NOTE: Bound the cache even for unique log fields.
				if len(ordinary) < 64 {
					ordinary[name] = true
				}
				return pos
			}
			if hit, ok := assignmentValue(name, line[pos:], offset+pos, lineStart, quote); ok {
				hits = append(hits, hit)
				return hit.end - offset
			}
			return pos
		}
		for pos := 0; pos < len(line); {
			i := strings.IndexAny(line[pos:], "=:")
			if i < 0 {
				break
			}
			pos += i + 1
			left := strings.TrimRight(line[:pos-1], " \t")
			quotedName := len(left) > 0 && (left[len(left)-1] == '"' || left[len(left)-1] == '\'')
			if quotedName {
				left = left[:len(left)-1]
			}
			before := strings.TrimRightFunc(left, nameRune)
			if strings.HasSuffix(before, "?") || strings.HasSuffix(before, "&") {
				continue
			}
			name := strings.TrimPrefix(left[len(before):], "--")
			var quote byte
			if !quotedName && (strings.HasSuffix(before, `"`) || strings.HasSuffix(before, `'`)) {
				quote = before[len(before)-1]
			}
			pos = add(name, pos, len(before) == indent, quote)
		}
		if strings.Contains(line, "--") {
			for _, loc := range flagName.FindAllStringSubmatchIndex(line, -1) {
				add(line[loc[2]:loc[3]], loc[1], false, 0)
			}
		}
		offset += len(raw)
	}
	return hits
}
