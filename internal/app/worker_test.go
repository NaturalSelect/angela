package app

import (
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/shell"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/skills"
)

func connectTestWorker(t *testing.T, app *App) *shim.Peer {
	t.Helper()
	logger, writer, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})

	parent, child := net.Pipe()
	w := &worker{ctx: t.Context()}
	peer := shim.NewPeer(child, child, w.Handle)
	w.peer = peer
	client := shim.NewPeer(parent, parent, func(ctx context.Context, method string, data []byte) ([]byte, error) {
		// NOTE: Both ends share the same logger. Don't echo logs back to it.
		if method == "app.log" {
			return nil, nil
		}
		return app.workerEvent(ctx, method, data)
	})
	t.Cleanup(func() {
		defer client.Close()
		defer peer.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, w.Shutdown(ctx))
	})
	return client
}

func workerSettings(t *testing.T) config.ExecutionSettings {
	t.Helper()
	return config.ExecutionSettings{Directory: t.TempDir(), Options: &config.Options{DataDirectory: t.TempDir()}}
}

func TestWorkerInstallAndEnvironment(t *testing.T) {
	const name = "ANGELA_TEST_WORKER_VALUE"
	t.Setenv(name, "original")
	ctx := t.Context()
	client := connectTestWorker(t, &App{})
	settings := workerSettings(t)
	settings.Environment = map[string]string{name: "installed"}
	invalid := settings
	invalid.Hooks = map[string][]config.HookConfig{"PreToolUse": {{}}}
	require.ErrorContains(t, client.Request(ctx, "app.install", invalid, nil), "command is required")
	require.ErrorContains(t, client.Request(ctx, "shell.run", shellRequest{Command: "echo early"}, nil), shim.ErrUnavailable.Error())
	require.Equal(t, "original", os.Getenv(name))

	require.NoError(t, client.Request(ctx, "app.install", settings, nil))
	require.Equal(t, "installed", os.Getenv(name))
	require.ErrorContains(t, client.Request(ctx, "app.env", EnvChange{Name: "angela_psec_startup", Value: "bad"}, nil), "reserved")
	require.NoError(t, client.Request(ctx, "app.env", EnvChange{Name: name, Value: "updated"}, nil))
	var reply shellReply
	require.NoError(t, client.Request(ctx, "shell.run", shellRequest{Command: "echo $" + name}, &reply))
	require.Equal(t, "updated\n", string(reply.Tail))
	require.NoError(t, client.Request(ctx, "app.env", EnvChange{Name: name, Remove: true}, nil))
	_, present := os.LookupEnv(name)
	require.False(t, present)

	require.ErrorContains(t, client.Request(ctx, "app.install", invalid, nil), "command is required")
	settings.Environment = map[string]string{name: "reloaded"}
	require.NoError(t, client.Request(ctx, "app.install", settings, nil))
	require.Equal(t, "reloaded", os.Getenv(name))
}

func TestWorkerIdleRequiresCollectingJobOutput(t *testing.T) {
	manager := shell.GetBackgroundShellManager()
	job, err := manager.Start(t.Context(), t.Name(), t.TempDir(), nil, "echo done", "")
	require.NoError(t, err)
	t.Cleanup(func() { manager.Kill(job.ID, t.Name()) })
	job.Wait()

	var w worker
	require.ErrorContains(t, w.Idle(), "background jobs")
	stdout, _, done, err := job.GetOutput()
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, "done\n", stdout)
	require.NoError(t, manager.Remove(job.ID, t.Name()))
	require.NoError(t, w.Idle())
}

