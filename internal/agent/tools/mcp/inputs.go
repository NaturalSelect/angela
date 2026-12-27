package mcp

import (
	"crypto/sha256"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/env"
)

// NOTE: Keep only resolver choices, variable names and a digest alongside
// the raw config. Neither comparison nor reconciliation runs commands.
type connectionInputs struct {
	runtime bool
	shell   map[string]bool
	allEnv  bool
	vars    []string
	digest  [sha256.Size]byte
}

// NOTE: Both resolvers must see the environment we fingerprinted, even if
// a reload lands between admission and transport construction. The snapshot
// belongs to the attempt, not the published session or OAuth persistence.
type attemptResolver struct {
	config.VariableResolver
	envOnly config.VariableResolver
	inputs  *connectionInputs
}

type resolverEnv struct {
	pairs []string
	vars  expand.Environ
}

func (e resolverEnv) Env() []string         { return e.pairs }
func (e resolverEnv) Get(key string) string { return e.vars.Get(key).String() }

func captureResolver(cfg *config.ConfigStore, name string, m config.MCPConfig) *attemptResolver {
	// NOTE: Read the environment before taking the reload lock so
	// admission can detect a config swap between reads.
	pairs := env.New().Env()
	inputs := &connectionInputs{runtime: cfg.IsRuntimeMCP(name)}
	if inputs.runtime {
		literal := config.IdentityResolver()
		return &attemptResolver{literal, literal, inputs}
	}
	inputs.dependencies(cfg, name, m)
	e := resolverEnv{pairs, expand.ListEnviron(pairs...)}
	if inputs.allEnv {
		inputs.vars = nil
		inputs.digest = environmentFingerprint(e.vars)
	} else {
		slices.Sort(inputs.vars)
		inputs.vars = slices.Compact(inputs.vars)
		inputs.digest = inputs.fingerprint(func(key string) (string, bool) {
			v := e.vars.Get(key)
			return v.String(), v.IsSet()
		})
	}
	return &attemptResolver{config.NewShellVariableResolver(e), config.NewEnvOnlyVariableResolver(e), inputs}
}

func (i *connectionInputs) dependencies(cfg *config.ConfigStore, name string, m config.MCPConfig) {
	if m.Type == config.MCPHttp || m.Type == config.MCPSSE {
		i.shell = make(map[string]bool)
		add := func(field, value string) {
			// NOTE: Reload replaces both resolver instances.
			// Keep the policy, not the resolver identity.
			if _, seen := i.shell[field]; !seen {
				i.shell[field] = cfg.MCPFieldResolver(name, field) == cfg.Resolver()
			}
			i.track(value, i.shell[field])
		}
		add("url", m.URL)
		if !m.OAuth || m.Type == config.MCPSSE {
			for k, v := range m.Headers {
				if !m.OAuth || !strings.EqualFold(k, "Authorization") {
					add("headers", v)
				}
			}
		}
		if m.OAuth && strings.TrimSpace(m.OAuthClientID) != "" {
			add("oauth_client_id", m.OAuthClientID)
			add("oauth_client_secret", m.OAuthClientSecret)
		}
		return
	}
	if m.Type == config.MCPContainer {
		for _, v := range []string{m.Image, m.Compose, m.Service, m.Network, m.Workdir} {
			i.track(v, false)
		}
		for _, v := range m.Volumes {
			i.track(v, false)
		}
	} else {
		i.track(m.Command, true)
	}
	for _, v := range m.Args {
		i.track(v, true)
	}
	for _, v := range m.Env {
		i.track(v, true)
	}
}

// NOTE: Match os.Expand for untrusted fields and shell.ExpandValue's
// document grammar for trusted ones. Commands can read any variable, even
// without a parameter expansion. External inputs like files are not watched.
func (i *connectionInputs) track(value string, shell bool) {
	if i.allEnv || !strings.ContainsAny(value, "$`") {
		return
	}
	if !shell {
		os.Expand(value, func(key string) string {
			i.vars = append(i.vars, key)
			return ""
		})
		return
	}
	word, err := syntax.NewParser().Document(strings.NewReader(value))
	if err != nil {
		// NOTE: Expansion reports syntax errors at connection.
		return
	}
	syntax.Walk(word, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CmdSubst:
			i.allEnv = true
			return false
		case *syntax.ParamExp:
			i.vars = append(i.vars, n.Param.Value)
		}
		return true
	})
}

// NOTE: ListEnviron sorts by name and keeps only the effective override.
func environmentFingerprint(vars expand.Environ) [sha256.Size]byte {
	h := sha256.New()
	vars.Each(func(key string, v expand.Variable) bool {
		io.WriteString(h, key)
		io.WriteString(h, "=")
		io.WriteString(h, v.String())
		io.WriteString(h, "\x00")
		return true
	})
	return [sha256.Size]byte(h.Sum(nil))
}

func (i *connectionInputs) fingerprint(lookup func(string) (string, bool)) [sha256.Size]byte {
	h := sha256.New()
	for _, key := range i.vars {
		// NOTE: Shell defaults distinguish unset from empty. NUL
		// cannot occur in environment values.
		if value, ok := lookup(key); ok {
			io.WriteString(h, "=")
			io.WriteString(h, value)
		}
		io.WriteString(h, "\x00")
	}
	return [sha256.Size]byte(h.Sum(nil))
}

func (i *connectionInputs) same(other *connectionInputs) bool {
	return i == nil || (i.runtime == other.runtime && maps.Equal(i.shell, other.shell) && i.allEnv == other.allEnv && i.digest == other.digest)
}

func (i *connectionInputs) current(cfg *config.ConfigStore, name string, m config.MCPConfig) bool {
	for {
		before := cfg.Config()
		if !ConfigEqual(before.MCP[name], m) {
			return false
		}
		if i == nil {
			return true
		}
		sameEnv := true
		if i.allEnv {
			sameEnv = i.digest == environmentFingerprint(expand.ListEnviron(env.New().Env()...))
		} else if len(i.vars) != 0 {
			sameEnv = i.digest == i.fingerprint(env.Lookup)
		}
		samePolicy := cfg.IsRuntimeMCP(name) == i.runtime
		for field, shell := range i.shell {
			if (cfg.MCPFieldResolver(name, field) == cfg.Resolver()) != shell {
				samePolicy = false
				break
			}
		}
		if before == cfg.Config() {
			return sameEnv && samePolicy
		}
	}
}
