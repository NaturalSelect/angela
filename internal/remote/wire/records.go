package wire

import (
	"encoding/binary"
	"errors"
	"io"
	"net"

	"github.com/flynn/noise"
)

const (
	MaxEventBytes    = 4 << 20
	MaxInputBytes    = 8 << 20
	frameHeaderBytes = 2
	maxFrameBytes    = frameHeaderBytes + noise.MaxMsgLen
	noiseTagBytes    = 16
)

// NOTE: The TLS stream runs inside authenticated Noise records. WebSocket
// message boundaries need not coincide with either protocol's records.
type noiseStream struct {
	net.Conn
	send, receive *noise.CipherState
	readBuf       [noise.MaxMsgLen]byte
	writeBuf      [maxFrameBytes]byte
	pending       []byte
}

func (s *noiseStream) Read(p []byte) (int, error) {
	if len(s.pending) == 0 {
		record, err := readRecord(s.Conn, s.readBuf[:])
		if err != nil {
			return 0, err
		}
		if len(record) <= noiseTagBytes {
			return 0, errors.New("empty Noise record")
		}
		s.pending, err = s.receive.Decrypt(record[:0], nil, record)
		if err != nil {
			return 0, err
		}
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

func (s *noiseStream) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), noise.MaxMsgLen-noiseTagBytes)
		frame, err := s.send.Encrypt(s.writeBuf[:frameHeaderBytes], nil, p[:n])
		if err != nil {
			return written, err
		}
		if err := writeFrame(s.Conn, frame); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

func readRecord(r io.Reader, buf []byte) ([]byte, error) {
	var header [frameHeaderBytes]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(header[:]))
	if n == 0 || n > len(buf) {
		return nil, errors.New("invalid Noise record length")
	}
	if _, err := io.ReadFull(r, buf[:n]); err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// NOTE: Encrypt after the reserved header to avoid copying each record.
func writeFrame(w io.Writer, frame []byte) error {
	if len(frame) > maxFrameBytes {
		return errors.New("Noise record too large")
	}
	binary.BigEndian.PutUint16(frame, uint16(len(frame)-frameHeaderBytes))
	_, err := w.Write(frame)
	return err
}

func ReadMessage(r io.Reader, limit int) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > uint32(limit) {
		return nil, errors.New("invalid remote message length")
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	return data, nil
}

func WriteMessage(w io.Writer, data []byte, limit int) error {
	if len(data) == 0 || len(data) > limit {
		return errors.New("invalid remote message length")
	}
	frame := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(frame, uint32(len(data)))
	copy(frame[4:], data)
	_, err := w.Write(frame)
	return err
}