func TestWorkerRunOutput(t *testing.T) {
	ctx := t.Context()
	settings := workerSettings(t)
	client := connectTestWorker(t, &App{})
	require.NoError(t, client.Request(ctx, "app.install", settings, nil))
	path := filepath.Join(settings.Directory, "result.txt")
	require.NoError(t, os.WriteFile(path, []byte("previous result"), 0o600))
	_, err := client.Call(ctx, "app.openOutput", []byte(path))
	require.NoError(t, err)
	other := filepath.Join(settings.Directory, "other.txt")
	_, err = client.Call(ctx, "app.openOutput", []byte(other))
	require.ErrorContains(t, err, "already open")
	require.NoFileExists(t, other)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "previous result", string(before))

	_, err = client.Call(ctx, "app.saveOutput", []byte("  done\n\n"))
	require.NoError(t, err)
	_, err = client.Call(ctx, "app.saveOutput", []byte("duplicate"))
	require.ErrorContains(t, err, "no output file open")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "done\n", string(after))
	_, err = client.Call(ctx, "app.openOutput", []byte(path))
	require.NoError(t, err)
	_, err = client.Call(ctx, "app.saveOutput", []byte(" \n"))
	require.NoError(t, err)
	empty, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestWorkerShellProgress(t *testing.T) {
	ctx := t.Context()
	settings := workerSettings(t)
	app := &App{}
	client := connectTestWorker(t, app)
	require.NoError(t, client.Request(ctx, "app.install", settings, nil))
	const chunkSize = 1 << 20
	content := strings.Repeat("x", chunkSize-1) + "界"
	require.NoError(t, os.WriteFile(filepath.Join(settings.Directory, "data"), []byte(content), 0o600))
	var chunks []string
	app.progress.Store("large", func(text string) { chunks = append(chunks, text) })
	var reply shellReply
	in := shellRequest{ID: "large", Command: "cat data; exit 7"}
	require.NoError(t, client.Request(ctx, "shell.run", in, &reply))
	require.Equal(t, 7, reply.ExitCode)
	require.Len(t, chunks, 2)
	require.Len(t, chunks[0], chunkSize)
	require.Equal(t, content, strings.Join(chunks, ""))
	require.Empty(t, reply.Tail)

	app.progress.Delete(in.ID)
	require.ErrorContains(t, client.Request(ctx, "shell.run", in, &reply), "unknown shell progress request")
	in = shellRequest{ID: "expired", Stream: true, Command: "echo short"}
	require.NoError(t, client.Request(ctx, "shell.run", in, &reply))
	require.Equal(t, "short\n", string(reply.Tail))
}

func TestWorkerWorkspaceInitialization(t *testing.T) {
	ctx := t.Context()
	settings := workerSettings(t)
	client := connectTestWorker(t, &App{})
	require.NoError(t, client.Request(ctx, "app.install", settings, nil))
	writeReloadSkill(t, settings.Directory, "local")
	path := filepath.Join(settings.Directory, "local", skills.SkillFileName)
	var content []byte
	require.NoError(t, client.Request(ctx, "workspace.readSkill", skills.SkillFile{Path: path}, &content))
	require.Contains(t, string(content), "name: local")
	var needsInit bool
	require.NoError(t, client.Request(ctx, "workspace.projectNeedsInitialization", nil, &needsInit))
	require.True(t, needsInit)
	require.NoError(t, client.Request(ctx, "workspace.markProjectInitialized", nil, nil))
	require.NoError(t, client.Request(ctx, "workspace.projectNeedsInitialization", nil, &needsInit))
	require.False(t, needsInit)
}

func TestWorkerAttachmentLimit(t *testing.T) {
	ctx := t.Context()
	settings := workerSettings(t)
	client := connectTestWorker(t, &App{})
	require.NoError(t, client.Request(ctx, "app.install", settings, nil))
	recording := []byte("ID3\x00\xff")
	path := filepath.Join(settings.Directory, "voice.mp3")
	require.NoError(t, os.WriteFile(path, recording, 0o600))
	request := attachmentRequest{Path: path, Remaining: int64(len(recording))}
	body, err := json.Marshal(request)
	require.NoError(t, err)
	packed, err := client.Call(ctx, "app.attachment", body)
	require.NoError(t, err)
	var file message.Attachment
	var content []byte
	require.NoError(t, shim.Unpack(packed, &file, &content))
	require.Equal(t, message.MIMEMP3, file.MimeType)
	require.Equal(t, recording, content)
	request.Remaining--
	require.ErrorContains(t, client.Request(ctx, "app.attachment", request, nil), "exceeds the recording limit")
}

func TestWorkerLanguageServerTracking(t *testing.T) {
	before := lspStates.Copy()
	t.Cleanup(func() { lspStates.Reset(before) })
	ctx := t.Context()
	settings := workerSettings(t)
	const name = "test-worker-lsp"
	settings.LSP = config.LSPs{name: {Command: "test-worker-lsp", FileTypes: []string{"worker"}}}
	app := &App{}
	client := connectTestWorker(t, app)
	require.NoError(t, client.Request(ctx, "app.install", settings, nil))
	outside := filepath.Join(t.TempDir(), "file.worker")
	require.NoError(t, client.Request(ctx, "lsp.track", map[string]string{name: outside}, nil))
	info, ok := GetLSPState(name)
	require.True(t, ok)
	require.Equal(t, lsp.StateUnstarted, info.State)
	require.NoError(t, client.Request(ctx, "lsp.start", outside, nil))
	var status map[string]lsp.ServerSnapshot
	require.NoError(t, client.Request(ctx, "lsp.status", nil, &status))
	require.Empty(t, status)
	require.NoError(t, client.Request(ctx, "lsp.stop", nil, nil))
	lspStates.Del(name)
	require.NoError(t, client.Request(ctx, "lsp.track", nil, nil))
	require.NotContains(t, GetLSPStates(), name)
}
