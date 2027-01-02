package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
)

func acceptWindowsSandbox(cmd *cobra.Command) (bool, error) {
	startup, received, err := sandbox.AcceptPSECStartup()
	if err != nil || !received {
		return false, err
	}
	if err := cmd.Flags().Set("cwd", startup.WorkingDir); err != nil {
		return false, err
	}
	if startup.Execution == nil {
		return false, errors.New("missing PSEC execution handoff")
	}
	fixed := fixedWorker{
		dataDir:   startup.Execution.DataDir,
		globalDir: config.GlobalWorkspaceDir(),
		connect: func(ctx context.Context) (*shim.Supervisor, error) {
			return shim.AttachFixedWorker(ctx, startup.Execution)
		},
	}
	cmd.SetContext(context.WithValue(cmd.Context(), fixedWorkerKey{}, fixed))
	needsFiles := cmd == runCmd && !runFilesFromFlags(cmd).empty()
	if needsFiles != (startup.RunPipes[0] != nil) {
		return false, fmt.Errorf("inconsistent PSEC run file handoff")
	}
	if needsFiles {
		connectRunFiles(cmd, startup.RunPipes[0], startup.RunPipes[1])
	}
	return true, nil
}

func launchWindowsSandbox(cmd *cobra.Command, startup config.SandboxStartup) (int, error) {
	if disabled, _ := cmd.Flags().GetBool("sandbox-no-network"); disabled {
		return 0, fmt.Errorf("PSEC cannot restrict only child networking; drop --sandbox-no-network: %w", sandbox.ErrNotSupported)
	}
	if sockets, _ := cmd.Flags().GetBool("sandbox-allow-docker-socket"); sockets {
		return 0, fmt.Errorf("PSEC cannot grant container sockets; drop --sandbox-allow-docker-socket: %w", sandbox.ErrNotSupported)
	}
	original, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	cwd, _ := cmd.Flags().GetString("cwd")
	if cwd == "" {
		cwd = original
	}
	cwd, err = sandbox.PSECPath(original, cwd)
	if err != nil {
		return 0, err
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("working directory %q is not a directory", cwd)
	}
	global := startup.GlobalDirectory
	if !filepath.IsAbs(global) {
		return 0, fmt.Errorf("Windows sandbox requires an absolute global config directory: %q", global)
	}
	global, err = sandbox.EnsurePSECDirectory(original, global)
	if err != nil {
		return 0, err
	}
	data, _ := cmd.Flags().GetString("data-dir")
	if data == "" {
		data = startup.DataDirectory
		if strings.ContainsAny(data, "$`") || strings.Count(data, "%") >= 2 {
			return 0, fmt.Errorf("Windows sandbox requires a static data directory; use --data-dir")
		}
	}
	if data != "" {
		data, err = sandbox.EnsurePSECDirectory(cwd, data)
		if err != nil {
			return 0, err
		}
	}
	cfg := windowsGrants(cwd, data, global)
	cfg.ProtectedFiles = startup.TrustedConfigFiles()
	cfg = applySandboxFlags(cfg, cmd, cwd, startup.Permissions)
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, err
	}
	policy, err := sandbox.PreparePolicy(cwd, home, sandbox.Policy{Enabled: true, Config: cfg}, statePaths(data, global)...)
	if err != nil {
		return 0, err
	}
	start := func(in, out *os.File) (waitRun, error) {
		worker, reap, err := shim.StartFixedWorker(cwd, data, policy.Config)
		if err != nil {
			return nil, err
		}
		host := fixedHostConfig(policy.Config, global)
		wait, err := sandbox.StartPSEC(cmd.Context(), cwd, host, [2]*os.File{in, out}, worker)
		for _, pipe := range worker.Pipes {
			pipe.Close()
		}
		if err != nil {
			return nil, errors.Join(err, reap())
		}
		return func() (int, error) {
			code, err := wait()
			return code, errors.Join(err, reap())
		}, nil
	}
	if cmd == runCmd && !runFilesFromFlags(cmd).empty() {
		return launchWithRunFiles(cmd, cwd, start)
	}
	wait, err := start(nil, nil)
	if err != nil {
		return 0, err
	}
	return wait()
}
