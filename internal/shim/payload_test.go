package shim

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPayloadRoundTrip(t *testing.T) {
	t.Parallel()
	body, err := Pack("control", []byte{0, 255}, nil)
	require.NoError(t, err)
	var header string
	var first, second []byte
	require.NoError(t, Unpack(body, &header, &first, &second))
	require.Equal(t, "control", header)
	require.Equal(t, []byte{0, 255}, first)
	require.Empty(t, second)
	require.Error(t, Unpack(body, &header, &first))
	for end := range len(body) {
		require.Error(t, Unpack(body[:end], &header, &first, &second))
	}
}
