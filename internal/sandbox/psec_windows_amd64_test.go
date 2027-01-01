package sandbox

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"github.com/NaturalSelect/angela/internal/sandbox/internal/psec"
)

func TestPSECStartupOnly(t *testing.T) {
	setSandboxStateForTest(t, false, false, nil)
	require.ErrorIs(t, New(false).EnterSandbox(Config{}), ErrNotSupported)
	require.Equal(t, Status{Backend: BackendPSEC}, CurrentStatus(false))
	work := t.TempDir()
	rules := Config{ReadWrite: []string{work}, AllowNetwork: true}.pathRules()
	setSandboxStateForTest(t, true, false, &rules)
	require.NoError(t, New(true).EnterSandbox(Config{ReadWrite: []string{filepath.Dir(work)}}))
	status := CurrentStatus(false)
	require.True(t, status.Active)
	require.Equal(t, []string{work}, status.WriteDirs)
	require.True(t, status.AllowsWriteDirectory(filepath.Join(work, ".angela")))
	require.False(t, status.AllowsWriteDirectory(work+"-sibling"))
}

func TestPSECMissingExport(t *testing.T) {
	t.Parallel()
	dll := windows.NewLazySystemDLL("kernel32.dll")
	present := dll.NewProc("GetCurrentProcess")
	missing := dll.NewProc("MissingPSECExport")
	for _, api := range []psecAPI{
		{querySupport: missing, createEnvironment: present, closeEnvironment: present},
		{querySupport: present, createEnvironment: missing, closeEnvironment: present},
		{querySupport: present, createEnvironment: present, closeEnvironment: missing},
	} {
		err := api.resolve()
		require.ErrorIs(t, err, ErrNotSupported)
		require.ErrorContains(t, err, missing.Name)
	}
	api := psecAPI{querySupport: present, createEnvironment: present, closeEnvironment: present, checkVersion: missing}
	require.NoError(t, api.resolve())
	require.NoError(t, api.probeVersion())
	require.Zero(t, api.support.Minor)

	api.checkVersion = dll.NewProc("invalid\x00name")
	require.Error(t, api.probeVersion())
}

func TestPSECRejectsUnsupportedHosts(t *testing.T) {
	t.Parallel()
	api := psecAPI{checkVersion: windows.NewLazySystemDLL("processmodel.dll").NewProc("IsProcessSecurityEnvironmentVersionSupported")}
	require.NoError(t, api.versionResult(0, 1))
	require.ErrorIs(t, api.versionResult(0, 0), ErrNotSupported)
	require.ErrorIs(t, api.versionResult(0x80070005, 1), windows.ERROR_ACCESS_DENIED)
	require.ErrorIs(t, api.versionResult(0x80004001, 0), ErrNotSupported)
	require.ErrorIs(t, psecResult("probe", 0x80004001), ErrNotSupported)
	require.ErrorIs(t, psecResult("create", 0x80070005), windows.ERROR_ACCESS_DENIED)
	require.ErrorContains(t, psecResult("create", 0x8000ffff), "0x8000FFFF")
	_, err := api.create(nil)
	require.Error(t, err)
	msg := psecHandoff{PSECStartup: PSECStartup{WorkingDir: strings.Repeat("a", maxStartupSize)}}
	require.Error(t, msg.send(io.Discard))
}

func TestPSECRejectsForgedLocator(t *testing.T) {
	t.Setenv(startupPipeEnv, "stdin")
	_, received, err := AcceptPSECStartup()
	require.Error(t, err)
	require.False(t, received)
	require.Empty(t, os.Getenv(startupPipeEnv))
	require.False(t, Enforced())
}

const psecTestRun = "-test.run=^TestPSECEnforcement$"

// NOTE: PSEC needs a local image, and the supervisor and child must use
// that same image even when the test runner was invoked through WSL.
func localPSECTest(t *testing.T) (string, bool) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	if !strings.HasPrefix(exe, `\\`) {
		return exe, true
	}
	root := t.TempDir()
	binary, err := os.ReadFile(exe)
	require.NoError(t, err)
	local := filepath.Join(root, "test helper.exe")
	require.NoError(t, os.WriteFile(local, binary, 0o700))
	cmd := exec.CommandContext(t.Context(), local, "-test.v", "-test.run=^"+t.Name()+"$")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	require.NoError(t, err)
	return "", false
}

func requirePSECHost(t *testing.T, needsDeny bool) *psecAPI {
	t.Helper()
	required := os.Getenv("ANGELA_TEST_PSEC") == "1"
	api, err := psecForLaunch()
	if errors.Is(err, ErrNotSupported) && !required {
		t.Skip(err)
	}
	require.NoError(t, err)
	t.Logf("PSEC host %d.%d, features=0x%X", psec.Major, api.support.Minor, api.support.Features)
	if needsDeny && !api.support.SupportsFilesystemDeny() {
		if required {
			t.Fatal("PSEC filesystem exclusions required")
		}
		t.Skip("PSEC filesystem exclusions unavailable")
	}
	return api
}

