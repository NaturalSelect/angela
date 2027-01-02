// Package sandbox restricts the current process's filesystem access,
// and outbound network access for commands it later spawns via the
// shell tool, using the strongest OS-level isolation available on the
// running platform.
package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"

	"github.com/NaturalSelect/angela/internal/home"
)

// ErrNotSupported indicates the running platform has no supported
// sandboxing mechanism.
var ErrNotSupported = errors.ErrUnsupported

// Config describes the restrictions to apply when entering a sandbox.
type Config struct {
	// ReadWrite lists directories the process may read from and
	// write to.
	ReadWrite []string
	// ReadOnly lists directories the process may only read from.
	// NOTE: Existing Windows AppContainer permissions can also allow reads.
	ReadOnly []string
	// ReadWriteFiles lists individual files the process may read
	// from and write to, without granting access to any other file
	// in their parent directory the way a ReadWrite entry for that
	// directory would. Use this for a path known to name one file
	// rather than a directory.
	ReadWriteFiles []string
	// ReadOnlyFiles lists individual files the process may only
	// read from, without granting access to any other file in their
	// parent directory the way a ReadOnly entry for that directory
	// would.
	ReadOnlyFiles []string
	// UnixSockets lists pathname unix socket files the process may
	// connect(2) to, and read from. On Landlock ABI 9 and newer,
	// connecting to a pathname socket is denied unless it is listed
	// here; the other path fields never grant it.
	UnixSockets []string
	// Deny excludes individual files and directory trees even within a
	// broader grant. PreparePolicy validates and canonicalizes these paths.
	Deny []string
	// AllowNetwork leaves outbound network access unrestricted for
	// commands the shell tool spawns when true. When false, those
	// commands have their outbound network syscalls blocked (see
	// ShouldRestrictChildNetwork). It never affects the sandboxed
	// process's own network access, which Angela needs for its own
	// provider calls. Both macOS and Windows reject false because
	// their profiles cannot restrict only the shell's children.
	AllowNetwork bool
}

// NOTE: DefaultConfig is the Unix workspace profile. workingDir and
// dataDir (Angela's own state directory, skipped when empty) stay
// writable along with globalConfigDir and the system temp directory,
// the rest of the disk outside exclusions stays read-only, and outbound
// network is allowed.
func DefaultConfig(workingDir, dataDir, globalConfigDir string) Config {
	paths := []string{workingDir}
	if dataDir != "" {
		paths = append(paths, dataDir)
	}
	paths = append(paths, globalConfigDir, os.TempDir())
	return Config{
		ReadWrite:    DedupePaths(paths),
		ReadOnly:     []string{"/"},
		Deny:         DefaultDenyPaths(),
		AllowNetwork: true,
	}
}

func DefaultDenyPaths() []string {
	paths := []string{"~/.ssh", "~/.gnupg"}
	if runtime.GOOS == "windows" {
		paths = append(paths, "~/AppData/Roaming/gnupg")
	}
	if !filepath.IsAbs(home.Dir()) {
		return paths
	}
	var deny []string
	for _, path := range paths {
		// NOTE: Keep dangling links and inaccessible targets for validation.
		path = filepath.FromSlash(home.Long(path))
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			deny = append(deny, path)
		}
	}
	return deny
}

// DedupePaths drops empty and repeated entries while preserving order,
// so callers don't repeat a row when e.g. the data directory already
// lives under the working directory.
func DedupePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// Sandbox restricts the current process to a set of filesystem paths
// (and, where supported, network access) using the strongest OS-level
// isolation available on the running platform.
type Sandbox interface {
	// IsInSandbox reports whether the current process is already
	// confined by an external sandbox (e.g. a Docker/OCI container)
	// or by an earlier call to EnterSandbox or verified PSEC startup.
	IsInSandbox() bool

	// NOTE: Only backends that can confine the running process without a
	// relaunch can be entered after startup.
	IsSupportMidProcess() bool

	// NOTE: EnterSandbox applies cfg at startup or, if IsSupportMidProcess
	// returns true, during a session. Filesystem restrictions cover every
	// goroutine and are inherited by every child process spawned
	// afterwards. Network restriction is narrower and never applies
	// to this process itself, which may still need outbound access
	// (e.g. for its own provider calls): it only marks commands the
	// shell tool spawns afterward for restriction, see
	// ShouldRestrictChildNetwork. It is irreversible for the life of
	// the process: once entered, access can only be narrowed further,
	// never widened, and a second call is a no-op. On platforms
	// without a supported enforcement mechanism, it fails with
	// ErrNotSupported instead of restricting anything. If Landlock is
	// merely unavailable on the running (Linux) kernel, it degrades to
	// a no-op instead of failing. PSEC requires a launch-time policy
	// and rejects in-place entry. See Config.AllowNetwork for limits.
	EnterSandbox(cfg Config) error
}

// New returns the Sandbox implementation appropriate for the current
// process: NoneSandbox on platforms without a supported enforcement
// mechanism, DockerSandbox if a Linux process is already confined by
// a Docker/OCI container, LandlockSandbox on any other Linux host,
// and SeatbeltSandbox on macOS. noDockerSandbox disables the
// Docker/OCI shortcut so a container is treated like any other Linux
// host, still getting Landlock enforcement on top of it; it has no
// effect outside Linux. Windows x64 uses PSEC at startup only.
func New(noDockerSandbox bool) Sandbox {
	switch runtime.GOOS {
	case "linux":
		if !noDockerSandbox && InDocker() {
			return DockerSandbox{}
		}
		return LandlockSandbox{}
	case "darwin":
		return SeatbeltSandbox{}
	case "windows":
		if runtime.GOARCH == "amd64" {
			return PSECSandbox{}
		}
		return NoneSandbox{}
	default:
		return NoneSandbox{}
	}
}

// NOTE: Only the verified startup handoff can mark a PSEC child as entered.
type PSECSandbox struct{}

func (PSECSandbox) IsInSandbox() bool { return entered.Load() }

func (PSECSandbox) IsSupportMidProcess() bool { return false }

func (s PSECSandbox) EnterSandbox(Config) error {
	if s.IsInSandbox() {
		return nil
	}
	return ErrNotSupported
}

// NoneSandbox represents a platform with no supported sandboxing
// mechanism.
type NoneSandbox struct{}

// IsInSandbox always reports false: this platform has no mechanism
// to confine the process.
func (NoneSandbox) IsInSandbox() bool { return false }

func (NoneSandbox) IsSupportMidProcess() bool { return false }

// EnterSandbox always fails with ErrNotSupported: this platform has
// no mechanism to confine the process.
func (NoneSandbox) EnterSandbox(Config) error { return ErrNotSupported }

// restrictChildNetwork tracks whether EnterSandbox was called with
// Config.AllowNetwork false. It never restricts the sandboxed
// process's own network access: only ShouldRestrictChildNetwork's
// callers (the shell tool) consult it, to block a spawned command's
// own outbound network instead.
var restrictChildNetwork atomic.Bool

// entered tracks whether EnterSandbox has already restricted this
// process, on whichever backend New returned. Confinement is
// process-wide and irreversible on every backend that enforces
// anything, so this is process-global state shared across backends
// rather than per-instance state, and a second EnterSandbox call
// (even via a different Sandbox value) is always a no-op once it's
// set.
var entered atomic.Bool

// ShouldRestrictChildNetwork reports whether a command the shell tool
// is about to spawn should have its outbound network access blocked.
// Use WrapForChildNetworkRestriction to apply the restriction.
func ShouldRestrictChildNetwork() bool {
	return restrictChildNetwork.Load()
}
