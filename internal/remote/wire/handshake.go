package wire

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
)

const serverName = "angela-remote.invalid"

func Transport(ctx context.Context, socket *websocket.Conn) net.Conn {
	conn := websocket.NetConn(ctx, socket, websocket.MessageBinary)
	// NOTE: NetConn disables the WebSocket read limit by default.
	socket.SetReadLimit(maxFrameBytes)
	return conn
}

func Suite() noise.CipherSuite {
	return noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)
}

func newHandshake(key [32]byte, initiator bool) (*noise.HandshakeState, error) {
	suite := Suite()
	static, err := suite.GenerateKeypair(nil)
	if err != nil {
		return nil, err
	}
	return noise.NewHandshakeState(noise.Config{
		CipherSuite: suite, Pattern: noise.HandshakeXX, Initiator: initiator,
		Prologue:     []byte("angela-remote/v2 client-initiator tui-responder"),
		PresharedKey: key[:], PresharedKeyPlacement: 0, StaticKeypair: static,
	})
}

func writeHandshake(conn net.Conn, hs *noise.HandshakeState, payload []byte) (*noise.CipherState, *noise.CipherState, error) {
	frame, send, receive, err := hs.WriteMessage(make([]byte, frameHeaderBytes), payload)
	if err != nil {
		return nil, nil, err
	}
	return send, receive, writeFrame(conn, frame)
}

func hybridTLS() *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.SecP384r1MLKEM1024},
		SessionTicketsDisabled: true,
	}
}

func serverCertificate() (tls.Certificate, error) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	leaf := &x509.Certificate{
		DNSNames:    []string{serverName},
		NotBefore:   now.Add(-time.Hour),
		NotAfter:    now.Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

func Server(ctx context.Context, conn net.Conn, key [32]byte) (*tls.Conn, error) {
	hs, err := newHandshake(key, false)
	if err != nil {
		return nil, err
	}
	first, err := readRecord(conn, make([]byte, 48))
	if err != nil {
		return nil, err
	}
	if _, _, _, err := hs.ReadMessage(nil, first); err != nil {
		return nil, err
	}

	// NOTE: Authenticate a fresh TLS certificate with the pairing key, not
	// the proxy's certificate or the browser's public trust store.
	cert, err := serverCertificate()
	if err != nil {
		return nil, err
	}
	if _, _, err := writeHandshake(conn, hs, cert.Certificate[0]); err != nil {
		return nil, err
	}
	last, err := readRecord(conn, make([]byte, 64))
	if err != nil {
		return nil, err
	}
	_, receive, send, err := hs.ReadMessage(nil, last)
	if err != nil {
		return nil, err
	}
	cfg := hybridTLS()
	cfg.Certificates = []tls.Certificate{cert}
	secure := tls.Server(&noiseStream{Conn: conn, send: send, receive: receive}, cfg)
	if err := secure.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return secure, nil
}

func Client(ctx context.Context, conn net.Conn, key [32]byte) (*tls.Conn, error) {
	hs, err := newHandshake(key, true)
	if err != nil {
		return nil, err
	}
	if _, _, err := writeHandshake(conn, hs, nil); err != nil {
		return nil, err
	}
	reply, err := readRecord(conn, make([]byte, noise.MaxMsgLen))
	if err != nil {
		return nil, err
	}
	der, _, _, err := hs.ReadMessage(nil, reply)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	if !ok || pub.Parameters() != mldsa.MLDSA87() || cert.IsCA {
		return nil, errors.New("expected an ML-DSA-87 server leaf")
	}
	send, receive, err := writeHandshake(conn, hs, nil)
	if err != nil {
		return nil, err
	}
	cfg := hybridTLS()
	cfg.ServerName = serverName
	cfg.RootCAs = x509.NewCertPool()
	cfg.RootCAs.AddCert(cert)
	secure := tls.Client(&noiseStream{Conn: conn, send: send, receive: receive}, cfg)
	if err := secure.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return secure, nil
}
