package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	startupPipeEnv = "ANGELA_PSEC_STARTUP"
	maxStartupSize = 256 << 10
)

// NOTE: A fixed command and its worker run in separate AppContainers.
type PSECExecution struct {
	Nonce   string      `json:"nonce"`
	Config  Config      `json:"config"`
	DataDir string      `json:"data_dir"`
	Pipes   [2]*os.File `json:"-"`
}

type PSECStartup struct {
	OriginalDir string         `json:"original_dir"`
	WorkingDir  string         `json:"working_dir"`
	RunPipes    [2]*os.File    `json:"-"`
	Execution   *PSECExecution `json:"execution,omitempty"`
}

type psecHandoff struct {
	PSECStartup
	Version          int               `json:"version"`
	Parent           int               `json:"parent"`
	Child            int               `json:"child"`
	Input            windows.Handle    `json:"input"`
	RunStreams       [2]windows.Handle `json:"run_streams,omitzero"`
	ExecutionStreams [2]windows.Handle `json:"execution_streams,omitzero"`
	HostTemp         string            `json:"host_temp"`
	Grants           Config            `json:"grants"`
	// Workers also receive the original request, before normalization and
	// automatic tool grants, to compare with their first IPC message.
	WorkerConfig *Config `json:"worker_config,omitempty"`
}

func psecPipe() (*os.File, *os.File, error) {
	var read, write windows.Handle
	// NOTE: The entire handoff must fit while the reader is still suspended.
	if err := windows.CreatePipe(&read, &write, nil, maxStartupSize); err != nil {
		return nil, nil, err
	}
	return os.NewFile(uintptr(read), "psec-read"), os.NewFile(uintptr(write), "psec-write"), nil
}

func (message psecHandoff) send(w io.Writer) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data) > maxStartupSize {
		return errors.New("PSEC startup policy exceeds pipe capacity")
	}
	_, err = w.Write(data)
	return err
}

func isAppContainer(process windows.Handle) (bool, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return false, fmt.Errorf("query PSEC process token: %w", err)
	}
	defer token.Close()
	const tokenIsAppContainer = 29
	var isolated, size uint32
	if err := windows.GetTokenInformation(token, tokenIsAppContainer, (*byte)(unsafe.Pointer(&isolated)), uint32(unsafe.Sizeof(isolated)), &size); err != nil {
		return false, fmt.Errorf("query AppContainer status: %w", err)
	}
	return isolated != 0, nil
}

func checkAppContainer(process windows.Handle) error {
	isolated, err := isAppContainer(process)
	if err != nil {
		return err
	}
	if !isolated {
		return errors.New("PSEC process is not in an AppContainer")
	}
	return nil
}

func checkPSECParent(pipe windows.Handle, parent int) error {
	var origin uint32
	if err := windows.GetNamedPipeServerProcessId(pipe, &origin); err != nil {
		return fmt.Errorf("query PSEC pipe origin: %w", err)
	}
	if parent <= 0 || int(origin) != parent {
		return errors.New("PSEC pipe not created by parent")
	}
	launcher, err := psecImage(parent)
	if err != nil {
		return err
	}
	exe, err := psecImage(os.Getpid())
	if err != nil {
		return err
	}
	if launcher == "" || launcher != exe {
		return errors.New("PSEC supervisor executable mismatch")
	}
	return nil
}

// NOTE: The confined child cannot open a process handle to the supervisor.
func psecImage(pid int) (string, error) {
	var query struct {
		pid   uintptr
		image windows.NTUnicodeString
	}
	buf := make([]uint16, 32767)
	query.pid = uintptr(pid)
	query.image.Buffer = &buf[0]
	query.image.MaximumLength = uint16(len(buf) * 2)
	if err := windows.NtQuerySystemInformation(windows.SystemProcessIdInformation, unsafe.Pointer(&query), uint32(unsafe.Sizeof(query)), nil); err != nil {
		return "", fmt.Errorf("query PSEC image: %w", err)
	}
	return windows.UTF16ToString(buf[:query.image.Length/2]), nil
}

func AcceptPSECStartup() (PSECStartup, bool, error) {
	return acceptPSECStartup(nil)
}

