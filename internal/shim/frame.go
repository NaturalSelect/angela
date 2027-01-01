package shim

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	frameMagic = "SHM\x01"
	headerSize = 24
	chunkSize  = 32 << 10
	maxMethod  = 4 << 10
	maxMessage = 64 << 20
)

var errMessageSize = errors.New("shim: message exceeds 64 MiB")

type frameKind byte

const (
	requestFrame frameKind = iota + 1
	replyFrame
	cancelFrame
)

type status byte

const (
	statusOK status = iota
	statusError
	statusCanceled
	statusDeadline
	statusNotExist
	statusPermission
	statusExist
	statusCapacity
	statusMessageSize
)

var statusCauses = [...]error{
	statusCanceled:    context.Canceled,
	statusDeadline:    context.DeadlineExceeded,
	statusNotExist:    os.ErrNotExist,
	statusPermission:  os.ErrPermission,
	statusExist:       os.ErrExist,
	statusCapacity:    errCapacity,
	statusMessageSize: errMessageSize,
}

// Each direction has its own request ID space. A reply belongs to the
// opposite space from a request or cancellation with the same ID.
type frameHeader struct {
	kind      frameKind
	code      status
	methodLen int
	id        uint64
	size      int
	offset    int
}

func (h frameHeader) encode(b []byte) {
	copy(b, frameMagic)
	b[4] = byte(h.kind)
	b[5] = byte(h.code)
	binary.LittleEndian.PutUint16(b[6:], uint16(h.methodLen))
	binary.LittleEndian.PutUint64(b[8:], h.id)
	binary.LittleEndian.PutUint32(b[16:], uint32(h.size))
	binary.LittleEndian.PutUint32(b[20:], uint32(h.offset))
}

func decodeHeader(b []byte) (frameHeader, error) {
	if string(b[:4]) != frameMagic {
		return frameHeader{}, errors.New("shim: invalid frame magic or version")
	}
	h := frameHeader{
		kind:      frameKind(b[4]),
		code:      status(b[5]),
		methodLen: int(binary.LittleEndian.Uint16(b[6:])),
		id:        binary.LittleEndian.Uint64(b[8:]),
		size:      int(binary.LittleEndian.Uint32(b[16:])),
		offset:    int(binary.LittleEndian.Uint32(b[20:])),
	}
	if h.size < 0 || h.size > maxMessage {
		return frameHeader{}, errMessageSize
	}
	if h.id == 0 || h.offset < 0 || (h.offset != 0 && h.offset >= h.size) {
		return frameHeader{}, errors.New("shim: invalid frame ID or offset")
	}
	switch h.kind {
	case requestFrame:
		if h.code != statusOK || h.methodLen > maxMethod || (h.offset == 0) != (h.methodLen > 0) {
			return frameHeader{}, errors.New("shim: invalid request header")
		}
	case replyFrame:
		if int(h.code) >= len(statusCauses) || h.methodLen != 0 {
			return frameHeader{}, errors.New("shim: invalid reply header")
		}
	case cancelFrame:
		if h.methodLen != 0 || h.size != 0 || (h.code != statusCanceled && h.code != statusDeadline) {
			return frameHeader{}, errors.New("shim: invalid cancellation")
		}
	default:
		return frameHeader{}, fmt.Errorf("shim: unknown frame kind %d", h.kind)
	}
	return h, nil
}

type packet struct {
	frameHeader
	method string
	body   []byte
}

// All but the last chunk carry exactly chunkSize body bytes. Only the
// first chunk includes the method. The next header is fully determined.
func (m *packet) nextChunk() []byte {
	start := m.offset
	m.offset = min(start+chunkSize, m.size)
	m.methodLen = 0
	return m.body[start:m.offset]
}

func (m *packet) stageFrame(buf []byte) int {
	m.encode(buf)
	n := headerSize + copy(buf[headerSize:], m.method[:m.methodLen])
	return n + copy(buf[n:], m.nextChunk())
}

func (m *packet) readPayload(r *bufio.Reader) error {
	if m.methodLen != 0 {
		name, err := r.Peek(m.methodLen)
		if err != nil {
			return fmt.Errorf("shim: read method: %w", err)
		}
		m.method = string(name)
		_, _ = r.Discard(m.methodLen)
	}
	if _, err := io.ReadFull(r, m.nextChunk()); err != nil {
		return fmt.Errorf("shim: read body: %w", err)
	}
	return nil
}

func errorStatus(err error) status {
	for code, cause := range statusCauses {
		if cause != nil && errors.Is(err, cause) {
			return status(code)
		}
	}
	return statusError
}

func encodeError(err error) (status, []byte) {
	code := errorStatus(err)
	if err == statusCauses[code] {
		return code, nil
	}
	text := err.Error()
	if len(text) > maxMessage {
		return statusMessageSize, nil
	}
	// Retain the operation and path without duplicating the platform's
	// error text when the receiver appends the portable cause.
	if code == statusNotExist || code == statusPermission || code == statusExist {
		if e, ok := errors.AsType[*os.PathError](err); ok {
			text = strings.TrimSuffix(text, ": "+e.Err.Error())
		}
	}
	return code, []byte(text)
}

func (s status) remoteError(body []byte) error {
	cause := statusCauses[s]
	if cause == nil {
		return errors.New(string(body))
	}
	if len(body) == 0 || string(body) == cause.Error() {
		return cause
	}
	prefix := strings.TrimSuffix(string(body), ": "+cause.Error())
	if s == statusNotExist || s == statusPermission || s == statusExist {
		// The older os.IsNotExist and os.IsPermission helpers only unwrap
		// errors from os, unlike errors.Is.
		return os.NewSyscallError(prefix, cause)
	}
	return fmt.Errorf("%s: %w", prefix, cause)
}
