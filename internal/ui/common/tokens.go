package common

import "fmt"

// FormatTokensCompact abbreviates a token count for a one-line display.
func FormatTokensCompact(tokens int64) string {
	switch {
	case tokens < 1000:
		return fmt.Sprintf("%d", tokens)
	case tokens < 1_000_000:
		return fmt.Sprintf("%.1fk", float64(tokens)/1000)
	default:
		return fmt.Sprintf("%.1fM", float64(tokens)/1_000_000)
	}
}
