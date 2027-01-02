package remotetest

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/remote/wire"
)

type Client struct {
	*websocket.Conn
	Stream *tls.Conn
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
	stream, err := wire.Client(ctx, wire.Transport(ctx, conn), [32]byte(key))
	if err != nil {
		return nil, err
	}
	return &Client{conn, stream}, nil
}

func (c *Client) SendInput(t *testing.T, ctx context.Context, data []byte) {
	t.Helper()
	deadline, _ := ctx.Deadline()
	require.NoError(t, c.Stream.SetWriteDeadline(deadline))
	require.NoError(t, wire.WriteMessage(c.Stream, data, wire.MaxInputBytes))
}

func (c *Client) Receive(t *testing.T, ctx context.Context) []byte {
	t.Helper()
	deadline, _ := ctx.Deadline()
	require.NoError(t, c.Stream.SetReadDeadline(deadline))
	data, err := wire.ReadMessage(c.Stream, wire.MaxEventBytes)
	require.NoError(t, err)
	return data
}
