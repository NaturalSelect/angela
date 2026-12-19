package remote

import (
	"context"
	"errors"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"

	"github.com/NaturalSelect/angela/internal/remote/wire"
)

const ioTimeout = 5 * time.Second

type secureChannel struct {
	conn    *websocket.Conn
	in, out *noise.CipherState
}

func authenticate(ctx context.Context, conn *websocket.Conn, key [32]byte) (*secureChannel, error) {
	ctx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	conn.SetReadLimit(64)
	hs, err := wire.NewHandshake(key, false)
	if err != nil {
		return nil, err
	}
	if _, _, err := readHandshake(ctx, conn, hs, 48); err != nil {
		return nil, err
	}
	reply, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageBinary, reply); err != nil {
		return nil, err
	}
	in, out, err := readHandshake(ctx, conn, hs, 64)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(int64(wire.WireSize(wire.MaxInputBytes)))
	return &secureChannel{conn: conn, in: in, out: out}, nil
}

func readHandshake(ctx context.Context, conn *websocket.Conn, hs *noise.HandshakeState, size int) (*noise.CipherState, *noise.CipherState, error) {
	kind, msg, err := conn.Read(ctx)
	if err != nil {
		return nil, nil, err
	}
	if kind != websocket.MessageBinary || len(msg) != size {
		return nil, nil, errors.New("invalid Noise handshake message")
	}
	_, in, out, err := hs.ReadMessage(nil, msg)
	return in, out, err
}

func (s *secureChannel) read(ctx context.Context) ([]byte, error) {
	kind, msg, err := s.conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	if kind != websocket.MessageBinary {
		return nil, errors.New("expected a binary record")
	}
	return wire.Decrypt(s.in, msg)
}

func (s *secureChannel) write(ctx context.Context, data []byte) error {
	if len(data) > wire.MaxEventBytes {
		return errors.New("remote event too large")
	}
	records, err := wire.Encrypt(s.out, data)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	return s.conn.Write(ctx, websocket.MessageBinary, records)
}
