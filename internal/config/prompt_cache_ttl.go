package config

// PromptCacheTTL is how long the prompt cache entries Angela writes live.
type PromptCacheTTL string

const (
	// PromptCacheTTL5m is the API default, so requests carry no ttl.
	PromptCacheTTL5m PromptCacheTTL = "5m"
	// PromptCacheTTL1h keeps entries for an hour, and costs twice the base
	// input price per written token instead of 1.25 times.
	PromptCacheTTL1h PromptCacheTTL = "1h"
)

// Valid reports whether t is unset or one of the named settings.
func (t PromptCacheTTL) Valid() bool {
	switch t {
	case "", PromptCacheTTL5m, PromptCacheTTL1h:
		return true
	}
	return false
}
