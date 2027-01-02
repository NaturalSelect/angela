package shim

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMediaTransfers(t *testing.T) {
	t.Parallel()
	var transfers MediaTransfers
	media := bytes.Repeat([]byte{0, 255, 52}, mediaChunkSize/3+1)
	worker := make(chan *Peer, 1)
	parent, child := peerPair(t, func(_ context.Context, _ string, data []byte) ([]byte, error) {
		return nil, transfers.Receive(data)
	}, func(ctx context.Context, _ string, data []byte) ([]byte, error) {
		return PackMedia(ctx, <-worker, "media", string(data), "binary", media, []byte("extra"))
	})
	worker <- child
	var reply struct {
		Tag   string
		Media []byte
	}
	var extra []byte
	req := MediaRequest{Method: "read", ID: "call", Body: []byte("call"), Limit: int64(len(media))}
	require.NoError(t, transfers.Call(t.Context(), parent, req, &reply.Tag, &reply.Media, &extra))
	require.Equal(t, "binary", reply.Tag)
	require.Equal(t, "extra", string(extra))
	require.True(t, bytes.Equal(media, reply.Media))
	require.Empty(t, transfers.active)
	worker <- child
	req.Limit--
	require.Error(t, transfers.Call(t.Context(), parent, req, &reply.Tag, &reply.Media, &extra))
	require.Empty(t, transfers.active)
}

func TestMediaChunksBoundToCall(t *testing.T) {
	t.Parallel()
	stream := &mediaBuffer{limit: 5}
	transfers := MediaTransfers{active: map[string]*mediaBuffer{"call": stream}}
	receive := func(id string, offset, total int) error {
		t.Helper()
		data, err := Pack(mediaChunk{ID: id, Offset: offset, Size: total}, []byte("ab"))
		require.NoError(t, err)
		return transfers.Receive(data)
	}
	require.Error(t, receive("expired", 0, 4))
	require.Error(t, receive("call", 0, 6))
	require.Error(t, receive("call", 2, 4))
	require.NoError(t, receive("call", 0, 4))
	require.Error(t, receive("call", 0, 4))
	require.Error(t, receive("call", 2, 5))
	require.NoError(t, receive("call", 2, 4))
	require.Error(t, receive("call", 4, 4))
	require.Equal(t, "abab", string(stream.data))
}
