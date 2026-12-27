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

func (files scopeEdits) targetForKey(key string) (*configFileEdit, string, error) {
	for i := len(files) - 1; ; i-- {
		file := &files[i]
		path, err := file.editPath(key)
		if err != nil {
			return nil, "", err
		}
		if i == 0 || gjson.GetBytes(file.original, path).Exists() {
			return file, path, nil
		}
	}
}

func (file *configFileEdit) editPath(key string) (string, error) {
	path, duplicate := resolveConfigFieldPath(file.updated, key)
	if duplicate != "" {
		return "", fmt.Errorf("ambiguous config field %s in %s: keep only one spelling of %q", key, file.path, duplicate)
	}
	return path, nil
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

// NOTE: Only reads can take an exact match without checking aliases.
func configFieldPath(data []byte, key string) string {
	if gjson.GetBytes(data, key).Exists() {
		return key
	}
	path, _ := resolveConfigFieldPath(data, key)
	return path
}

// NOTE: JSON folds struct field names, but never user-defined map keys.
func resolveConfigFieldPath(data []byte, key string) (pathName, duplicate string) {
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
			// NOTE: Models have embedded catalog fields and wire-only names.
			if typ == reflect.TypeFor[ProviderModel]() {
				typ = reflect.TypeFor[providerModelWire]()
			}
			next := reflect.TypeFor[any]()
			for _, field := range reflect.VisibleFields(typ) {
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				if name == "-" || !strings.EqualFold(name, part) {
					continue
				}
				found := false
				for spelling := range jsonObjectFields(obj) {
					if !strings.EqualFold(spelling, name) {
						continue
					}
					if found {
						duplicate = name
					}
					part, found = spelling, true
				}
				if typ == reflect.TypeFor[Config]() && name == "providers" {
					// NOTE: JSON sees a plain map.
					next = reflect.TypeFor[map[string]ProviderConfig]()
				} else {
					next = field.Type
				}
				break
			}
			typ = next
		case reflect.Map, reflect.Slice:
			typ = typ.Elem()
		}
		if path.Len() > 0 {
			path.WriteByte('.')
		}
		path.WriteString(part)
		obj = obj.Get(part)
	}
	return path.String(), duplicate
}

func (s *ConfigStore) configStack() ConfigStack {
	if s.stack.workspace != s.workspacePath || len(s.stack.global) == 0 || s.stack.global[0] != s.globalDataPath {
		return newConfigStack(s.globalDataPath, s.workspacePath)
	}
	return s.stack
}
