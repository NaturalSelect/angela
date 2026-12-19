package main

import (
	"syscall/js"

	"github.com/flynn/noise"

	"github.com/NaturalSelect/angela/internal/remote/wire"
)

func main() {
	js.Global().Set("startAngelaNoise", js.FuncOf(start))
	select {}
}

func start(_ js.Value, args []js.Value) any {
	var key [32]byte
	if args[0].Length() != len(key) {
		return nil
	}
	js.CopyBytesToGo(key[:], args[0])
	hs, err := wire.NewHandshake(key, true)
	if err != nil {
		return nil
	}
	first, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil
	}
	var send, receive *noise.CipherState
	var call js.Func
	call = js.FuncOf(func(_ js.Value, args []js.Value) any {
		op := args[0].String()
		if op == "close" {
			call.Release()
			return nil
		}
		data := args[1]
		switch op {
		case "finish":
			if hs == nil || data.Length() != 96 {
				return nil
			}
			if _, _, _, err := hs.ReadMessage(nil, fromJS(data)); err != nil {
				return nil
			}
			last, out, in, err := hs.WriteMessage(nil, nil)
			if err != nil {
				return nil
			}
			hs, send, receive = nil, out, in
			return toJS(last, nil)
		case "encrypt":
			if send != nil && data.Length() <= wire.MaxInputBytes {
				return toJS(wire.Encrypt(send, fromJS(data)))
			}
		case "decrypt":
			if receive != nil && data.Length() <= wire.WireSize(wire.MaxEventBytes) {
				return toJS(wire.Decrypt(receive, fromJS(data)))
			}
		}
		return nil
	})
	return map[string]any{"first": toJS(first, nil), "call": call}
}

func fromJS(data js.Value) []byte {
	b := make([]byte, data.Length())
	js.CopyBytesToGo(b, data)
	return b
}

func toJS(data []byte, err error) any {
	if err != nil {
		return nil
	}
	b := js.Global().Get("Uint8Array").New(len(data))
	js.CopyBytesToJS(b, data)
	return b
}
