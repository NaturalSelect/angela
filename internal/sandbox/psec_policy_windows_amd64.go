package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/NaturalSelect/angela/internal/filepathext"
	"github.com/NaturalSelect/angela/internal/sandbox/internal/psec"
)

func preparePSECPolicy(cwd string, cfg Config) (Config, []byte, error) {
	if !cfg.AllowNetwork {
		return Config{}, nil, fmt.Errorf("PSEC cannot restrict only child networking; drop --sandbox-no-network: %w", ErrNotSupported)
	}
	if len(cfg.UnixSockets) != 0 {
		return Config{}, nil, fmt.Errorf("PSEC does not support Unix socket grants: %w", ErrNotSupported)
	}
	exe, err := os.Executable()
	if err != nil {
		return Config{}, nil, err
	}
	grants, err := normalizePSECGrants(cwd, cfg, exe)
	if err != nil {
		return Config{}, nil, err
	}
	writes := slices.Concat(grants.ReadWrite, grants.ReadWriteFiles)
	reads := slices.Concat(grants.ReadOnly, grants.ReadOnlyFiles)
	return grants, psec.NetworkedPolicy(writes, reads), nil
}

func normalizePSECGrants(cwd string, cfg Config, exe string) (Config, error) {
	cwd, info, err := resolvePSECPath("", cwd, psecExisting)
	if err != nil {
		return Config{}, err
	}
	if !info.directory() {
		return Config{}, fmt.Errorf("PSEC working directory %q is not a directory", cwd)
	}

	// NOTE: PSEC prefers the more specific grant. Never put a read-only
	// exception inside a writable tree, even for an attachment or tool.
	out := Config{AllowNetwork: true}
	seen := make(map[string]bool)
	for _, group := range []struct {
		paths    []string
		target   *[]string
		dir      bool
		writable bool
	}{
		{cfg.ReadWrite, &out.ReadWrite, true, true},
		{cfg.ReadWriteFiles, &out.ReadWriteFiles, false, true},
		{cfg.ReadOnly, &out.ReadOnly, true, false},
		{slices.Concat(cfg.ReadOnlyFiles, []string{exe}), &out.ReadOnlyFiles, false, false},
	} {
		for _, raw := range group.paths {
			path, info, err := resolvePSECPath(cwd, raw, psecExisting)
			if err != nil {
				return Config{}, err
			}
			if info.directory() != group.dir {
				return Config{}, fmt.Errorf("PSEC grant %q has the wrong file or directory type", raw)
			}
			key := strings.ToUpper(path)
			if seen[key] || (!group.writable && coveredByDirectory(out.ReadWrite, path)) {
				continue
			}
			seen[key] = true
			if group.writable {
				if err := checkPSECWrite(path, info); err != nil {
					return Config{}, err
				}
			}
			*group.target = append(*group.target, path)
		}
	}
	for _, path := range psecToolDirectories() {
		key := strings.ToUpper(path)
		if !seen[key] && !coveredByDirectory(out.ReadWrite, path) {
			seen[key] = true
			out.ReadOnly = append(out.ReadOnly, path)
		}
	}
	return out, nil
}

func PSECPath(cwd, path string) (string, error) {
	path, _, err := resolvePSECPath(cwd, path, psecAllowMissing)
	return path, err
}

// NOTE: Only Angela's own data and config directories may be created.
func EnsurePSECDirectory(cwd, path string) (string, error) {
	path, _, err := resolvePSECPath(cwd, path, psecCreateDirectory)
	return path, err
}

type psecPathMode int

const (
	psecExisting psecPathMode = iota
	psecAllowMissing
	psecCreateDirectory
)

type psecFileInfo windows.ByHandleFileInformation

func (info psecFileInfo) directory() bool {
	return info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
}

