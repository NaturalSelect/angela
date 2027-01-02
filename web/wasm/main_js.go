package main

import (
	"context"
	"crypto/tls"
	"syscall/js"

	"github.com/coder/websocket"

	"github.com/NaturalSelect/angela/internal/remote/wire"
)

func main() {
	js.Global().Set("startAngelaRemote", js.FuncOf(start))
	select {}
}

func start(_ js.Value, args []js.Value) any {
	address := args[0].String()
	var key [32]byte
	if args[1].Length() != len(key) {
		return nil
	}
	js.CopyBytesToGo(key[:], args[1])
	receive, sent, disconnected := args[2], args[3], args[4]
	ctx, cancel := context.WithCancel(context.Background())
	// NOTE: Keep queued inputs in the browser so a screen change can drop them.
	inputs := make(chan []byte, 1)
	send := js.FuncOf(func(_ js.Value, args []js.Value) any {
		data := args[0]
		if ctx.Err() != nil || data.Length() > wire.MaxInputBytes {
			return false
		}
		input := make([]byte, data.Length())
		js.CopyBytesToGo(input, data)
		select {
		case inputs <- input:
			return true
		default:
			return false
		}
	})
	closeConn := js.FuncOf(func(js.Value, []js.Value) any {
		cancel()
		return nil
	})
	go func() {
		defer send.Release()
		defer closeConn.Release()
		defer disconnected.Invoke()
		defer cancel()
		socket, _, err := websocket.Dial(ctx, address, nil)
		if err != nil {
			return
		}
		// NOTE: Browsers allow scripts to send 1000 but not 1001 (CloseNow).
		context.AfterFunc(ctx, func() { _ = socket.Close(websocket.StatusNormalClosure, "") })
		stream, err := wire.Client(ctx, wire.Transport(ctx, socket), key)
		if err != nil {
			return
		}
		go func() {
			defer cancel()
			writeInputs(ctx, stream, inputs, sent)
		}()
		readEvents(ctx, stream, receive)
	}()
	return map[string]any{"send": send, "close": closeConn}
}

func writeInputs(ctx context.Context, stream *tls.Conn, inputs <-chan []byte, sent js.Value) {
	for {
		select {
		case <-ctx.Done():
			return
		case data := <-inputs:
			if ctx.Err() != nil || wire.WriteMessage(stream, data, wire.MaxInputBytes) != nil {
				return
			}
			sent.Invoke()
		}
	}
}

func readEvents(ctx context.Context, stream *tls.Conn, receive js.Value) {
	for ctx.Err() == nil {
		data, err := wire.ReadMessage(stream, wire.MaxEventBytes)
		if err != nil {
			return
		}
		event := js.Global().Get("Uint8Array").New(len(data))
		js.CopyBytesToJS(event, data)
		receive.Invoke(event)
	}
}
