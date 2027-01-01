package containermcp

import (
	"os"
	"path/filepath"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

// NOTE: Container MCP needs no CLI. Only the launch environment is trusted
// before the sandbox can read the project configuration.
func StartupGrants(grantSockets bool) sandbox.ContainerGrants {
	g := sandbox.DetectContainerGrants(grantSockets)
	if !grantSockets {
		return g
	}
	return g.WithSockets(engineSockets(existingCandidateSockets), true)
}

// NOTE: Adds the socket container servers connect to, which the CLI based detection misses when no docker or podman CLI is installed.
func SandboxGrants(store *config.ConfigStore, grantSockets bool) sandbox.ContainerGrants {
	g := sandbox.DetectContainerGrants(grantSockets)
	cfg := store.Config()
	if cfg == nil {
		return g
	}
	return withServerSockets(g, cfg.MCP, existingCandidateSockets, grantSockets)
}

// NOTE: The socket of a configured container server is also preselected, so the interactive form starts with it allowed.
func withServerSockets(g sandbox.ContainerGrants, servers config.MCPs, discover func() []string, grantSockets bool) sandbox.ContainerGrants {
	sockets := serverSockets(servers, discover)
	g = g.WithSockets(sockets, grantSockets)
	g.PreselectedSockets = sockets
	return g
}

func serverSockets(servers config.MCPs, discover func() []string) []string {
	for _, m := range servers {
		if m.Type == config.MCPContainer && !m.Disabled {
			return engineSockets(discover)
		}
	}
	return nil
}

func engineSockets(discover func() []string) []string {
	ep, err := resolveEndpoint(os.Getenv, discover)
	if err != nil || !filepath.IsAbs(ep.Socket) {
		return nil
	}
	if fi, err := os.Stat(ep.Socket); err == nil && fi.Mode()&os.ModeSocket != 0 {
		return []string{filepath.Clean(ep.Socket)}
	}
	return nil
}
