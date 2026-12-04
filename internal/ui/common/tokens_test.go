package common

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFormatTokensCompact(t *testing.T) {
	t.Parallel()

	require.Equal(t, "999", FormatTokensCompact(999))
	require.Equal(t, "3.2k", FormatTokensCompact(3240))
	require.Equal(t, "1.5M", FormatTokensCompact(1_500_000))
}
