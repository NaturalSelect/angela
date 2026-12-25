package remote

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
)

type ConnectionMode uint8

const (
	Local ConnectionMode = iota
	Funnel
	ProxyMode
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
	// NOTE: Only Funnel uses this key. Empty keeps tsnet's default login.
	AuthKey string `json:"-"`
}

type Progress struct {
	Text string
	URL  string
}

func (p Proxy) Validate() error {
	u, err := url.Parse("wss://" + p.Host)
	if err != nil || u.Hostname() == "" || u.Host != p.Host || u.User != nil || p.Port == 0 || strings.ContainsAny(p.Host, "/?#@%\\") || strings.HasSuffix(p.Host, ":") {
		return errors.New("expected a public WSS host and a local port")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return errors.New("invalid public WSS port")
		}
	}
	return nil
}
