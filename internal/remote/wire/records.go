package wire

import (
	"errors"

	"github.com/flynn/noise"
)

const (
	MaxEventBytes = 4 << 20
	MaxInputBytes = 8 << 20
	chunkSize     = noise.MaxMsgLen - 16
)

func Suite() noise.CipherSuite {
	return noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)
}

func NewHandshake(key [32]byte, initiator bool) (*noise.HandshakeState, error) {
	suite := Suite()
	static, err := suite.GenerateKeypair(nil)
	if err != nil {
		return nil, err
	}
	return noise.NewHandshakeState(noise.Config{
		CipherSuite: suite, Pattern: noise.HandshakeXX, Initiator: initiator,
		Prologue:     []byte("angela-remote/v1 client-initiator tui-responder"),
		PresharedKey: key[:], PresharedKeyPlacement: 0, StaticKeypair: static,
	})
}

func WireSize(n int) int {
	return n + 16*((n+chunkSize-1)/chunkSize)
}

func Decrypt(in *noise.CipherState, records []byte) ([]byte, error) {
	if len(records) == 0 {
		return nil, errors.New("expected a binary record")
	}
	plain := make([]byte, 0, len(records))
	for len(records) > 0 {
		n := min(len(records), noise.MaxMsgLen)
		if n <= 16 {
			return nil, errors.New("empty remote record")
		}
		var err error
		plain, err = in.Decrypt(plain, nil, records[:n])
		if err != nil {
			return nil, err
		}
		records = records[n:]
	}
	return plain, nil
}

func Encrypt(out *noise.CipherState, data []byte) ([]byte, error) {
	// NOTE: A WebSocket message holds full Noise records and one final record.
	records := make([]byte, 0, WireSize(len(data)))
	for len(data) > 0 {
		n := min(chunkSize, len(data))
		var err error
		records, err = out.Encrypt(records, nil, data[:n])
		if err != nil {
			return nil, err
		}
		data = data[n:]
	}
	return records, nil
}
