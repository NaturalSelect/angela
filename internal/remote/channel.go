package remote

import (
	"context"
	"errors"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
)

const (
	prologue      = "angela-remote/v1 client-initiator tui-responder"
	ioTimeout     = 5 * time.Second
	maxEventBytes = 4 << 20
	maxInputBytes = 8 << 20
	chunkSize     = noise.MaxMsgLen - 16
)

var suite = noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)

type secureChannel struct {
	conn    *websocket.Conn
	in, out *noise.CipherState
}

func authenticate(ctx context.Context, conn *websocket.Conn, key [32]byte) (*secureChannel, error) {
	ctx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	conn.SetReadLimit(64)
	static, err := suite.GenerateKeypair(nil)
	if err != nil {
		return nil, err
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: suite, Pattern: noise.HandshakeXX, Prologue: []byte(prologue),
		PresharedKey: key[:], PresharedKeyPlacement: 0, StaticKeypair: static,
	})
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
	conn.SetReadLimit(maxInputBytes + 16*((maxInputBytes+chunkSize-1)/chunkSize))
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
	if kind != websocket.MessageBinary || len(msg) == 0 {
		return nil, errors.New("expected a binary record")
	}
	plain := make([]byte, 0, len(msg))
	for len(msg) > 0 {
		n := min(len(msg), noise.MaxMsgLen)
		if n <= 16 {
			return nil, errors.New("empty remote input record")
		}
		plain, err = s.in.Decrypt(plain, nil, msg[:n])
		if err != nil {
			return nil, err
		}
		msg = msg[n:]
	}
	return plain, nil
}

func (s *secureChannel) write(ctx context.Context, data []byte) error {
	if len(data) > maxEventBytes {
		return errors.New("remote event too large")
	}
	// NOTE: A WebSocket message holds full Noise records and one final record.
	wire := make([]byte, 0, len(data)+16*(len(data)/chunkSize+1))
	for len(data) > 0 {
		n := min(chunkSize, len(data))
		var err error
		wire, err = s.out.Encrypt(wire, nil, data[:n])
		if err != nil {
			return err
		}
		data = data[n:]
	}
	ctx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	return s.conn.Write(ctx, websocket.MessageBinary, wire)
}
