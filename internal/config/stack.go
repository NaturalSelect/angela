package config

import (
	"fmt"
	"path/filepath"
	"slices"

	"github.com/tidwall/gjson"

	"github.com/NaturalSelect/angela/internal/fsext"
)

type ConfigStack struct {
	global    []string
	project   []string
	workspace string
}

func GlobalPrivateConfig() string {
	return privateConfigPath(GlobalConfig())
}

func privateConfigPath(primary string) string {
	return filepath.Join(filepath.Dir(primary), "."+appName+".json")
}

func newConfigStack(primary, workspace string) ConfigStack {
	stack := ConfigStack{workspace: workspace}
	if primary != "" {
		stack.global = []string{primary, privateConfigPath(primary)}
	}
	return stack
}

func discoverConfigStack(cwd, primary string) ConfigStack {
	stack := newConfigStack(primary, "")
	// NOTE: Reversing also puts the private file last in each directory.
	paths, err := fsext.LookupBounded(cwd, projectBoundary(cwd), "."+appName+".json", appName+".json")
	if err == nil {
		slices.Reverse(paths)
		stack.project = paths
	}
	return stack
}

func (stack ConfigStack) paths() []string {
	return dedupeConfigPathsByIdentity(slices.Concat([]string{systemConfigPath}, stack.global, stack.project))
}

func (stack ConfigStack) trustedConfigLayer(path string) bool {
	return path != "" && (path == systemConfigPath || slices.Contains(stack.global, path))
}

func (stack ConfigStack) scopePaths(scope Scope) ([]string, error) {
	switch scope {
	case ScopeWorkspace:
		if stack.workspace == "" {
			return nil, ErrNoWorkspaceConfig
		}
		return []string{stack.workspace}, nil
	case ScopeGlobal:
		if len(stack.global) == 0 {
			return nil, fmt.Errorf("no global config path configured")
		}
		return stack.global, nil
	default:
		return nil, fmt.Errorf("cannot persist %s configuration", scope)
	}
}

func (files scopeEdits) targetForKey(key string) *configFileEdit {
	for i := len(files) - 1; i > 0; i-- {
		if gjson.GetBytes(files[i].original, key).Exists() {
			return &files[i]
		}
	}
	return &files[0]
}

func (s *ConfigStore) configStack() ConfigStack {
	if s.stack.workspace != s.workspacePath || len(s.stack.global) == 0 || s.stack.global[0] != s.globalDataPath {
		return newConfigStack(s.globalDataPath, s.workspacePath)
	}
	return s.stack
}
