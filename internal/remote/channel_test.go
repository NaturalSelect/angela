package remote

import (
	"bytes"
	"context"
	"encoding/hex"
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
		if err = ch.write(ctx, payload); err != nil {
			results <- err
			return
		}
		for range 2 {
			_, err = ch.read(ctx)
			results <- err
			if err != nil {
				break
			}
		}
	}))
	defer server.Close()
	var previous []byte
	for _, mode := range []string{"repeat", "old connection", "modified", "out of order"} {
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
		require.NoError(t, err)
		c, err := remotetest.Handshake(ctx, conn, key[:])
		require.NoError(t, err)
		require.Equal(t, payload, c.Receive(t, ctx))
		wire, err := c.Send.Encrypt(nil, nil, []byte("input"))
		require.NoError(t, err)
		switch mode {
		case "repeat":
			previous = wire
			require.NoError(t, conn.Write(ctx, websocket.MessageBinary, wire))
			require.NoError(t, <-results)
		case "old connection":
			require.NotEqual(t, previous, wire)
			wire = previous
		case "modified":
			wire[0] ^= 1
		case "out of order":
			wire, err = c.Send.Encrypt(nil, nil, []byte("second"))
			require.NoError(t, err)
		}
		require.NoError(t, conn.Write(ctx, websocket.MessageBinary, wire))
		require.Error(t, <-results)
		conn.CloseNow()
	}
}
