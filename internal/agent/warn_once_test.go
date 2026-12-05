package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOnceWarnerLogsEachDistinctWarningOnce(t *testing.T) {
	t.Parallel()

	var logged []string
	w := &onceWarner{log: func(msg string, args ...any) { logged = append(logged, msg) }}

	w.warn("Ignoring a setting", "provider", "a")
	w.warn("Ignoring a setting", "provider", "a")
	w.warn("Ignoring a setting", "provider", "b")
	w.warn("Ignoring another setting", "provider", "a")
	w.warn("Ignoring a setting", "provider", "a")

	require.Equal(t, []string{"Ignoring a setting", "Ignoring a setting", "Ignoring another setting"}, logged)
}