func acceptPSECStartup(worker *Config) (PSECStartup, bool, error) {
	locator, present := os.LookupEnv(startupPipeEnv)
	if !present {
		return PSECStartup{}, false, nil
	}
	if err := os.Unsetenv(startupPipeEnv); err != nil {
		return PSECStartup{}, false, err
	}
	if err := checkAppContainer(windows.CurrentProcess()); err != nil {
		return PSECStartup{}, false, err
	}
	if locator != "stdin" {
		return PSECStartup{}, false, errors.New("invalid PSEC startup locator")
	}
	pipe := os.Stdin
	parent := os.Getppid()
	if err := checkPSECParent(windows.Handle(pipe.Fd()), parent); err != nil {
		return PSECStartup{}, false, err
	}
	defer pipe.Close()
	data, err := io.ReadAll(io.LimitReader(pipe, maxStartupSize+1))
	if err != nil {
		return PSECStartup{}, false, fmt.Errorf("read PSEC startup: %w", err)
	}
	var message psecHandoff
	if len(data) > maxStartupSize || json.Unmarshal(data, &message) != nil {
		return PSECStartup{}, false, errors.New("invalid PSEC startup message")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return PSECStartup{}, false, err
	}
	if message.Version != 1 || message.Parent != parent || message.Child != os.Getpid() ||
		!filepath.IsAbs(message.OriginalDir) || !strings.EqualFold(cwd, message.WorkingDir) {
		return PSECStartup{}, false, errors.New("inconsistent PSEC startup identity or working directory")
	}
	if (worker != nil) != (message.WorkerConfig != nil) {
		return PSECStartup{}, false, errors.New("unexpected PSEC worker startup mode")
	}
	grants := message.Grants
	if !grants.AllowNetwork || len(grants.UnixSockets) != 0 || grants.Denies(cwd) || !grants.hasPSECWorkspace(cwd) {
		return PSECStartup{}, false, errors.New("inconsistent PSEC startup grants")
	}
	temp := filepath.Clean(os.TempDir())
	if !localDrivePath(temp) || grants.Denies(temp) || message.HostTemp == "" || strings.EqualFold(temp, filepath.Clean(message.HostTemp)) {
		return PSECStartup{}, false, errors.New("PSEC did not provide private temporary storage")
	}
	if message.Input == 0 || message.Input == windows.InvalidHandle || uintptr(message.Input) == pipe.Fd() {
		return PSECStartup{}, false, errors.New("invalid PSEC stdin")
	}
	seen := map[windows.Handle]bool{message.Input: true, windows.Handle(pipe.Fd()): true}
	acceptPipes := func(streams [2]windows.Handle, pipes *[2]*os.File) error {
		for i, handle := range streams {
			kind, err := windows.GetFileType(handle)
			if worker != nil || err != nil || kind != windows.FILE_TYPE_PIPE || seen[handle] {
				return errors.New("invalid PSEC command pipe")
			}
			seen[handle] = true
			pipes[i] = os.NewFile(uintptr(handle), "psec-command")
		}
		return nil
	}
	if message.RunStreams != [2]windows.Handle{} {
		if err := acceptPipes(message.RunStreams, &message.RunPipes); err != nil {
			return PSECStartup{}, false, err
		}
	}
	if message.Execution != nil {
		if err := acceptPipes(message.ExecutionStreams, &message.Execution.Pipes); err != nil {
			return PSECStartup{}, false, err
		}
	} else if message.ExecutionStreams != [2]windows.Handle{} {
		return PSECStartup{}, false, errors.New("unexpected PSEC execution pipes")
	}
	if err := windows.SetStdHandle(windows.STD_INPUT_HANDLE, message.Input); err != nil {
		return PSECStartup{}, false, fmt.Errorf("restore PSEC stdin: %w", err)
	}
	syscall.Stdin = syscall.Handle(message.Input)
	os.Stdin = os.NewFile(uintptr(message.Input), "/dev/stdin")
	if worker != nil {
		*worker = *message.WorkerConfig
	}
	grants.ReadWrite = append(grants.ReadWrite, temp)
	recordApplied(grants.pathRules())
	entered.Store(true)
	return message.PSECStartup, true, nil
}
