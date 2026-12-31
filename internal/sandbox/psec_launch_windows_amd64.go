package sandbox

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func LaunchPSEC(ctx context.Context, cwd string, cfg Config) (int, error) {
	api, err := loadPSEC()
	if err != nil {
		return 0, err
	}
	isolated, err := isAppContainer(windows.CurrentProcess())
	if err != nil {
		return 0, err
	}
	if isolated {
		return 0, fmt.Errorf("cannot launch PSEC inside an existing AppContainer: %w", ErrNotSupported)
	}
	original, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	grants, policy, err := preparePSECPolicy(cwd, cfg)
	if err != nil {
		return 0, err
	}
	launch := psecLaunch{
		args:    append([]string{exe}, os.Args[1:]...),
		streams: [3]*os.File{os.Stdin, os.Stdout, os.Stderr},
		startup: PSECStartup{OriginalDir: original, WorkingDir: cwd},
		grants:  grants,
	}
	return launch.run(ctx, api, policy)
}

type psecLaunch struct {
	args    []string
	streams [3]*os.File
	startup PSECStartup
	grants  Config
}

func (launch psecLaunch) run(ctx context.Context, api *psecAPI, policy []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	environment, err := api.create(policy)
	if err != nil {
		return 0, err
	}
	defer environment.close()
	job, err := newPSECJob()
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(job)
	process, err := launch.start(ctx, environment, job)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(process)
	code, waitErr := waitPSEC(ctx, process)
	if err := windows.TerminateJobObject(job, 1); err != nil {
		return 0, fmt.Errorf("terminate PSEC descendants: %w", err)
	}
	return code, errors.Join(waitErr, drainPSECJob(job))
}

func newPSECJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("create PSEC job: %w", err)
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	if err != nil {
		windows.CloseHandle(job)
		return 0, fmt.Errorf("set PSEC job limits: %w", err)
	}
	return job, nil
}

