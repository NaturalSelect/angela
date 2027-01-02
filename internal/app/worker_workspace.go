package app

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
)

func (w *worker) workspaceRequest(ctx context.Context, method string, data []byte) ([]byte, error) {
	switch method {
	case "workspace.listCompletionFiles":
		return shim.Handle(func(_ context.Context, req completionFilesRequest) ([]string, error) {
			return req.list(w.store.WorkingDir())
		})(ctx, data)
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

type completionFilesRequest struct {
	Depth int `json:"depth"`
	Limit int `json:"limit"`
}

func ListCompletionFiles(ctx context.Context, store *config.ConfigStore, depth, limit int) ([]string, error) {
	req := completionFilesRequest{Depth: depth, Limit: limit}
	if worker := store.Execution(); worker != nil {
		var files []string
		err := worker.Request(ctx, "workspace.listCompletionFiles", req, &files)
		return files, err
	}
	return req.list(store.WorkingDir())
}

func (req completionFilesRequest) list(root string) ([]string, error) {
	root = filepath.Clean(root)
	files, _, err := fsext.ListDirectory(root, nil, req.Depth, req.Limit)
	if err != nil {
		return nil, err
	}
	sep := string(filepath.Separator)
	prefix := strings.TrimSuffix(root, sep) + sep
	for i, path := range files {
		files[i] = strings.TrimPrefix(filepath.FromSlash(path), prefix)
	}
	return files, nil
}
