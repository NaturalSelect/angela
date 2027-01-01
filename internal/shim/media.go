package shim

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// NOTE: Keep individual messages bounded even when users allow large recordings.
const mediaChunkSize = 8 << 20

type mediaChunk struct {
	ID     string `json:"id"`
	Offset int    `json:"offset"`
	Size   int    `json:"size"`
}

func PackMedia(ctx context.Context, peer Client, callback, id string, header any, media []byte, parts ...[]byte) ([]byte, error) {
	if len(media) <= mediaChunkSize {
		return Pack(header, append(parts, media)...)
	}
	reply, err := Pack(header, append(parts, nil)...)
	if err != nil {
		return nil, err
	}
	chunk := mediaChunk{ID: id, Size: len(media)}
	for data := range slices.Chunk(media, mediaChunkSize) {
		body, err := Pack(chunk, data)
		if err != nil {
			return nil, err
		}
		if _, err := peer.Call(ctx, callback, body); err != nil {
			return nil, err
		}
		chunk.Offset += len(data)
	}
	return reply, nil
}

type MediaRequest struct {
	Method string
	ID     string
	Limit  int64
	Body   []byte
}

type MediaTransfers struct {
	mu     sync.Mutex
	active map[string]*mediaBuffer
}

type mediaBuffer struct {
	limit int64
	size  int
	data  []byte
}

func (m *MediaTransfers) Call(ctx context.Context, peer Client, req MediaRequest, header any, media *[]byte, parts ...*[]byte) error {
	var stream *mediaBuffer
	if req.Limit > mediaChunkSize {
		stream = &mediaBuffer{limit: req.Limit}
		m.mu.Lock()
		if m.active == nil {
			m.active = make(map[string]*mediaBuffer)
		}
		m.active[req.ID] = stream
		m.mu.Unlock()
	}
	body, err := peer.Call(ctx, req.Method, req.Body)
	if stream != nil {
		m.mu.Lock()
		delete(m.active, req.ID)
		m.mu.Unlock()
	}
	if err != nil {
		return err
	}
	// NOTE: Decoding the header may overwrite the destination field.
	var inline []byte
	if err := Unpack(body, header, append(parts, &inline)...); err != nil {
		return err
	}
	if stream != nil && stream.data != nil {
		if len(inline) != 0 || len(stream.data) != stream.size {
			return errors.New("shim: inconsistent media reply")
		}
		*media = stream.data
	} else {
		*media = inline
	}
	return nil
}

func (m *MediaTransfers) Receive(body []byte) error {
	var chunk mediaChunk
	var data []byte
	if err := Unpack(body, &chunk, &data); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stream := m.active[chunk.ID]
	if stream == nil || chunk.Size <= 0 || int64(chunk.Size) > stream.limit {
		return errors.New("shim: unexpected media transfer or size")
	}
	if chunk.Offset != len(stream.data) || len(data) == 0 || len(data) > min(mediaChunkSize, chunk.Size-chunk.Offset) {
		return errors.New("shim: invalid media chunk")
	}
	if stream.data == nil {
		stream.size = chunk.Size
		stream.data = make([]byte, 0, chunk.Size)
	}
	if stream.size != chunk.Size {
		return errors.New("shim: inconsistent media size")
	}
	stream.data = append(stream.data, data...)
	return nil
}
