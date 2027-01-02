package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/remote/remotetest"
	"github.com/NaturalSelect/angela/internal/remote/wire"
)

func TestNoiseVector(t *testing.T) {
	t.Parallel()
	// NOTE: flynn/noise v1.1.0 vectors.txt:2545, Noise_XXpsk0_25519_AESGCM_SHA256.
	decode := func(s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}
	suite := wire.Suite()
	key, err := suite.GenerateKeypair(bytes.NewReader(decode("0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20")))
	require.NoError(t, err)
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: suite, Pattern: noise.HandshakeXX, StaticKeypair: key,
		PresharedKey: decode("2176657279736563726574766572797365637265747665727973656372657421"),
		Random:       bytes.NewReader(decode("4142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f60")),
	})
	require.NoError(t, err)
	_, _, _, err = hs.ReadMessage(nil, decode("358072d6365880d1aeea329adf9121383851ed21a28e3b75e965d0d2cd1662547f10774870f2c18bd60e3a1629fee0e9"))
	require.NoError(t, err)
	reply, _, _, err := hs.WriteMessage(nil, nil)
	require.NoError(t, err)
	require.Equal(t, decode("64b101b1d0be5a8704bd078f9895001fc03e8e9f9522f188dd128d9846d48466807dca8877a33959186ac0181ac963a7dd13a134ae4a2191da2bedd96911f7b1f2d8f840385aff491d71970b02691ec2ab2beffd1b374db8c8f15cabcb3fddf5"), reply)
	_, in, out, err := hs.ReadMessage(nil, decode("099fd29f5cad05f9d2c9be076d04e80a092e181fa13a4e844386e360defdca4ea1c15be27443d30d40db0e319f9e614f40a41d90532d7a3684ebc440d9bb73eb"))
	require.NoError(t, err)
	plain, err := in.Decrypt(nil, nil, decode("99521768e8b75eae6d56db072601817fd0606206ca444b02f911562521e4fd"))
	require.NoError(t, err)
	require.Equal(t, "yellowsubmarine", string(plain))
	wire, err := out.Encrypt(nil, nil, []byte("submarineyellow"))
	require.NoError(t, err)
	require.Equal(t, decode("ab15274dff9f222379cd9feac0e4a82b7fb61fc0c79372dd9c07d283b1e765"), wire)
}

type recordingConn struct {
	net.Conn
	frames [][]byte
	hold   bool
}

func (c *recordingConn) Write(data []byte) (int, error) {
	if c.hold || len(c.frames) < 2 {
		c.frames = append(c.frames, bytes.Clone(data))
	}
	if c.hold {
		return len(data), nil
	}
	return c.Conn.Write(data)
}

func recordClient(t *testing.T, ctx context.Context, addr string, key []byte) (*remotetest.Client, *recordingConn) {
	t.Helper()
	conn := dial(t, ctx, addr)
	capture := &recordingConn{Conn: wire.Transport(ctx, conn)}
	stream, err := wire.Client(ctx, capture, [32]byte(key))
	require.NoError(t, err)
	require.Len(t, capture.frames, 2)
	return &remotetest.Client{Conn: conn, Stream: stream}, capture
}

func (c *recordingConn) input(t *testing.T, client *remotetest.Client, data string) []byte {
	t.Helper()
	c.hold = true
	c.frames = nil
	require.NoError(t, wire.WriteMessage(client.Stream, []byte(data), wire.MaxInputBytes))
	return bytes.Join(c.frames, nil)
}

type pairingOnlyConn struct {
	net.Conn
	writes int
}

func (c *pairingOnlyConn) Write(data []byte) (int, error) {
	if c.writes == 2 {
		return 0, io.ErrClosedPipe
	}
	c.writes++
	return c.Conn.Write(data)
}

