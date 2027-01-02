package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/landlock-lsm/go-landlock/landlock"
	"golang.org/x/sys/unix"
)

func checkWorkerABI(cfg Config) error {
	abi := landlockABI()
	if abi < 1 {
		return fmt.Errorf("sandbox worker requires Linux Landlock: %w", ErrNotSupported)
	}
	// NOTE: Earlier ABIs do not restrict truncation of read-only files.
	if len(cfg.ProtectedFiles) > 0 && abi < 3 {
		return fmt.Errorf("protecting trusted configuration requires Landlock ABI 3: %w", ErrNotSupported)
	}
	return nil
}

// WorkerCommand builds a fresh Landlock worker. Exclusions also need a
// private mount namespace, set up before the worker enters Landlock. The
// caller owns cmd.ExtraFiles and must close them after Start, even on error.
func WorkerCommand(ctx context.Context, executable string, args []string, cwd string, cfg Config) (*exec.Cmd, error) {
	if err := checkWorkerABI(cfg); err != nil {
		return nil, err
	}
	if len(cfg.Deny) == 0 {
		cmd := exec.CommandContext(ctx, executable, args...)
		cmd.Dir = cwd
		return cmd, nil
	}
	targets, err := workerDenyTargets(cwd, executable, cfg)
	if err != nil {
		return nil, err
	}
	if err := checkBubblewrap(); err != nil {
		return nil, fmt.Errorf("sandbox deny requires trusted bubblewrap at %s: %w: %w", bubblewrap, err, ErrNotSupported)
	}
	return maskedWorkerCommand(ctx, executable, args, cwd, targets)
}

// Never search PATH for the program that establishes confinement. Check
// the fixed path and its parents without following symlinks.
const bubblewrap = "/usr/bin/bwrap"

func checkBubblewrap() error {
	for path := bubblewrap; ; path = filepath.Dir(path) {
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		if st.Uid != 0 || st.Mode&0o022 != 0 {
			return fmt.Errorf("%s must be root-owned and not group or world writable", path)
		}
		if path == bubblewrap {
			if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o111 == 0 {
				return fmt.Errorf("%s is not a regular executable", path)
			}
		} else if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return fmt.Errorf("%s is not a directory", path)
		}
		if path == "/" {
			return nil
		}
	}
}

func maskedWorkerCommand(ctx context.Context, executable string, args []string, cwd string, targets []denyTarget) (*exec.Cmd, error) {
	// Bubblewrap always creates a fresh mount namespace. Preserve the host
	// paths for Landlock grants and the worker's own network; the existing
	// shell launcher applies seccomp only to commands that need it.
	argv := []string{
		"--die-with-parent", "--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-ipc",
		"--cap-drop", "ALL", "--bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--chdir", cwd,
	}
	files := 0
	for _, target := range targets {
		path := target.path
		if coveredByDirectory([]string{"/dev", "/proc", "/sys"}, path) {
			return nil, fmt.Errorf("sandbox deny %q: cannot mask a system filesystem", path)
		}
		if target.dir {
			argv = append(argv, "--perms", "000", "--tmpfs", path, "--remount-ro", path)
		} else {
			argv = append(argv, "--perms", "000", "--ro-bind-data", strconv.Itoa(3+files), path)
			files++
		}
	}
	argv = append(argv, "--", executable)
	cmd := exec.CommandContext(ctx, bubblewrap, append(argv, args...)...)
	cmd.Dir = cwd
	// Each --ro-bind-data consumes and closes a distinct descriptor. Never
	// borrow stdin, which belongs to the supervisor's worker protocol.
	for range files {
		empty, err := os.Open(os.DevNull)
		if err != nil {
			for _, file := range cmd.ExtraFiles {
				_ = file.Close()
			}
			return nil, fmt.Errorf("sandbox deny: open empty mask source: %w", err)
		}
		cmd.ExtraFiles = append(cmd.ExtraFiles, empty)
	}
	return cmd, nil
}

// EnterWorker verifies the bootstrap before installing grants or publishing
// status. Never take the Docker shortcut, even in a container.
func EnterWorker(cfg Config) error {
	if entered.Load() {
		return fmt.Errorf("sandbox worker must enter in a fresh process")
	}
	if err := checkWorkerABI(cfg); err != nil {
		return err
	}
	if len(cfg.Deny) > 0 {
		for _, path := range cfg.Deny {
			if err := verifyWorkerMask(path); err != nil {
				return fmt.Errorf("sandbox deny %q: verify bubblewrap mask: %w", path, err)
			}
		}
		if err := verifyWorkerPrivileges(); err != nil {
			return fmt.Errorf("sandbox deny: verify bubblewrap privileges: %w", err)
		}
		// NOTE: A verified mask can make the system config inaccessible.
		cfg.ProtectedFiles = slices.DeleteFunc(slices.Clone(cfg.ProtectedFiles), func(path string) bool {
			return coveredByDirectory(cfg.Deny, path)
		})
	}
	if err := cfg.checkProtectedFiles(""); err != nil {
		return err
	}
	// Unlike in-place best-effort entry, worker startup must fail rather
	// than silently downgrade to a no-op if the kernel refuses Landlock.
	versions := [...]landlock.Config{
		landlock.V1, landlock.V2, landlock.V3, landlock.V4, landlock.V5,
		landlock.V6, landlock.V7, landlock.V8, landlock.V9, landlock.V10,
	}
	return applyLandlock(resolve(cfg).existing(), versions[min(landlockABI(), len(versions))-1])
}

func verifyWorkerPrivileges() error {
	var caps [2]unix.CapUserData
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	if err := unix.Capget(&header, &caps[0]); err != nil {
		return err
	}
	if caps != [2]unix.CapUserData{} {
		return fmt.Errorf("worker retained capabilities")
	}
	noNewPrivs, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
	if err != nil {
		return err
	}
	if noNewPrivs != 1 {
		return fmt.Errorf("worker lacks no_new_privs")
	}
	return nil
}

// Check a single pinned object without traversing symlinks. Mode alone is
// not proof: the host may already contain an inaccessible empty file.
func verifyWorkerMask(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return fmt.Errorf("invalid mount path")
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &st); err != nil {
		return err
	}
	if st.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 || st.Mode&0o7777 != 0 {
		return fmt.Errorf("expected a mode 000 mount")
	}
	emptyFile := st.Mode == unix.S_IFREG && st.Size == 0
	if st.Mode != unix.S_IFDIR && !emptyFile {
		return fmt.Errorf("expected a directory or empty file")
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return err
	}
	if fs.Type != unix.TMPFS_MAGIC || fs.Flags&unix.ST_RDONLY == 0 {
		return fmt.Errorf("expected a read-only tmpfs mask")
	}
	return nil
}
