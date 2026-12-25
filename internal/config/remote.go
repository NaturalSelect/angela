package config

import "github.com/NaturalSelect/angela/internal/env"

func (r *RemoteOptions) resolve(e env.Env) {
	r.resolvedTailscaleAuthKey, _ = NewEnvOnlyVariableResolver(e).ResolveValue(ptrValOr(r.TailscaleAuthKey, ""))
}

func (r RemoteOptions) ResolvedTailscaleAuthKey() string {
	return r.resolvedTailscaleAuthKey
}