func (launch psecLaunch) start(ctx context.Context, env *psecEnvironment, job windows.Handle) (windows.Handle, error) {
	reader, writer, err := psecPipe()
	if err != nil {
		return 0, fmt.Errorf("create PSEC startup pipe: %w", err)
	}
	defer reader.Close()
	defer writer.Close()
	process, err := launch.createSuspended(env, reader)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(process.Thread)
	resumed := false
	defer func() {
		if !resumed {
			windows.TerminateProcess(process.Process, 1)
			windows.WaitForSingleObject(process.Process, 5000)
			windows.CloseHandle(process.Process)
		}
	}()
	if err := windows.AssignProcessToJobObject(job, process.Process); err != nil {
		return 0, fmt.Errorf("assign PSEC job: %w", err)
	}
	if err := checkAppContainer(process.Process); err != nil {
		return 0, err
	}
	// NOTE: PSEC remaps standard handles and drops extra ones. Send the
	// child's actual stdin handle over its temporary startup stream.
	input, err := duplicatePSECStream(launch.streams[0], process.Process, false)
	if err != nil {
		return 0, fmt.Errorf("transfer PSEC stdin: %w", err)
	}
	message := psecHandoff{
		Input:       input,
		HostTemp:    os.TempDir(),
		PSECStartup: launch.startup,
		Version:     1,
		Parent:      os.Getpid(),
		Child:       int(process.ProcessId),
		Grants:      launch.grants,
	}
	if err := message.send(writer); err != nil {
		return 0, fmt.Errorf("send PSEC startup: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if _, err := windows.ResumeThread(process.Thread); err != nil {
		return 0, fmt.Errorf("resume PSEC process: %w", err)
	}
	resumed = true
	return process.Process, nil
}

func duplicatePSECStream(file *os.File, target windows.Handle, inherit bool) (windows.Handle, error) {
	source := windows.Handle(file.Fd())
	// NOTE: DuplicateHandle would turn a pseudo handle such as -1 into a
	// real handle to the supervisor instead of rejecting a closed stream.
	if source == 0 || source > math.MaxInt32 {
		return 0, windows.ERROR_INVALID_HANDLE
	}
	var handle windows.Handle
	err := windows.DuplicateHandle(windows.CurrentProcess(), source, target, &handle, 0, inherit, windows.DUPLICATE_SAME_ACCESS)
	runtime.KeepAlive(file)
	return handle, err
}

func (launch psecLaunch) createSuspended(env *psecEnvironment, reader *os.File) (windows.ProcessInformation, error) {
	var process windows.ProcessInformation
	application, err := windows.UTF16PtrFromString(launch.args[0])
	if err != nil {
		return process, err
	}
	command, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(launch.args))
	if err != nil {
		return process, err
	}
	cwd, err := windows.UTF16PtrFromString(launch.startup.WorkingDir)
	if err != nil {
		return process, err
	}

	attributes, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return process, err
	}
	defer attributes.Delete()
	if err := env.attach(attributes); err != nil {
		return process, err
	}

	// NOTE: Never mark the parent's original handles inheritable.
	var handles [3]windows.Handle
	parent := windows.CurrentProcess()
	for i, file := range []*os.File{reader, launch.streams[1], launch.streams[2]} {
		handles[i], err = duplicatePSECStream(file, parent, true)
		if err != nil {
			return process, fmt.Errorf("duplicate PSEC inherited handle %d: %w", i, err)
		}
		defer windows.CloseHandle(handles[i])
	}
	if err := attributes.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), unsafe.Sizeof(handles)); err != nil {
		return process, fmt.Errorf("set inherited handles: %w", err)
	}
	startup := windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Cb:        uint32(unsafe.Sizeof(windows.StartupInfoEx{})),
			Flags:     windows.STARTF_USESTDHANDLES,
			StdInput:  handles[0],
			StdOutput: handles[1],
			StdErr:    handles[2],
		},
		ProcThreadAttributeList: attributes.List(),
	}
	block, err := psecEnvironmentBlock()
	if err != nil {
		return process, err
	}
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED)
	if err := windows.CreateProcess(application, command, nil, nil, true, flags, &block[0], cwd, &startup.StartupInfo, &process); err != nil {
		return process, fmt.Errorf("create PSEC process: %w", err)
	}
	return process, nil
}

func psecEnvironmentBlock() ([]uint16, error) {
	for _, name := range []string{"SYSTEMROOT", "LOCALAPPDATA"} {
		if os.Getenv(name) == "" {
			return nil, fmt.Errorf("PSEC requires %s", name)
		}
	}
	entries := append(os.Environ(), startupPipeEnv+"=stdin")
	slices.SortFunc(entries, func(a, b string) int { return strings.Compare(strings.ToUpper(a), strings.ToUpper(b)) })
	var block []uint16
	for _, entry := range entries {
		encoded, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, err
		}
		block = append(block, encoded...)
	}
	return append(block, 0), nil
}

func waitPSEC(ctx context.Context, process windows.Handle) (int, error) {
	// NOTE: The console delivers Ctrl+C to both processes. Give the child
	// time to flush the session before terminating the job.
	var deadline time.Time
	for {
		status, err := windows.WaitForSingleObject(process, 250)
		if err != nil {
			return 0, fmt.Errorf("wait for PSEC process: %w", err)
		}
		if status == windows.WAIT_OBJECT_0 {
			var code uint32
			err := windows.GetExitCodeProcess(process, &code)
			return int(code), err
		}
		if ctx.Err() == nil {
			continue
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(5 * time.Second)
		}
		if time.Now().After(deadline) {
			return 1, nil
		}
	}
}

func drainPSECJob(job windows.Handle) error {
	// NOTE: TerminateJobObject is asynchronous. Keep the environment alive
	// until JobObjectBasicAccountingInformation reports no active processes.
	var accounting struct {
		Times                                 [4]int64
		PageFaults, Total, Active, Terminated uint32
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil); err != nil {
			return fmt.Errorf("query PSEC job: %w", err)
		}
		if accounting.Active == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("timed out stopping PSEC descendants")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
