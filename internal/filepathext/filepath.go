package filepathext

import (
	"path/filepath"
	"runtime"
	"strings"
)

// NOTE: Only macOS system aliases are stable. Project links can be retargeted
// and the last components of a workspace path need not exist yet.
func ExpandSystemAlias(path string) string {
	if runtime.GOOS != "darwin" {
		return path
	}
	_, physical := DarwinPathForms(filepath.Clean(path))
	return physical
}

func DarwinPathForms(path string) (logical, physical string) {
	logical = strings.TrimPrefix(path, "/private")
	for _, prefix := range []string{"/tmp", "/var", "/etc"} {
		if logical == prefix || strings.HasPrefix(logical, prefix+"/") {
			return logical, "/private" + logical
		}
	}
	return path, path
}

// SmartJoin joins two paths, treating the second path as absolute if it is an
// absolute path.
func SmartJoin(one, two string) string {
	if SmartIsAbs(two) {
		return two
	}
	return filepath.Join(one, two)
}

// SmartIsAbs checks if a path is absolute, considering both OS-specific and
// Unix-style paths.
func SmartIsAbs(path string) bool {
	switch runtime.GOOS {
	case "windows":
		return filepath.IsAbs(path) || strings.HasPrefix(filepath.ToSlash(path), "/")
	default:
		return filepath.IsAbs(path)
	}
}

// SplitGlobPrefix splits a glob pattern into the longest leading run of
// literal path segments and the remaining pattern. The prefix contains no
// glob metacharacters, so callers can safely use it as a directory to start
// a walk from. For "internal/agent/*.go" it returns ("internal/agent",
// "*.go"); for "**/foo.go" it returns ("", "**/foo.go").
func SplitGlobPrefix(pattern string) (prefix, rest string) {
	pattern = filepath.ToSlash(pattern)
	segments := strings.Split(pattern, "/")
	var literal []string
	for i, seg := range segments {
		if strings.ContainsAny(seg, "*?[{\\") {
			rest = strings.Join(segments[i:], "/")
			return strings.Join(literal, "/"), rest
		}
		literal = append(literal, seg)
	}
	// Whole pattern is literal (a plain path); walk its parent and match
	// the basename so the existing match logic still applies.
	if len(literal) == 0 {
		return "", pattern
	}
	parent := strings.Join(literal[:len(literal)-1], "/")
	return parent, literal[len(literal)-1]
}
