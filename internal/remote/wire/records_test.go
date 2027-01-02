package wire

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestMessageFraming(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	for _, data := range []string{"abc", "d"} {
		require.NoError(t, WriteMessage(&buf, []byte(data), 3))
	}
	require.Equal(t, "\x00\x00\x00\x03abc\x00\x00\x00\x01d", buf.String())
	r := iotest.OneByteReader(&buf)
	for _, want := range []string{"abc", "d"} {
		data, err := ReadMessage(r, 3)
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
	for _, truncated := range []string{"\x00\x00", "\x00\x00\x00\x03ab"} {
		data, err := ReadMessage(bytes.NewBufferString(truncated), 3)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Nil(t, data)
	}
}

func TestMessageLimits(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{MaxEventBytes, MaxInputBytes} {
		for _, size := range []int{0, limit + 1} {
			header := binary.BigEndian.AppendUint32(nil, uint32(size))
			_, err := ReadMessage(bytes.NewReader(header), limit)
			require.ErrorContains(t, err, "invalid remote message length")
			require.Error(t, WriteMessage(io.Discard, make([]byte, size), limit))
		}
	}
}

func TestNoiseFraming(t *testing.T) {
	t.Parallel()
	buf := make([]byte, 48)
	for _, invalid := range []string{"\x00", "\x00\x00", "\x00\x31", "\x00\x02a"} {
		_, err := readRecord(bytes.NewBufferString(invalid), buf)
		require.Error(t, err)
	}
	require.Error(t, writeFrame(io.Discard, make([]byte, maxFrameBytes+1)))
}
