package skills

import (
	"context"
	"errors"

	"github.com/NaturalSelect/angela/internal/shim"
)

type discovery struct {
	All    []*Skill
	States []*SkillState
	Errors map[int]string
}

func WorkerDiscover(ctx context.Context, data []byte) ([]byte, error) {
	return shim.Handle(func(_ context.Context, paths []string) (discovery, error) {
		all, _, states := DiscoverFromConfig(DiscoveryConfig{SkillsPaths: paths})
		out := discovery{All: all, States: states, Errors: make(map[int]string)}
		for i, state := range states {
			if state.Err != nil {
				out.Errors[i] = state.Err.Error()
				state.Err = nil
			}
		}
		return out, nil
	})(ctx, data)
}

func (c DiscoveryConfig) Discover(ctx context.Context) ([]*Skill, []*Skill, []*SkillState, error) {
	return c.discover(ctx, nil)
}

func (c DiscoveryConfig) discover(ctx context.Context, client shim.Client) ([]*Skill, []*Skill, []*SkillState, error) {
	if client == nil && c.Worker != nil {
		client = c.Worker
	}
	if client == nil {
		all, active, states := DiscoverFromConfig(c)
		return all, active, states, nil
	}
	var out discovery
	if err := client.Request(ctx, "skills.discover", c.ResolvePaths(), &out); err != nil {
		return nil, nil, nil, err
	}
	for i, text := range out.Errors {
		out.States[i].Err = errors.New(text)
	}
	return out.All, Filter(out.All, c.DisabledSkills), out.States, nil
}
