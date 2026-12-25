package remote

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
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
	_, err := p.publicHost()
	return err
}

func (p Proxy) publicHost() (string, error) {
	if p.Port == 0 {
		return "", errors.New("invalid local port")
	}
	return canonicalWSSHost(p.Host)
}

var wssNames = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.VerifyDNSLength(true))

// NOTE: Pairing links and browser headers must agree on the authority.
func canonicalWSSHost(raw string) (string, error) {
	invalid := errors.New("invalid public WSS host")
	if strings.IndexFunc(raw, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
	}) >= 0 {
		return "", invalid
	}
	// NOTE: SplitHostPort needs a port even for bare hosts.
	if !strings.Contains(raw, ":") || strings.HasSuffix(raw, "]") {
		raw += ":443"
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || host == "" {
		return "", invalid
	}
	if strings.HasPrefix(raw, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", invalid
		}
		host = "[" + ip.String() + "]"
	} else {
		host, err = wssNames.ToASCII(host)
		if err != nil {
			return "", invalid
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", errors.New("invalid public WSS port")
	}
	if n != 443 {
		host += ":" + strconv.Itoa(int(n))
	}
	return host, nil
}
