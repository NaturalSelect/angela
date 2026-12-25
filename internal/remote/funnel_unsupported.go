//go:build android

package remote

import (
	"context"
	"errors"
)

const funnelSupported = false

func openFunnel(context.Context, string, string, func(Progress)) (endpoint, error) {
	return endpoint{}, errors.New("cannot use Tailscale Funnel on Android")
}
