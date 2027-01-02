package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/NaturalSelect/angela/internal/fsext"
)

type configFileEdit struct {
	path     string
	original []byte
	updated  []byte
}

type scopeEdits []configFileEdit

func readConfigFile(path string) ([]byte, error) {
	data, err := readConfigSource(path)
	if data == nil && err == nil {
		return []byte("{}"), nil
	}
	return data, err
}

// NOTE: A missing file and an existing empty object need different rollbacks.
func readConfigSource(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// NOTE: A broken symlink must not redirect a private write to the primary.
		if _, linkErr := os.Lstat(path); os.IsNotExist(linkErr) {
			return nil, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}
	return data, nil
}

func writeConfigFile(path string, data []byte) error {
	return fsext.WriteFileAtomic(path, indentJSON(data), 0o600)
}

func (files scopeEdits) set(fields map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		file, path, err := files.targetForKey(key)
		if err != nil {
			return err
		}
		// NOTE: Without a type hint sjson creates an array for numeric IDs.
		if section, rest, ok := strings.Cut(path, "."); ok {
			switch strings.ToLower(section) {
			case "providers", "slots", "mcp", "agents", "lsp":
				path = section + ".:" + rest
			}
		}
		updated, err := sjson.SetBytes(file.updated, path, fields[key])
		if err != nil {
			return fmt.Errorf("failed to set config field %s: %w", key, err)
		}
		file.updated = updated
	}
	return nil
}

func (files scopeEdits) remove(key string) error {
	for i := range files {
		file := &files[i]
		path, err := file.editPath(key)
		if err != nil {
			return err
		}
		if !gjson.GetBytes(file.original, path).Exists() {
			continue
		}
		updated, err := sjson.DeleteBytes(file.updated, path)
		if err != nil {
			return fmt.Errorf("failed to delete config field %s: %w", key, err)
		}
		file.updated = updated
	}
	return nil
}

func (files scopeEdits) save() ([]string, error) {
	var paths []string
	updates := make(map[string][]byte)
	for _, file := range files {
		if bytes.Equal(file.original, file.updated) {
			continue
		}
		if !json.Valid(file.updated) || !gjson.ParseBytes(file.updated).IsObject() {
			return nil, fmt.Errorf("invalid configuration after editing %s", file.path)
		}
		for c := range inlineCredentials(file.updated) {
			if gjson.GetBytes(file.original, c.path+"."+c.field).Raw != c.token.Raw {
				return nil, fmt.Errorf("cannot store OAuth credentials in %s; log in instead", file.path)
			}
		}
		paths = append(paths, file.path)
		updates[file.path] = file.updated
	}
	for i, path := range paths {
		if err := writeConfigFile(path, updates[path]); err != nil {
			return paths[:i], fmt.Errorf("config files updated: %v; failed: %s; not attempted: %v: %w", paths[:i], path, paths[i+1:], err)
		}
	}
	return paths, nil
}

// NOTE: Route against the same locked snapshot that will be edited.
func (s *ConfigStore) writeScopeLocked(scope Scope, edit func(scopeEdits) error) ([]string, error) {
	return s.withScopeFilesLocked(scope, func(files scopeEdits) ([]string, error) {
		if err := edit(files); err != nil {
			return nil, err
		}
		return files.save()
	})
}

func (s *ConfigStore) withScopeFilesLocked(scope Scope, write func(scopeEdits) ([]string, error)) ([]string, error) {
	paths, err := s.configStack().scopePaths(scope)
	if err != nil {
		return nil, err
	}
	unlock, err := s.lockPath(context.Background(), paths...)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if len(dedupeConfigPathsByIdentity(paths)) != len(paths) {
		return nil, fmt.Errorf("conflicting config paths point to the same file: %v", paths)
	}
	files := make(scopeEdits, len(paths))
	for i, path := range paths {
		data, err := readConfigSource(path)
		if err != nil {
			return nil, err
		}
		if data != nil && (!json.Valid(data) || !gjson.ParseBytes(data).IsObject()) {
			return nil, fmt.Errorf("invalid JSON object in config file %s", path)
		}
		files[i] = configFileEdit{path: path, original: data, updated: data}
	}
	return write(files)
}

func (l *configLayers) readLayer(path string) ([]byte, error) {
	if l.edits == nil {
		if l.sources != nil && !l.stack.trustedConfigLayer(path) {
			return l.sources[path], nil
		}
		return os.ReadFile(path)
	}
	for _, file := range l.edits {
		if file.path == path {
			return file.updated, nil
		}
	}
	// NOTE: Keep unmodified layers too, including absent workspace files.
	var data []byte
	var err error
	if l.sources != nil && !l.stack.trustedConfigLayer(path) {
		data = l.sources[path]
	} else {
		data, err = readConfigSource(path)
	}
	if err == nil {
		l.edits = append(l.edits, configFileEdit{path: path, original: data, updated: data})
	}
	return data, err
}

func (files scopeEdits) restore(written []string) error {
	var errs []error
	for _, file := range files {
		if !slices.Contains(written, file.path) {
			continue
		}
		var err error
		if file.original == nil {
			err = os.Remove(file.path)
		} else {
			err = fsext.WriteFileAtomic(file.path, file.original, 0o600)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", file.path, err))
		}
	}
	return errors.Join(errs...)
}

func (s *ConfigStore) editScope(scope Scope, edit func(scopeEdits) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.reconcileWriteLocked(s.writeScopeLocked(scope, edit))
}

func (s *ConfigStore) reconcileWriteLocked(written []string, writeErr error) error {
	if s.workingDir != "" && (len(written) > 0 || writeErr == nil && s.configStalenessLocked().Dirty) {
		if err := s.reloadFromDiskLocked(context.Background()); err != nil {
			return errors.Join(writeErr, fmt.Errorf("updated %v but could not reload configuration: %w", written, err))
		}
	}
	return writeErr
}
