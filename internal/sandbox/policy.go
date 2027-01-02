package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/NaturalSelect/angela/internal/fsext"
)

// Policy keeps the decision to enter a sandbox separate from its rules.
type Policy struct {
	Enabled bool
	Config  Config
}

// NOTE: Resolve directory grants and exclusions before sandbox entry.
// The caller supplies the future workspace and trusted home, not values
// from a potentially project-controlled process environment.
func PreparePolicy(cwd, home string, policy Policy, required ...string) (Policy, error) {
	if !policy.Enabled {
		return policy, nil
	}

	for _, raw := range policy.Config.Deny {
		expression := denyExpression(cwd, home, raw)
		if strings.ContainsAny(expression, "$`*?[{\\") || strings.Count(expression, "%") >= 2 {
			return Policy{}, fmt.Errorf("sandbox deny %q: expected a literal path without substitutions or globs", raw)
		}
	}
	prepared, err := resolvePolicy(cwd, home, policy, required...)
	if err != nil {
		return Policy{}, err
	}
	if err := prepared.Config.checkProtectedFiles(cwd); err != nil {
		return Policy{}, err
	}
	return prepared, nil
}

// NOTE: Read grants cannot narrow a writable ancestor. Check the names of
// absent files too, and compare existing objects to catch aliased grants.
func (c Config) checkProtectedFiles(cwd string) error {
	if len(c.ProtectedFiles) == 0 {
		return nil
	}
	if !c.HasGrants() {
		return fmt.Errorf("sandbox needs a filesystem allowlist to protect trusted configuration")
	}
	writes := slices.Concat(c.ReadWrite, c.ReadWriteFiles)
	if runtime.GOOS == "darwin" {
		// NOTE: Seatbelt grants literal writes for Unix socket connections.
		writes = append(writes, c.UnixSockets...)
	}
	var targets []os.FileInfo
	for i, grant := range writes {
		path := workspacePath(cwd, grant)
		writes[i] = path
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("check sandbox write grant %q: %w", path, err)
		}
		targets = append(targets, info)
	}
	for _, path := range c.ProtectedFiles {
		if err := checkProtectedFile(path, writes, targets); err != nil {
			return fmt.Errorf("protect trusted configuration %q: %w", path, err)
		}
	}
	return nil
}

func checkProtectedFile(path string, writes []string, targets []os.FileInfo) error {
	if err := CheckStatePath(path); err != nil {
		return err
	}
	for _, grant := range writes {
		if withinDirectory(grant, path) {
			return fmt.Errorf("conflicting sandbox write grant %q", grant)
		}
	}
	for cur := path; ; cur = filepath.Dir(cur) {
		info, err := os.Stat(cur)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			if cur == path && fsext.HasOtherHardLinks(info) {
				return fmt.Errorf("file has multiple hard links")
			}
			for _, target := range targets {
				if os.SameFile(info, target) {
					return fmt.Errorf("sandbox grants write access to %q", cur)
				}
			}
		}
		if cur == filepath.Dir(cur) {
			return nil
		}
	}
}

// NOTE: Reapplying a prepared exclusion must not parse literal characters
// inherited from the trusted workspace or home as part of the expression.
func denyExpression(cwd, home, raw string) string {
	if !filepath.IsAbs(raw) {
		return filepath.ToSlash(raw)
	}
	expression := raw
	for _, base := range []string{cwd, home} {
		rel, err := filepath.Rel(base, raw)
		if err == nil && filepath.IsLocal(rel) && len(rel) < len(expression) {
			expression = rel
		}
	}
	return filepath.ToSlash(expression)
}

func resolvePolicy(cwd, home string, policy Policy, required ...string) (Policy, error) {
	cfg := &policy.Config
	for _, dirs := range []*[]string{&cfg.ReadWrite, &cfg.ReadOnly} {
		resolved, err := ResolveDirectoryGrants(cwd, *dirs)
		if err != nil {
			return Policy{}, err
		}
		*dirs = resolved
	}
	if len(cfg.Deny) == 0 {
		return policy, nil
	}
	var deny []string
	for _, raw := range cfg.Deny {
		path, err := resolveDeny(cwd, home, raw)
		if err != nil {
			return Policy{}, fmt.Errorf("sandbox deny %q: %w", raw, err)
		}
		if coveredByDirectory(deny, path) {
			continue
		}
		// A later parent subsumes its earlier children too.
		deny = slices.DeleteFunc(deny, func(child string) bool {
			return withinDirectory(path, child)
		})
		deny = append(deny, path)
	}
	cfg.Deny = deny

	if cfg.Denies(cwd) {
		return Policy{}, fmt.Errorf("sandbox deny conflicts with working directory %q", cwd)
	}
	for _, path := range required {
		if cfg.Denies(workspacePath(cwd, path)) {
			return Policy{}, fmt.Errorf("sandbox deny conflicts with required path %q", path)
		}
	}
	// A container daemon can mount any host path, including a denied one.
	if len(cfg.UnixSockets) > 0 {
		return Policy{}, fmt.Errorf("sandbox deny conflicts with container socket grant %q", cfg.UnixSockets[0])
	}

	// Keep broader grants intact. The backend carves the exclusions out of
	// them. Never modify a caller's profile when preparing a replacement.
	var hadGrants, keptGrants bool
	for _, grants := range []*[]string{&cfg.ReadOnly, &cfg.ReadWrite, &cfg.ReadOnlyFiles, &cfg.ReadWriteFiles} {
		hadGrants = hadGrants || len(*grants) > 0
		*grants = slices.DeleteFunc(slices.Clone(*grants), func(path string) bool {
			return cfg.Denies(workspacePath(cwd, path))
		})
		keptGrants = keptGrants || len(*grants) > 0
	}
	// No grants means unrestricted access elsewhere, not an empty allowlist.
	if hadGrants && !keptGrants {
		return Policy{}, fmt.Errorf("sandbox deny would remove every grant and allow access to unrelated paths")
	}
	return policy, nil
}

