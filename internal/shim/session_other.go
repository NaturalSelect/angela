//go:build unix && !linux && !darwin

package shim

import "github.com/NaturalSelect/angela/internal/sandbox"

func waitAndDrainSession(int) error { return sandbox.ErrNotSupported }
