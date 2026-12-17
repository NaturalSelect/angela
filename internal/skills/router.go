package skills

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"unicode"
)

// Enhance selects from the entire eligible catalog, not just lexical hits.
// A successful empty selection is authoritative. Errors retain local results.
type Enhance func(context.Context, string, []*Skill) ([]string, error)

// Router is immutable after construction. Its index belongs to one discovery
// snapshot; neither selection nor ranking mutates the workspace catalog.
type Router struct {
	eligible  []*Skill
	index     []terms
	frequency map[string]int
}

type terms struct {
	name, description map[string]bool
}

func NewRouter(active []*Skill) *Router {
	r := &Router{frequency: make(map[string]int)}
	for _, s := range active {
		if s.DisableModelInvocation {
			continue
		}
		d := terms{tokens(s.Name), tokens(s.Description)}
		for term := range d.description {
			r.frequency[term]++
		}
		r.eligible = append(r.eligible, s)
		r.index = append(r.index, d)
	}
	return r
}

func tokens(text string) map[string]bool {
	out := make(map[string]bool)
	// Index adjacent Han characters as bigrams, including unspaced queries.
	var prev rune
	for _, c := range text {
		if unicode.Is(unicode.Han, c) {
			if prev != 0 {
				out[string([]rune{prev, c})] = true
			}
			prev = c
		} else {
			prev = 0
		}
	}
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) || unicode.Is(unicode.Han, r)
	}) {
		switch word {
		case "a", "an", "and", "or", "in", "on", "to", "for", "the", "of", "with", "this", "that", "when", "how", "use", "user", "wants", "needs", "help", "me", "please", "angela", "builtin", "skill", "skills":
			continue
		}
		out[word] = true
	}
	return out
}

// Select returns an ordered, possibly empty subset. The error describes a
// failed optional enhancement, not a failure of the local selection.
func (r *Router) Select(ctx context.Context, query string, enhance Enhance) ([]*Skill, error) {
	if len(r.eligible) == 0 || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if enhance == nil {
		return r.local(query), nil
	}
	names, err := enhance(ctx, query, slices.Clone(r.eligible))
	if err != nil {
		return r.local(query), err
	}
	chosen := make(map[string]bool, len(names))
	for _, name := range names {
		chosen[name] = true
	}
	var matched []*Skill
	for _, s := range r.eligible {
		if chosen[s.Name] {
			matched = append(matched, s)
		}
	}
	return matched, nil
}

func (r *Router) local(query string) []*Skill {
	words := tokens(query)
	// Keep hyphenated names intact for direct references. A substring such
	// as "jq" in "jquery" is not a reference.
	refs := strings.FieldsFunc(strings.ToLower(query), func(c rune) bool {
		return c != '-' && !unicode.IsLetter(c) && !unicode.IsDigit(c) || unicode.Is(unicode.Han, c)
	})
	type hit struct {
		skill *Skill
		score int
	}
	var hits []hit
	for i, d := range r.index {
		s := r.eligible[i]
		score := 0
		if slices.Contains(refs, strings.ToLower(s.Name)) {
			score += 100
		}
		// One incidental description term (e.g. JSON) is insufficient.
		// Prefer name tokens and terms uncommon across the catalog.
		for word := range words {
			if d.name[word] {
				switch word {
				case "code", "write", "config", "tests", "test", "setup", "shell":
					score += 2
				default:
					score += 4
				}
				continue
			}
			if d.description[word] {
				score += 1
				if r.frequency[word] == 1 || 2*r.frequency[word] <= len(r.index) {
					score++
				}
			}
		}
		if score >= 4 {
			hits = append(hits, hit{s, score})
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return cmp.Compare(b.score, a.score) })
	var selected []*Skill
	for _, h := range hits {
		selected = append(selected, h.skill)
	}
	return selected
}