func TestShareRejectsLegacyClient(t *testing.T) {
	t.Parallel()
	_, u, key, messages := startShare(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*ioTimeout)
	defer cancel()

	legacy := dial(t, ctx, u.String())
	static, err := wire.Suite().GenerateKeypair(nil)
	require.NoError(t, err)
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: wire.Suite(), Pattern: noise.HandshakeXX, Initiator: true,
		Prologue:     []byte("angela-remote/v1 client-initiator tui-responder"),
		PresharedKey: key, StaticKeypair: static,
	})
	require.NoError(t, err)
	first, _, _, err := hs.WriteMessage(nil, nil)
	require.NoError(t, err)
	require.NoError(t, legacy.Write(ctx, websocket.MessageBinary, first))
	_, _, err = legacy.Read(ctx)
	require.Error(t, err)
	require.NoError(t, ctx.Err())

	require.Empty(t, messages)
}

func TestShareHandshakeDeadline(t *testing.T) {
	t.Parallel()
	c, u, key, messages := startShare(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*ioTimeout)
	defer cancel()
	active, err := remotetest.Handshake(ctx, dial(t, ctx, u.String()), key)
	require.NoError(t, err)
	a := next[Attach](t, messages)

	// NOTE: Both incomplete handshakes must expire, but the idle peer must not.
	pending := dial(t, ctx, u.String())
	socket := dial(t, ctx, u.String())
	partial := &pairingOnlyConn{Conn: wire.Transport(ctx, socket)}
	_, err = wire.Client(ctx, partial, [32]byte(key))
	require.ErrorIs(t, err, io.ErrClosedPipe)
	for _, conn := range []*websocket.Conn{pending, socket} {
		_, _, err := conn.Read(ctx)
		require.Error(t, err)
		require.NoError(t, ctx.Err())
	}
	require.Empty(t, messages)
	require.True(t, c.Publish(a.Generation, Event{Kind: "snapshot"}))
	active.Receive(t, ctx)
	active.SendInput(t, ctx, []byte(`{"kind":"key","payload":{"key":"a"}}`))
	require.Equal(t, a.Generation, next[Delivery](t, messages).Generation)
}

func TestChannel(t *testing.T) {
	t.Parallel()
	key := [32]byte{12}
	payload := bytes.Repeat([]byte("large"), 34000)
	ctx, cancel := context.WithTimeout(t.Context(), ioTimeout)
	defer cancel()
	results := make(chan error, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			results <- err
			return
		}
		defer conn.CloseNow()
		ch, err := authenticate(ctx, conn, key)
		if err != nil {
			results <- err
			return
		}
		if err = ch.write(payload); err != nil {
			results <- err
			return
		}
		for range 2 {
			_, err = ch.read()
			results <- err
			if err != nil {
				break
			}
		}
	}))
	defer server.Close()
	var previous, previousCert []byte
	for _, mode := range []string{"repeat", "old connection", "modified", "out of order"} {
		c, capture := recordClient(t, ctx, "ws"+strings.TrimPrefix(server.URL, "http"), key[:])
		state := c.Stream.ConnectionState()
		require.Equal(t, uint16(tls.VersionTLS13), state.Version)
		require.Equal(t, tls.SecP384r1MLKEM1024, state.CurveID)
		require.False(t, state.DidResume)
		require.Len(t, state.VerifiedChains, 1)
		require.Len(t, state.VerifiedChains[0], 1)
		cert := state.VerifiedChains[0][0]
		require.Equal(t, x509.MLDSA87, cert.SignatureAlgorithm)
		require.NoError(t, cert.VerifyHostname("angela-remote.invalid"))
		require.NotEqual(t, previousCert, cert.Raw)
		previousCert = cert.Raw
		require.Equal(t, payload, c.Receive(t, ctx))
		frame := capture.input(t, c, "input")
		switch mode {
		case "repeat":
			previous = frame
			require.NoError(t, c.Write(ctx, websocket.MessageBinary, frame))
			require.NoError(t, <-results)
		case "old connection":
			require.NotEqual(t, previous, frame)
			frame = previous
		case "modified":
			frame[len(frame)-1] ^= 1
		case "out of order":
			frame = capture.input(t, c, "second")
		}
		require.NoError(t, c.Write(ctx, websocket.MessageBinary, frame))
		require.Error(t, <-results)
		require.NoError(t, ctx.Err())
		c.CloseNow()
	}
}
