package main

import (
	"context"
	"encoding/json"
	"os"
	"sync/atomic"

	"github.com/skip2/go-qrcode"

	"github.com/NaturalSelect/angela/internal/remote"
)

func main() {
	var generation atomic.Uint64
	output := json.NewEncoder(os.Stdout)
	controller := remote.New(func(msg any) {
		switch value := msg.(type) {
		case remote.Attach:
			generation.Store(value.Generation)
			output.Encode("attached")
		case remote.Delivery:
			output.Encode(value.Input)
		}
	}, nil)
	defer controller.Close()
	link, err := controller.Start(context.Background(), remote.Connection{Mode: remote.Local})
	if err != nil {
		panic(err)
	}
	qr, err := qrcode.Encode(remote.BrowserLink(link), qrcode.Medium, 384)
	if err != nil {
		panic(err)
	}
	if err := output.Encode(qr); err != nil {
		panic(err)
	}
	input := json.NewDecoder(os.Stdin)
	for {
		var event remote.Event
		if err := input.Decode(&event); err != nil {
			return
		}
		if !controller.Publish(generation.Load(), event) {
			panic("browser disconnected")
		}
	}
}
