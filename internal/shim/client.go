package shim

import (
	"context"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

type Client interface {
	Request(context.Context, string, any, any) error
	Call(context.Context, string, []byte) ([]byte, error)
}

func Generation(client Client) uint64 {
	if c, ok := client.(interface{ Generation() uint64 }); ok {
		return c.Generation()
	}
	return 0
}

type State struct {
	Generation uint64
	Policy     sandbox.Policy
	Status     sandbox.Status
	Phase      string
	Failure    string
	Switchable bool
	Defaults   sandbox.Config
}
