package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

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

func (files scopeEdits) targetForKey(key string) (*configFileEdit, string) {
	for i := len(files) - 1; i > 0; i-- {
		path := configFieldPath(files[i].original, key)
		if gjson.GetBytes(files[i].original, path).Exists() {
			return &files[i], path
		}
	}
	return &files[0], configFieldPath(files[0].original, key)
}

func cutConfigPath(key string) (string, string) {
	for i := 0; i < len(key); i++ {
		switch key[i] {
		case '\\':
			i++
		case '.':
			return key[:i], key[i+1:]
		}
	}
	return key, ""
}

// NOTE: JSON folds struct field names, but never user-defined map keys.
func configFieldPath(data []byte, key string) string {
	if gjson.GetBytes(data, key).Exists() {
		return key
	}
	obj := gjson.ParseBytes(data)
	typ := reflect.TypeFor[Config]()
	var path strings.Builder
	for key != "" {
		part, rest := cutConfigPath(key)
		key = rest
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		switch typ.Kind() {
		case reflect.Struct:
			for field := range typ.Fields() {
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				if name == "-" || !strings.EqualFold(name, part) {
					continue
				}
				for spelling := range jsonObjectFields(obj) {
					if strings.EqualFold(spelling, name) {
						part = spelling
					}
				}
				if typ == reflect.TypeFor[Config]() && name == "providers" {
					// NOTE: JSON sees a plain map.
					typ = reflect.TypeFor[map[string]ProviderConfig]()
				} else {
					typ = field.Type
				}
				break
			}
		case reflect.Map, reflect.Slice:
			typ = typ.Elem()
		}
		if path.Len() > 0 {
			path.WriteByte('.')
		}
		path.WriteString(part)
		obj = obj.Get(part)
	}
	return path.String()
}

func (s *ConfigStore) configStack() ConfigStack {
	if s.stack.workspace != s.workspacePath || len(s.stack.global) == 0 || s.stack.global[0] != s.globalDataPath {
		return newConfigStack(s.globalDataPath, s.workspacePath)
	}
	return s.stack
}
