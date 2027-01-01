package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
)

func (w *worker) workspaceRequest(ctx context.Context, method string, data []byte) ([]byte, error) {
	switch method {
	case "workspace.readSkill":
		return shim.Handle(func(_ context.Context, file skills.SkillFile) ([]byte, error) {
			return file.Read()
		})(ctx, data)
	case "workspace.projectNeedsInitialization":
		needsInit, err := config.ProjectNeedsInitialization(w.store)
		if err != nil {
			return nil, err
		}
		return json.Marshal(needsInit)
	case "workspace.markProjectInitialized":
		return nil, config.MarkProjectInitialized(w.store)
	case "workspace.dockerMCPAvailable":
		return shim.Handle(w.store.DockerMCPAvailable)(ctx, data)
	default:
		return nil, fmt.Errorf("unknown workspace request %q", method)
	}
}
