package session

// TokenUsage is the lifetime token spend of one session or of a whole tree.
type TokenUsage struct {
	CacheReadTokens     int64
	CacheCreationTokens int64
	UncachedInputTokens int64
	// OutputTokens is the generated output, Session.GenOutputTokens.
	OutputTokens int64
}

// InputTokens is every token sent to the model, cached or not.
func (u TokenUsage) InputTokens() int64 {
	return u.CacheReadTokens + u.CacheCreationTokens + u.UncachedInputTokens
}

func (u TokenUsage) add(other TokenUsage) TokenUsage {
	return TokenUsage{
		CacheReadTokens:     u.CacheReadTokens + other.CacheReadTokens,
		CacheCreationTokens: u.CacheCreationTokens + other.CacheCreationTokens,
		UncachedInputTokens: u.UncachedInputTokens + other.UncachedInputTokens,
		OutputTokens:        u.OutputTokens + other.OutputTokens,
	}
}

// TokenUsage reads the session's own lifetime counters, without its
// descendants.
func (s Session) TokenUsage() TokenUsage {
	return TokenUsage{
		CacheReadTokens:     s.CacheReadTokens,
		CacheCreationTokens: s.CacheCreationTokens,
		UncachedInputTokens: s.UncachedInputTokens,
		OutputTokens:        s.GenOutputTokens,
	}
}
