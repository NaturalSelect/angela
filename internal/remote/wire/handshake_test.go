package wire

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"
	"time"

	"github.com/flynn/noise"
	"github.com/stretchr/testify/require"
)

func handshakePipe(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, client.SetDeadline(deadline))
	require.NoError(t, server.SetDeadline(deadline))
	return client, server
}

func TestMaximumMessagesOverHybridTLS(t *testing.T) {
	t.Parallel()
	client, server := handshakePipe(t)
	key := [32]byte{3}
	var browser *tls.Conn
	result := make(chan error, 1)
	go func() {
		var err error
		browser, err = Client(t.Context(), client, key)
		result <- err
	}()
	terminal, err := Server(t.Context(), server, key)
	require.NoError(t, err)
	require.NoError(t, <-result)

	transfer := func(from, to *tls.Conn, limit int) {
		t.Helper()
		data := bytes.Repeat([]byte("ab"), limit/2)
		go func() { result <- WriteMessage(from, data, limit) }()
		got, err := ReadMessage(to, limit)
		require.NoError(t, err)
		require.NoError(t, <-result)
		require.True(t, bytes.Equal(data, got))
	}
	transfer(browser, terminal, MaxInputBytes)
	transfer(terminal, browser, MaxEventBytes)
}

func TestServerRejectsClassicalTLSAfterPairing(t *testing.T) {
	t.Parallel()
	client, server := handshakePipe(t)
	key := [32]byte{1}
	result := make(chan error, 1)
	go func() {
		_, err := Server(t.Context(), server, key)
		result <- err
	}()

	hs, err := newHandshake(key, true)
	require.NoError(t, err)
	_, _, err = writeHandshake(client, hs, nil)
	require.NoError(t, err)
	reply, err := readRecord(client, make([]byte, noise.MaxMsgLen))
	require.NoError(t, err)
	der, _, _, err := hs.ReadMessage(nil, reply)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	send, receive, err := writeHandshake(client, hs, nil)
	require.NoError(t, err)
	cfg := hybridTLS()
	cfg.ServerName = serverName
	cfg.RootCAs = x509.NewCertPool()
	cfg.RootCAs.AddCert(cert)
	cfg.CurvePreferences = []tls.CurveID{tls.CurveP384}
	stream := &noiseStream{Conn: client, send: send, receive: receive}
	err = tls.Client(stream, cfg).HandshakeContext(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, <-result, "no key exchanges supported")
}

func TestClientRequiresPairedCertificate(t *testing.T) {
	t.Parallel()
	client, server := handshakePipe(t)
	key := [32]byte{2}
	result := make(chan error, 1)
	go func() {
		_, err := Client(t.Context(), client, key)
		result <- err
	}()

	hs, err := newHandshake(key, false)
	require.NoError(t, err)
	first, err := readRecord(server, make([]byte, 48))
	require.NoError(t, err)
	_, _, _, err = hs.ReadMessage(nil, first)
	require.NoError(t, err)
	paired, err := serverCertificate()
	require.NoError(t, err)
	_, _, err = writeHandshake(server, hs, paired.Certificate[0])
	require.NoError(t, err)
	last, err := readRecord(server, make([]byte, 64))
	require.NoError(t, err)
	_, receive, send, err := hs.ReadMessage(nil, last)
	require.NoError(t, err)
	other, err := serverCertificate()
	require.NoError(t, err)
	cfg := hybridTLS()
	cfg.Certificates = []tls.Certificate{other}
	stream := &noiseStream{Conn: server, send: send, receive: receive}
	err = tls.Server(stream, cfg).HandshakeContext(t.Context())
	require.Error(t, err)
	var unknown x509.UnknownAuthorityError
	require.ErrorAs(t, <-result, &unknown)
}