func (info psecFileInfo) reparse() bool {
	return info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func resolvePSECPath(cwd, path string, mode psecPathMode) (string, psecFileInfo, error) {
	absolute, err := absolutePSECPath(cwd, path)
	if err != nil {
		return "", psecFileInfo{}, fmt.Errorf("invalid PSEC path %q: %w", path, err)
	}
	canonical, info, err := walkPSECPath(absolute, mode)
	if err != nil {
		return "", psecFileInfo{}, &os.PathError{Op: "resolve PSEC path", Path: absolute, Err: err}
	}
	return canonical, info, nil
}

func absolutePSECPath(cwd, path string) (string, error) {
	path = filepath.FromSlash(path)
	if path == "" || strings.HasPrefix(path, `\`) {
		return "", errors.New("expected a local drive path or a relative path")
	}
	if !filepath.IsAbs(path) {
		if !filepath.IsAbs(cwd) || strings.Contains(path, ":") {
			return "", errors.New("relative path requires an absolute local working directory")
		}
		path = filepath.FromSlash(cwd) + `\` + path
	}
	if !localDrivePath(path) || !utf8.ValidString(path) || strings.ContainsAny(path[3:], `:<>"|?*`) {
		return "", errors.New("expected a local drive path without streams or wildcards")
	}
	for _, r := range path {
		if r < ' ' {
			return "", errors.New("invalid control character")
		}
	}
	for part := range strings.SplitSeq(path[3:], `\`) {
		if part == "" || part == "." || part == ".." {
			continue
		}
		// NOTE: Reject DOS device names even on systems that accept extensions.
		base, _, _ := strings.Cut(part, ".")
		base = strings.TrimRight(base, " ")
		if strings.TrimRight(part, " .") != part || (base != "" && !filepath.IsLocal(base)) {
			return "", fmt.Errorf("ambiguous or reserved component %q", part)
		}
	}
	path = filepath.Clean(path)
	if len(path) == 3 {
		return "", errors.New("cannot grant a drive root")
	}
	return path, nil
}

func localDrivePath(path string) bool {
	return len(path) >= 3 && path[1:3] == `:\` &&
		('A' <= path[0] && path[0] <= 'Z' || 'a' <= path[0] && path[0] <= 'z')
}

func checkPSECDrive(root string) error {
	// NOTE: GetDriveType alone treats a SUBST alias as a local disk.
	name, err := windows.UTF16PtrFromString(root[:2])
	if err != nil {
		return err
	}
	var target [512]uint16
	if _, err := windows.QueryDosDevice(name, &target[0], uint32(len(target))); err != nil {
		return err
	}
	volume, ok := strings.CutPrefix(windows.UTF16ToString(target[:]), `\Device\HarddiskVolume`)
	if !ok || volume == "" || strings.Trim(volume, "0123456789") != "" {
		return errors.New("not a local disk volume")
	}
	return nil
}

// NOTE: Open one component at a time relative to its inspected parent. In
// particular, creating a missing directory must never follow a junction.
func walkPSECPath(path string, mode psecPathMode) (string, psecFileInfo, error) {
	if err := checkPSECDrive(path[:3]); err != nil {
		return "", psecFileInfo{}, err
	}
	h, info, err := openPSECAt(0, `\??\`+path[:3], windows.FILE_OPEN, false)
	if err != nil {
		return "", psecFileInfo{}, err
	}
	defer func() { windows.CloseHandle(h) }()
	var disposition uint32 = windows.FILE_OPEN
	if mode == psecCreateDirectory {
		disposition = windows.FILE_OPEN_IF
	}
	remaining := path[3:]
	for remaining != "" {
		if !info.directory() || info.reparse() {
			return "", psecFileInfo{}, errors.New("unsafe reparse point or non-directory ancestor")
		}
		part, rest, _ := strings.Cut(remaining, `\`)
		next, child, err := openPSECAt(h, part, disposition, false)
		if err != nil {
			if mode == psecAllowMissing && errors.Is(err, os.ErrNotExist) {
				break
			}
			return "", psecFileInfo{}, err
		}
		windows.CloseHandle(h)
		h, info, remaining = next, child, rest
	}
	if info.reparse() {
		return "", psecFileInfo{}, errors.New("cannot grant a reparse point")
	}
	canonical, err := filepathext.FinalPath(h)
	if err != nil {
		return "", psecFileInfo{}, err
	}
	canonical = strings.TrimPrefix(canonical, `\\?\`)
	if !localDrivePath(canonical) || !strings.EqualFold(path[:3], canonical[:3]) {
		return "", psecFileInfo{}, errors.New("path resolved outside its local drive")
	}
	return filepath.Join(canonical, remaining), info, nil
}

func openPSECAt(parent windows.Handle, name string, disposition uint32, list bool) (windows.Handle, psecFileInfo, error) {
	object, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, psecFileInfo{}, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: parent,
		ObjectName:    object,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	access := uint32(windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE)
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if list {
		access |= windows.FILE_LIST_DIRECTORY
	}
	if list || disposition == windows.FILE_OPEN_IF {
		options |= windows.FILE_DIRECTORY_FILE
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	var h windows.Handle
	err = windows.NtCreateFile(&h, access, &attrs, &windows.IO_STATUS_BLOCK{}, nil,
		windows.FILE_ATTRIBUTE_NORMAL, share, disposition, options, 0, 0)
	if err != nil {
		if status, ok := err.(windows.NTStatus); ok {
			err = status.Errno()
		}
		return 0, psecFileInfo{}, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		windows.CloseHandle(h)
		return 0, psecFileInfo{}, err
	}
	return h, psecFileInfo(info), nil
}

func checkPSECWrite(path string, info psecFileInfo) error {
	if !info.directory() {
		if info.NumberOfLinks != 1 {
			return fmt.Errorf("unsafe PSEC write grant: %q has %d hard links", path, info.NumberOfLinks)
		}
		return nil
	}
	return inspectPSECDirectory(0, `\??\`+path, path)
}

func inspectPSECDirectory(parent windows.Handle, name, path string) error {
	h, info, err := openPSECAt(parent, name, windows.FILE_OPEN, true)
	if err != nil {
		return &os.PathError{Op: "inspect PSEC directory", Path: path, Err: err}
	}
	dir := os.NewFile(uintptr(h), path)
	defer dir.Close()
	if info.reparse() {
		return fmt.Errorf("unsafe PSEC directory reparse point %q", path)
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		child := filepath.Join(path, entry.Name())
		if entry.IsDir() {
			if err := inspectPSECDirectory(h, entry.Name(), child); err != nil {
				return err
			}
			continue
		}
		file, info, err := openPSECAt(h, entry.Name(), windows.FILE_OPEN, false)
		if err != nil {
			return &os.PathError{Op: "inspect PSEC file", Path: child, Err: err}
		}
		windows.CloseHandle(file)
		if info.reparse() {
			return fmt.Errorf("unsafe PSEC reparse point %q", child)
		}
		if info.directory() {
			return fmt.Errorf("PSEC entry changed during inspection: %q", child)
		}
		if err := checkPSECWrite(child, info); err != nil {
			return err
		}
	}
	return nil
}

func psecToolDirectories() []string {
	candidates := filepath.SplitList(os.Getenv("PATH"))
	local := os.Getenv("LOCALAPPDATA")
	programs := filepath.Join(local, "Programs")
	if root, info, err := resolvePSECPath("", programs, psecExisting); err == nil && info.directory() {
		if entries, err := os.ReadDir(root); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					candidates = append(candidates, filepath.Join(root, entry.Name()))
				}
			}
		}
	}
	broad := []string{os.TempDir(), programs}
	for _, key := range []string{"USERPROFILE", "HOME", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP", "ProgramData", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432"} {
		broad = append(broad, os.Getenv(key))
	}
	for _, folder := range []*windows.KNOWNFOLDERID{windows.FOLDERID_Profile, windows.FOLDERID_LocalAppData, windows.FOLDERID_RoamingAppData, windows.FOLDERID_ProgramData, windows.FOLDERID_ProgramFiles, windows.FOLDERID_ProgramFilesX86} {
		if path, err := windows.KnownFolderPath(folder, windows.KF_FLAG_DONT_VERIFY); err == nil {
			broad = append(broad, path)
		}
	}
	blocked := make(map[string]bool)
	for _, raw := range broad {
		path, err := PSECPath("", raw)
		if err != nil {
			continue
		}
		for len(path) > 3 {
			blocked[strings.ToUpper(path)] = true
			path = filepath.Dir(path)
		}
	}
	windir, err := windows.GetWindowsDirectory()
	if err != nil {
		return nil
	}
	var tools []string
	for _, raw := range candidates {
		path, info, err := resolvePSECPath("", raw, psecExisting)
		if err != nil || !info.directory() || blocked[strings.ToUpper(path)] {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(path)+`\`, strings.ToUpper(windir)+`\`) {
			continue
		}
		tools = append(tools, path)
	}
	return tools
}
