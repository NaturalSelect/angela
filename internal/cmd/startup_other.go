//go:build !windows

package cmd

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
)

func startWorkspaceCommand() {}

func configureStartup() {
	rootCmd.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		if cmd.Flags().Lookup("sandbox") == nil {
			_ = godotenv.Load()
		}
	}
	run := runCmd.RunE
	runCmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := routeRunFiles(cmd); err != nil {
			return err
		}
		return run(cmd, args)
	}
	if _, child := os.LookupEnv(runFilesEnv); !child {
		startDebugServer()
	}
}

const runFilesEnv = "ANGELA_RUN_FILE_PARENT"

func routeRunFiles(cmd *cobra.Command) error {
	if runFilesFromFlags(cmd).empty() {
		return nil
	}
	// NOTE: This selects the file transport only. The child still performs
	// all normal fixed-policy startup checks before requesting any data.
	if parent, ok := os.LookupEnv(runFilesEnv); ok {
		if err := os.Unsetenv(runFilesEnv); err != nil {
			return err
		}
		if parent != strconv.Itoa(os.Getppid()) {
			return errors.New("unexpected run file launcher")
		}
		var streams [2]*os.File
		for i := range streams {
			fd := 3 + i
			syscall.CloseOnExec(fd)
			streams[i] = os.NewFile(uintptr(fd), "run-pipe")
			info, err := streams[i].Stat()
			if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
				return errors.New("invalid run file pipe")
			}
		}
		connectRunFiles(cmd, streams[0], streams[1])
		return nil
	}
	if override := optionalBoolFlag(cmd, "sandbox"); override != nil && !*override {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM)
	defer stop()
	cmd.SetContext(ctx)
	cwd, _ := cmd.Flags().GetString("cwd")
	code, err := launchWithRunFiles(cmd, cwd, func(in, out *os.File) (waitRun, error) {
		child := exec.CommandContext(cmd.Context(), exe, os.Args[1:]...)
		child.Env = append(os.Environ(), runFilesEnv+"="+strconv.Itoa(os.Getpid()))
		child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
		child.ExtraFiles = []*os.File{in, out}
		child.Cancel = func() error { return child.Process.Signal(os.Interrupt) }
		child.WaitDelay = 5 * time.Second
		if err := child.Start(); err != nil {
			return nil, err
		}
		return func() (int, error) {
			err := child.Wait()
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() > 0 {
				return exit.ExitCode(), nil
			}
			return 0, err
		}, nil
	})
	if err != nil {
		return err
	}
	os.Exit(code)
	return nil
}
