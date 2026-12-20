package remotetest

import (
	"context"
	"errors"
	"testing"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
	"github.com/stretchr/testify/require"
)

type Client struct {
	*websocket.Conn
	Send, receive *noise.CipherState
	First, Last   []byte
}

func Dial(ctx context.Context, addr string, opts *websocket.DialOptions) (*websocket.Conn, error) {
	conn, resp, err := websocket.Dial(ctx, addr, opts)
	// NOTE: A successful upgrade transfers the body to the connection.
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	return conn, err
}

func Handshake(ctx context.Context, conn *websocket.Conn, key []byte) (*Client, error) {
	static, err := noise.DH25519.GenerateKeypair(nil)
	if err != nil {
		return nil, err
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256),
		Pattern:     noise.HandshakeXX, Initiator: true, PresharedKey: key,
		StaticKeypair: static, Prologue: []byte("angela-remote/v1 client-initiator tui-responder"),
	})
	if err != nil {
		return nil, err
	}
	first, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageBinary, first); err != nil {
		return nil, err
	}
	kind, msg, err := conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	if kind != websocket.MessageBinary || len(msg) != 96 {
		return nil, errors.New("invalid server response")
	}
	if _, _, _, err = hs.ReadMessage(nil, msg); err != nil {
		return nil, err
	}
	last, send, receive, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageBinary, last); err != nil {
		return nil, err
	}
	conn.SetReadLimit(5 << 20)
	return &Client{conn, send, receive, first, last}, nil
}

func (c *Client) SendInput(t *testing.T, ctx context.Context, data []byte) {
	t.Helper()
	var wire []byte
	for len(data) > 0 {
		n := min(len(data), noise.MaxMsgLen-16)
		var err error
		wire, err = c.Send.Encrypt(wire, nil, data[:n])
		require.NoError(t, err)
		data = data[n:]
	}
	require.NoError(t, c.Write(ctx, websocket.MessageBinary, wire))
}

func (c *Client) Receive(t *testing.T, ctx context.Context) []byte {
	t.Helper()
	kind, wire, err := c.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageBinary, kind)
	var plain []byte
	for len(wire) > 0 {
		n := min(len(wire), noise.MaxMsgLen)
		plain, err = c.receive.Decrypt(plain, nil, wire[:n])
		require.NoError(t, err)
		wire = wire[n:]
	}
	return plain
}
