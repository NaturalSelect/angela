package shim

import (
	"encoding/binary"
	"encoding/json"
	"errors"
)

// NOTE: The method defines the part count. Keep the small typed header
// separate so media, file contents and tool inputs need no base64 or escaping.
func Pack(header any, parts ...[]byte) ([]byte, error) {
	data, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	if len(data) > maxMessage-4 {
		return nil, errMessageSize
	}
	size := 4 + len(data)
	for _, part := range parts {
		if len(part) > maxMessage-size-4 {
			return nil, errMessageSize
		}
		size += 4 + len(part)
	}
	out := make([]byte, 0, size)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(data)))
	out = append(out, data...)
	for _, part := range parts {
		out = binary.LittleEndian.AppendUint32(out, uint32(len(part)))
		out = append(out, part...)
	}
	return out, nil
}

func Unpack(data []byte, header any, parts ...*[]byte) error {
	var meta []byte
	for i := 0; i <= len(parts); i++ {
		if len(data) < 4 {
			return errors.New("truncated worker payload")
		}
		n := binary.LittleEndian.Uint32(data)
		data = data[4:]
		if uint64(n) > uint64(len(data)) {
			return errors.New("invalid worker payload length")
		}
		if i == 0 {
			meta = data[:n:n]
		} else {
			*parts[i-1] = data[:n:n]
		}
		data = data[n:]
	}
	if len(data) != 0 {
		return errors.New("unexpected worker payload parts")
	}
	return json.Unmarshal(meta, header)
}
