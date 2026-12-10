package reminder

import "github.com/NaturalSelect/angela/internal/toolnames"

const (
	sandboxText        = "You are running in a sandbox: file and network access may be restricted."
	sandboxInspectHint = " Use " + toolnames.AngelaInfo + " for details."
)

// NOTE: Entering mid-session leaves nothing in the conversation that explains why a path or connection starts failing.
type inSandbox struct{}

func (inSandbox) Name() string { return "sandbox" }

func (inSandbox) Collect(s State) string {
	if !s.InSandbox {
		return ""
	}
	if !s.CanInspect {
		return sandboxText
	}
	return sandboxText + sandboxInspectHint
}
