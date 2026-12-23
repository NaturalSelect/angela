//go:build android

package remote

import (
	"context"
	"errors"
)

const funnelSupported = false

func openFunnel(context.Context, string, func(Progress)) (endpoint, error) {
	return endpoint{}, errors.New("Tailscale Funnel is not supported on Android")
}
