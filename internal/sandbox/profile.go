package sandbox

import (
	"os"
	"slices"
)

// Device files for I/O redirection and random data generation stay
// accessible unless explicitly denied. A read-only "/" grant would
// otherwise block writing to /dev/null. Only add these to an existing
// allowlist; see resolve.
var (
	safeDevWriteFiles = []string{"/dev/null"}
	safeDevReadFiles  = []string{"/dev/zero", "/dev/full", "/dev/random", "/dev/urandom"}
)

// ruleSet is the platform-neutral, fully resolved form of a Config:
// exactly what both LandlockSandbox and SeatbeltSandbox enforce.
// Translating a Config into a ruleSet in this one shared place is what
// keeps "same Config" meaning "same effective permissions" on both
// platforms, instead of leaving each backend to interpret the path
// fields on its own.
type ruleSet struct {
	// readDirs is cfg.ReadOnly union cfg.ReadWrite: a directory
	// granted read-write is inherently also readable.
	readDirs []string
	// writeDirs is cfg.ReadWrite.
	writeDirs []string
	// readFiles is cfg.ReadOnlyFiles union cfg.ReadWriteFiles, plus
	// safeDevReadFiles when there are grants.
	readFiles []string
	// writeFiles is cfg.ReadWriteFiles, plus safeDevWriteFiles when there
	// are grants.
	writeFiles []string
	// unixSockets is cfg.UnixSockets.
	unixSockets []string
	// deny holds files and directory trees excluded from every grant.
	deny           []string
	protectedFiles []string
	// restrictChildNetwork mirrors !cfg.AllowNetwork.
	restrictChildNetwork bool
}

// resolve computes the ruleSet cfg implies. It never touches the
// filesystem; call existing() on the result immediately before
// enforcing it to drop grants for missing paths. A Config with none of
// its path fields set resolves to a ruleSet with empty() true
// and no /dev grants either, so entering a sandbox with a bare
// Config{} still restricts nothing on either platform, matching both
// backends' long-standing behavior.
func resolve(cfg Config) ruleSet {
	rs := cfg.pathRules()
	// Exclusions alone must not turn on an allowlist of just device files.
	if !rs.hasGrants() {
		return rs
	}
	rs.readFiles = DedupePaths(append(rs.readFiles, safeDevReadFiles...))
	rs.writeFiles = DedupePaths(append(rs.writeFiles, safeDevWriteFiles...))
	if len(rs.deny) > 0 {
		denied := func(path string) bool { return coveredByDirectory(rs.deny, path) }
		rs.readFiles = slices.DeleteFunc(rs.readFiles, denied)
		rs.writeFiles = slices.DeleteFunc(rs.writeFiles, denied)
	}
	return rs
}

func (cfg Config) HasGrants() bool {
	return cfg.pathRules().hasGrants()
}

func (cfg Config) pathRules() ruleSet {
	return ruleSet{
		readDirs:             DedupePaths(append(append([]string{}, cfg.ReadOnly...), cfg.ReadWrite...)),
		writeDirs:            DedupePaths(append([]string{}, cfg.ReadWrite...)),
		readFiles:            DedupePaths(append(append([]string{}, cfg.ReadOnlyFiles...), cfg.ReadWriteFiles...)),
		writeFiles:           DedupePaths(append([]string{}, cfg.ReadWriteFiles...)),
		unixSockets:          DedupePaths(append([]string{}, cfg.UnixSockets...)),
		deny:                 slices.Clone(cfg.Deny),
		protectedFiles:       slices.Clone(cfg.ProtectedFiles),
		restrictChildNetwork: !cfg.AllowNetwork,
	}
}

// empty reports whether rs carries no path rules at all.
func (rs ruleSet) empty() bool {
	return len(rs.deny) == 0 && !rs.hasGrants()
}

func (rs ruleSet) hasGrants() bool {
	return len(rs.readDirs) > 0 || len(rs.writeDirs) > 0 ||
		len(rs.readFiles) > 0 || len(rs.writeFiles) > 0 || len(rs.unixSockets) > 0
}

// Existing grants may be dropped when their paths disappear. Never drop a
// deny: the backend must enforce it or fail to enter the sandbox.
func (rs ruleSet) existing() ruleSet {
	return ruleSet{
		readDirs:             filterExisting(rs.readDirs),
		writeDirs:            filterExisting(rs.writeDirs),
		readFiles:            filterExisting(rs.readFiles),
		writeFiles:           filterExisting(rs.writeFiles),
		unixSockets:          filterExisting(rs.unixSockets),
		deny:                 slices.Clone(rs.deny),
		protectedFiles:       slices.Clone(rs.protectedFiles),
		restrictChildNetwork: rs.restrictChildNetwork,
	}
}

func filterExisting(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}
