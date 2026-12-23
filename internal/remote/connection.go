package remote

import (
	"errors"
	"net/url"
	"strings"
)

type ConnectionMode uint8

const (
	ModeLocal ConnectionMode = iota
	ModeFunnel
	ModeProxy

	Local     = ModeLocal
	Funnel    = ModeFunnel
	ProxyMode = ModeProxy
)

func (m ConnectionMode) String() string {
	switch m {
	case Local:
		return "Local only"
	case Funnel:
		return "Tailscale Funnel"
	case ProxyMode:
		return "Custom WSS proxy"
	default:
		return "unknown"
	}
}

func Modes() []ConnectionMode {
	modes := []ConnectionMode{Local}
	if funnelSupported {
		modes = append(modes, Funnel)
	}
	return append(modes, ProxyMode)
}

type Proxy struct {
	Host string
	Port uint16
}

type Connection struct {
	Mode  ConnectionMode
	Proxy Proxy
}

type Progress struct {
	Text string
	URL  string
}

func ParseProxy(proxy Proxy) (Proxy, error) {
	if proxy.Host == "" {
		return proxy, nil
	}

	u, err := url.Parse("wss://" + proxy.Host)
	if err != nil || u.Hostname() == "" || u.Host != proxy.Host || u.User != nil || proxy.Port == 0 || strings.ContainsAny(proxy.Host, "/?#@%\\") {
		return Proxy{}, errors.New("expected a public WSS host and a local port")
	}
	return proxy, nil
}