func logPSECPolicy(t *testing.T, wire []byte) {
	t.Helper()
	policy := psec.GetRootAsProcessSecurityEnvironment(wire, 0)
	version := policy.Version(nil)
	require.NotNil(t, version)
	t.Logf("PSEC policy %d.%d, networked=%t, exclusions=%d", version.Major(), version.Minor(), policy.NetworkPolicy(nil) != nil, policy.FsDenyLength())
}

func TestPSECEnforcement(t *testing.T) {
	if flag.Arg(0) == "psec-supervisor" {
		runPSECTestSupervisor(t)
		return
	}
	if flag.Arg(0) == "psec-probe" {
		probePSEC(t, flag.Args()[1:])
		return
	}

	version := windows.RtlGetVersion()
	t.Logf("Windows amd64 build %d, elevated=%t", version.BuildNumber, windows.GetCurrentProcessToken().IsElevated())
	api := requirePSECHost(t, true)
	exe, local := localPSECTest(t)
	if !local {
		return
	}
	root := longTestPath(t, t.TempDir())
	writeDir := filepath.Join(root, "write here")
	readDir := filepath.Join(root, "read only")
	control := filepath.Join(root, "outside")
	for _, dir := range []string{writeDir, readDir, control} {
		require.NoError(t, os.Mkdir(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture"), []byte("host"), 0o600))
	}
	attachment := filepath.Join(control, "attachment.txt")
	require.NoError(t, os.WriteFile(attachment, []byte("attachment"), 0o600))
	alias := filepath.Join(writeDir, "alias")
	require.NoError(t, os.Link(filepath.Join(control, "fixture"), alias))
	grants := Config{ReadWrite: []string{writeDir}, ReadOnly: []string{readDir}, ReadOnlyFiles: []string{attachment, exe}, AllowNetwork: true}
	policy := psec.FilesystemPolicy(grants.ReadWrite, append(grants.ReadOnly, grants.ReadOnlyFiles...), []string{alias})
	logPSECPolicy(t, policy)
	runProbe := func(t *testing.T, mode string, streams [3]*os.File) int {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		launch := psecLaunch{
			environ:  os.Environ(),
			hostTemp: os.TempDir(),
			args:     []string{exe, psecTestRun, "--", "psec-probe", mode, root, os.TempDir()},
			streams:  streams,
			startup:  PSECStartup{OriginalDir: root, WorkingDir: writeDir},
			grants:   grants,
		}
		code, err := launch.run(ctx, api, policy)
		require.NoError(t, err)
		return code
	}

	t.Run("redirected", func(t *testing.T) {
		permissions := func() []string {
			var result []string
			for _, path := range []string{writeDir, readDir, control, attachment, filepath.Join(writeDir, "fixture")} {
				sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
				require.NoError(t, err)
				require.NotEmpty(t, sd.String())
				result = append(result, sd.String())
			}
			return result
		}
		before := permissions()
		stdin, input, err := os.Pipe()
		require.NoError(t, err)
		defer stdin.Close()
		_, err = io.WriteString(input, "input\n")
		require.NoError(t, err)
		require.NoError(t, input.Close())
		output, err := os.CreateTemp(t.TempDir(), "output")
		require.NoError(t, err)
		defer output.Close()
		streams := [3]*os.File{stdin, output, output}
		code := runProbe(t, "redirected", streams)
		_, err = output.Seek(0, io.SeekStart)
		require.NoError(t, err)
		log, err := io.ReadAll(output)
		require.NoError(t, err)
		require.Zero(t, code, "%s", log)
		require.Contains(t, string(log), "stdout OK")
		require.Contains(t, string(log), "stderr OK")
		require.Contains(t, string(log), "grandchild OK")
		require.Equal(t, before, permissions())
		private, err := os.ReadFile(filepath.Join(writeDir, "temporary-file"))
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, err := os.Stat(string(private))
			return os.IsNotExist(err)
		}, 5*time.Second, 50*time.Millisecond, "private temporary file survived PSEC cleanup")
		for _, name := range []string{"redirected", "grandchild"} {
			data, err := os.ReadFile(filepath.Join(writeDir, name))
			require.NoError(t, err)
			require.Equal(t, name, string(data))
		}
	})

	t.Run("exit and descendant cleanup", func(t *testing.T) {
		code := runProbe(t, "exit", [3]*os.File{os.Stdin, os.Stdout, os.Stderr})
		require.Equal(t, 37, code)
		data, err := os.ReadFile(filepath.Join(writeDir, "pid"))
		require.NoError(t, err)
		pid, err := strconv.ParseUint(string(data), 10, 32)
		require.NoError(t, err)
		process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
		if !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			require.NoError(t, err)
			defer windows.CloseHandle(process)
			status, err := windows.WaitForSingleObject(process, 0)
			require.NoError(t, err)
			require.EqualValues(t, windows.WAIT_OBJECT_0, status)
		}
	})

	for _, mode := range []string{"cancel", "supervisor death"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, psecTestRun, "--", "psec-supervisor")
			cmd.Dir = t.TempDir()
			cmd.Stderr = os.Stderr
			input, err := cmd.StdinPipe()
			require.NoError(t, err)
			defer input.Close()
			output, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			var pid, grandchild uint32
			_, err = fmt.Fscanln(output, &pid, &grandchild)
			require.NoError(t, err)
			var processes []windows.Handle
			for _, id := range []uint32{pid, grandchild} {
				process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, id)
				require.NoError(t, err)
				defer windows.CloseHandle(process)
				processes = append(processes, process)
			}
			if mode == "cancel" {
				require.NoError(t, input.Close())
				require.NoError(t, cmd.Wait())
			} else {
				require.NoError(t, cmd.Process.Kill())
				require.Error(t, cmd.Wait())
			}
			for _, process := range processes {
				status, err := windows.WaitForSingleObject(process, 5000)
				require.NoError(t, err)
				require.EqualValues(t, windows.WAIT_OBJECT_0, status)
			}
		})
	}

	t.Run("unrelated inheritable handle", func(t *testing.T) {
		env, err := api.create(policy)
		require.NoError(t, err)
		defer env.close()
		job, err := newPSECJob()
		require.NoError(t, err)
		defer windows.CloseHandle(job)

		extra, err := os.Open(filepath.Join(control, "fixture"))
		require.NoError(t, err)
		defer extra.Close()
		require.NoError(t, windows.SetHandleInformation(windows.Handle(extra.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT))
		launch := psecLaunch{
			environ:  os.Environ(),
			hostTemp: os.TempDir(),
			args:     []string{exe, psecTestRun, "--", "psec-probe", "wait", root, os.TempDir()},
			streams:  [3]*os.File{os.Stdin, os.Stdout, os.Stderr},
			startup:  PSECStartup{OriginalDir: root, WorkingDir: writeDir},
			grants:   grants,
		}
		child := &psecProcess{environment: env, job: job}
		require.NoError(t, launch.start(t.Context(), child))
		defer windows.CloseHandle(child.handle)
		defer func() {
			require.NoError(t, windows.TerminateJobObject(job, 1))
			require.NoError(t, drainPSECJob(job))
		}()

		// NOTE: A leaked duplicate would block an exclusive open.
		require.NoError(t, extra.Close())
		path, err := windows.UTF16PtrFromString(extra.Name())
		require.NoError(t, err)
		file, err := windows.CreateFile(path, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
		require.NoError(t, err)
		require.NoError(t, windows.CloseHandle(file))
		status, err := windows.WaitForSingleObject(child.handle, 0)
		require.NoError(t, err)
		require.EqualValues(t, windows.WAIT_TIMEOUT, status)
	})

	t.Run("failed launch", func(t *testing.T) {
		launch := psecLaunch{
			args:     []string{filepath.Join(writeDir, "missing.exe")},
			environ:  os.Environ(),
			hostTemp: os.TempDir(),
			streams:  [3]*os.File{os.Stdin, os.Stdout, os.Stderr},
			startup:  PSECStartup{WorkingDir: writeDir},
		}
		_, err := launch.run(t.Context(), api, policy)
		require.ErrorContains(t, err, "create PSEC process")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = launch.run(ctx, api, policy)
		require.ErrorIs(t, err, context.Canceled)
		closed, err := os.Open(exe)
		require.NoError(t, err)
		require.NoError(t, closed.Close())
		_, err = duplicatePSECStream(closed, windows.CurrentProcess(), false)
		require.ErrorIs(t, err, windows.ERROR_INVALID_HANDLE)

		launch.args = []string{exe, psecTestRun, "--", "psec-probe", "wait", root, os.TempDir()}
		env, err := api.create(policy)
		require.NoError(t, err)
		defer env.close()
		attributes, err := windows.NewProcThreadAttributeList(1)
		require.NoError(t, err)
		defer attributes.Delete()
		require.NoError(t, env.attach(attributes))
		require.ErrorContains(t, env.attach(attributes), "attach PSEC environment")
		err = launch.start(t.Context(), &psecProcess{environment: env})
		require.ErrorContains(t, err, "assign PSEC job")

		launch.streams[0] = closed
		_, err = launch.run(t.Context(), api, policy)
		require.ErrorContains(t, err, "transfer PSEC stdin")
		launch.streams[0] = os.Stdin
		launch.grants.ReadOnly = []string{strings.Repeat("x", maxStartupSize)}
		_, err = launch.run(t.Context(), api, policy)
		require.ErrorContains(t, err, "exceeds pipe capacity")
		_, err = waitPSEC(t.Context(), 0)
		require.ErrorIs(t, err, windows.ERROR_INVALID_HANDLE)
	})

	t.Run("console", func(t *testing.T) {
		input, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
		if err != nil && os.Getenv("ANGELA_TEST_PSEC") != "1" {
			t.Skipf("no console: %v", err)
		}
		require.NoError(t, err)
		defer input.Close()
		output, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
		require.NoError(t, err)
		defer output.Close()
		streams := [3]*os.File{input, output, output}
		code := runProbe(t, "console", streams)
		require.Zero(t, code)
	})
}

func runPSECTestSupervisor(t *testing.T) {
	_, received, err := AcceptPSECStartup()
	require.NoError(t, err)
	if received {
		child := exec.Command(os.Args[0], psecTestRun, "--", "psec-probe", "wait", "", "")
		require.NoError(t, child.Start())
		fmt.Println(os.Getpid(), child.Process.Pid)
		require.NoError(t, child.Wait())
		return
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// NOTE: The test driver closes this pipe after opening both process handles.
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	code, err := LaunchPSEC(ctx, cwd, Config{ReadWrite: []string{cwd}, AllowNetwork: true})
	require.NoError(t, err)
	require.Equal(t, 1, code)
}

func probePSEC(t *testing.T, args []string) {
	t.Helper()
	require.Len(t, args, 3)
	mode, root, hostTemp := args[0], args[1], args[2]
	require.NoError(t, checkAppContainer(windows.CurrentProcess()))
	if mode == "wait" {
		time.Sleep(30 * time.Second)
		return
	}
	startup, received, err := AcceptPSECStartup()
	require.NoError(t, err)
	require.Equal(t, mode != "grandchild", received)
	require.Empty(t, os.Getenv(startupPipeEnv))
	if received {
		require.Equal(t, root, startup.OriginalDir)
		require.Equal(t, filepath.Join(root, "write here"), startup.WorkingDir)
		require.True(t, Enforced())
	}

	if mode == "exit" {
		child := exec.Command(os.Args[0], psecTestRun, "--", "psec-probe", "wait", root, hostTemp)
		require.NoError(t, child.Start())
		require.NoError(t, os.WriteFile("pid", []byte(strconv.Itoa(child.Process.Pid)), 0o600))
		os.Exit(37)
	}

	if mode == "console" {
		for _, stream := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
			var flags uint32
			require.NoError(t, windows.GetConsoleMode(windows.Handle(stream.Fd()), &flags))
		}
		return
	}

	if mode == "redirected" {
		data, err := io.ReadAll(os.Stdin)
		require.NoError(t, err)
		require.Equal(t, "input\n", string(data))
		fmt.Fprintln(os.Stdout, "stdout OK")
		fmt.Fprintln(os.Stderr, "stderr OK")
	}

	readDir := filepath.Join(root, "read only")
	writeDir := filepath.Join(root, "write here")
	control := filepath.Join(root, "outside")
	for _, dir := range []string{readDir, writeDir} {
		data, err := os.ReadFile(filepath.Join(dir, "fixture"))
		require.NoError(t, err)
		require.Equal(t, "host", string(data))
	}
	attachment := filepath.Join(control, "attachment.txt")
	data, err := os.ReadFile(attachment)
	require.NoError(t, err)
	require.Equal(t, "attachment", string(data))
	require.NoError(t, os.WriteFile(filepath.Join(writeDir, mode), []byte(mode), 0o600))
	_, err = os.ReadFile(filepath.Join(control, "fixture"))
	require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED)
	for _, path := range []string{filepath.Join(control, "fixture"), filepath.Join(readDir, "fixture"), attachment, filepath.Join(writeDir, "alias")} {
		file, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err == nil {
			file.Close()
			t.Fatalf("unexpected write access to %s", path)
		}
		require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED, "write to %s", path)
	}
	require.False(t, strings.EqualFold(filepath.Clean(hostTemp), filepath.Clean(os.TempDir())), "host temp was not redirected")
	temp, err := os.CreateTemp("", "psec-probe")
	require.NoError(t, err)
	require.NoError(t, temp.Close())
	if mode == "redirected" {
		require.NoError(t, os.WriteFile("temporary-file", []byte(temp.Name()), 0o600))
	}
	if mode == "grandchild" {
		fmt.Println("grandchild OK")
		return
	}
	child := exec.CommandContext(t.Context(), os.Args[0], psecTestRun, "--", "psec-probe", "grandchild", root, hostTemp)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	require.NoError(t, child.Run())
}