// NOTE: The process parsing flags may run outside the selected workspace.
func ResolveDirectoryGrants(cwd string, dirs []string) ([]string, error) {
	if !filepath.IsAbs(cwd) || len(dirs) == 0 {
		return dirs, nil
	}
	resolved := slices.Clone(dirs)
	for i, dir := range dirs {
		if dir == "" || filepath.IsAbs(dir) {
			continue
		}
		path, err := relativeGrant(cwd, dir)
		if err != nil {
			return nil, fmt.Errorf("sandbox grant %q: %w", dir, err)
		}
		resolved[i] = path
	}
	return DedupePaths(resolved), nil
}

func workspacePath(cwd, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(cwd, path)
}

func resolveDeny(cwd, home, raw string) (string, error) {
	name := filepath.ToSlash(raw)
	if strings.TrimSpace(name) == "" || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("expected a non-empty path without control characters")
	}
	if strings.HasPrefix(name, "//") {
		return "", fmt.Errorf("expected a local path")
	}
	for part := range strings.SplitSeq(name, "/") {
		// Cleaning link/../file before inspecting link could change the target.
		if part == ".." {
			return "", fmt.Errorf("ambiguous parent traversal")
		}
	}

	path := raw
	if strings.HasPrefix(name, "~") {
		if !strings.HasPrefix(name, "~/") || !filepath.IsAbs(home) {
			return "", fmt.Errorf("expected ~/ with an absolute trusted home directory")
		}
		path = filepath.Join(home, name[2:])
	} else if !filepath.IsAbs(path) {
		if !filepath.IsAbs(cwd) || !filepath.IsLocal(path) {
			return "", fmt.Errorf("expected a path relative to an absolute workspace")
		}
		path = filepath.Join(cwd, path)
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		// Only local drive paths have an unambiguous meaning across the
		// supervisor and worker. In particular, never accept data streams.
		volume := filepath.VolumeName(path)
		if len(volume) != 2 || volume[1] != ':' || strings.ContainsAny(path[2:], `:<>"|`) {
			return "", fmt.Errorf("expected a local drive path without streams")
		}
		for part := range strings.SplitSeq(filepath.ToSlash(path[2:]), "/") {
			if part != "" && (!filepath.IsLocal(part) || strings.TrimRight(part, " .") != part) {
				return "", fmt.Errorf("ambiguous or reserved component %q", part)
			}
		}
	}
	if path == filepath.Dir(path) {
		return "", fmt.Errorf("cannot deny a filesystem root")
	}

	resolved, err := canonicalDenyPath(path)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() && (!info.Mode().IsRegular() || strings.HasSuffix(name, "/") || strings.HasSuffix(name, "/.")) {
		return "", fmt.Errorf("expected a regular file or directory")
	}
	return resolved, nil
}

// Denies reports whether a path is excluded by a prepared policy, including
// descendants and aliases through symlinks in an existing parent directory.
func (c Config) Denies(path string) bool {
	return deniesPath(c.Deny, path)
}

func deniesPath(deny []string, path string) bool {
	if len(deny) == 0 || path == "" {
		return false
	}
	if coveredByDirectory(deny, path) {
		return true
	}
	// Runtime files and permission grants need not exist yet. Resolve the
	// longest existing prefix before checking the remaining components.
	for cur := filepath.Clean(path); ; cur = filepath.Dir(cur) {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			rest, err := filepath.Rel(cur, path)
			return err == nil && coveredByDirectory(deny, filepath.Join(resolved, rest))
		}
		if cur == filepath.Dir(cur) || (!os.IsNotExist(err) && !os.IsPermission(err)) {
			return false
		}
	}
}
