package containermcp

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/NaturalSelect/angela/internal/sandbox"
)

type Endpoint struct {
	// Host is the address handed to the engine client.
	Host string
	// Socket is the filesystem path of a unix socket endpoint, else empty.
	Socket string
}

// NOTE: Tries DOCKER_HOST, CONTAINER_HOST, then the first Docker or Podman socket that exists. The address comes from the environment alone, so no config file can send container workloads to another host.
func ResolveEndpoint() (Endpoint, error) {
	return resolveEndpoint(os.Getenv, existingCandidateSockets)
}

func resolveEndpoint(getenv func(string) string, discover func() []string) (Endpoint, error) {
	for _, host := range []string{getenv("DOCKER_HOST"), getenv("CONTAINER_HOST")} {
		if host != "" {
			return parseEndpoint(host)
		}
	}
	if sockets := discover(); len(sockets) > 0 {
		return Endpoint{Host: "unix://" + sockets[0], Socket: sockets[0]}, nil
	}
	return Endpoint{}, errors.New("no container engine found: set DOCKER_HOST or CONTAINER_HOST, or start the docker or podman socket")
}

func parseEndpoint(host string) (Endpoint, error) {
	scheme, rest, ok := strings.Cut(host, "://")
	if !ok {
		return Endpoint{}, fmt.Errorf("container engine address %q must start with unix://, tcp:// or npipe://", host)
	}
	switch scheme {
	case "unix":
		if !filepath.IsAbs(rest) {
			return Endpoint{}, fmt.Errorf("container engine address %q needs an absolute socket path", host)
		}
		return Endpoint{Host: host, Socket: filepath.Clean(rest)}, nil
	case "tcp":
		if _, err := url.Parse(host); err != nil {
			return Endpoint{}, fmt.Errorf("invalid container engine address %q: %w", host, err)
		}
		return Endpoint{Host: host}, nil
	case "npipe":
		if runtime.GOOS != "windows" {
			return Endpoint{}, fmt.Errorf("container engine address %q is only supported on Windows", host)
		}
		return Endpoint{Host: host}, nil
	}
	return Endpoint{}, fmt.Errorf("container engine address %q must start with unix://, tcp:// or npipe://", host)
}

func existingCandidateSockets() []string {
	var found []string
	for _, p := range sandbox.ContainerSocketCandidates() {
		if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeSocket != 0 {
			found = append(found, p)
		}
	}
	return found
}

// NOTE: Refuses an endpoint the sandbox would block, so the server fails with advice instead of a bare connection error. Also refuses what a sandbox about to be entered would block.
func CheckSandbox(server string, ep Endpoint) error {
	if err := checkSandbox(server, ep, sandbox.Enforced(), sandbox.AllowsUnixSocket); err != nil {
		return err
	}
	for _, cfg := range gate.held() {
		if err := checkSandbox(server, ep, cfg.Restricts(), cfg.AllowsUnixSocket); err != nil {
			return err
		}
	}
	return nil
}

var (
	ErrSandboxNeedsUnixSocket = errors.New("the sandbox can only grant unix sockets")
	ErrSandboxSocketDenied    = errors.New("this sandbox does not allow the container engine socket")
)

func checkSandbox(server string, ep Endpoint, enforced bool, allows func(string) bool) error {
	if !enforced {
		return nil
	}
	if ep.Socket == "" {
		return fmt.Errorf("container mcp server %q cannot use %s: %w", server, ep.Host, ErrSandboxNeedsUnixSocket)
	}
	if !allows(ep.Socket) {
		return fmt.Errorf("container mcp server %q: %w %s; start Angela with --sandbox-allow-docker-socket", server, ErrSandboxSocketDenied, ep.Socket)
	}
	return nil
}
