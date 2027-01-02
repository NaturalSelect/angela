package remote

import (
	"context"
	"crypto/tls"
	"time"

	"github.com/coder/websocket"

	"github.com/NaturalSelect/angela/internal/remote/wire"
)

const ioTimeout = 5 * time.Second

type secureChannel struct {
	conn   *websocket.Conn
	stream *tls.Conn
}

func authenticate(ctx context.Context, conn *websocket.Conn, key [32]byte) (*secureChannel, error) {
	transport := wire.Transport(ctx, conn)
	if err := transport.SetDeadline(time.Now().Add(ioTimeout)); err != nil {
		return nil, err
	}
	stream, err := wire.Server(ctx, transport, key)
	if err != nil {
		return nil, err
	}
	if err := stream.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return &secureChannel{conn: conn, stream: stream}, nil
}

func (s *secureChannel) read() ([]byte, error) {
	return wire.ReadMessage(s.stream, wire.MaxInputBytes)
}

func (s *secureChannel) write(data []byte) error {
	if err := s.stream.SetWriteDeadline(time.Now().Add(ioTimeout)); err != nil {
		return err
	}
	defer s.stream.SetWriteDeadline(time.Time{})
	return wire.WriteMessage(s.stream, data, wire.MaxEventBytes)
}
