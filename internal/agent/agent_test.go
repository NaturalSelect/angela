package agent

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/x/vcr"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/joho/godotenv/autoload"
)

func TestMain(m *testing.M) {
	if shim.IsWorker(os.Args) {
		if err := shim.Serve(os.Args, newExecutionTestRuntime); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	slog.SetLogLoggerLevel(slog.LevelError)

	if err := redirectRecordingTraffic(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Isolate the global config layer for the whole package. config.Init
	// merges it underneath the project config the fixtures write, so a
	// developer's or CI runner's own angela.json — a denied tool entry
	// is enough — lands in Options.DisabledTools and strips tools the
	// tests assert on. Process-wide rather than per-test because
	// t.Setenv cannot be used from parallel tests.
	globalDir, err := os.MkdirTemp("", "angela-agent-global-*")
	if err != nil {
		panic(err)
	}
	os.Setenv("ANGELA_GLOBAL_CONFIG", globalDir)

	m.Run()

	os.RemoveAll(globalDir)
}

var modelPairs = []modelPair{
	{"deepseek-flash", openAICompatBuilder("deepseek-flash"), openAICompatBuilder("deepseek-flash")},
}

func getModels(t *testing.T, r *vcr.Recorder, pair modelPair) (fantasy.LanguageModel, fantasy.LanguageModel) {
	large, err := pair.largeModel(t, r)
	require.NoError(t, err)
	small, err := pair.smallModel(t, r)
	require.NoError(t, err)
	return large, small
}

func setupAgent(t *testing.T, pair modelPair) (SessionAgent, resolvedAgent, fakeEnv) {
	r := vcr.NewRecorder(t)
	large, small := getModels(t, r, pair)
	env := testEnv(t)

	createSimpleGoProject(t, env.workingDir)
	agent, resolved, err := coderAgent(r, env, large, small)
	require.NoError(t, err)
	return agent, resolved, env
}

type transcriptSearchTool struct{ fantasy.AgentTool }

func (transcriptSearchTool) MCP() string         { return "team_docs" }
func (transcriptSearchTool) MCPToolName() string { return "search" }

func TestRunStoresMCPIdentity(t *testing.T) {
	t.Parallel()

	const name = toolnames.MCPPrefix + "team_docs_search"
	env := testEnv(t)
	coord := coordinator{
		cfg:         config.NewTestStore(&config.Config{Options: &config.Options{DataDirectory: t.TempDir()}}),
		permissions: env.permissions,
	}
	tool := transcriptSearchTool{tools.NewTool(name, "Search documents", func(context.Context, struct{}, fantasy.ToolCall) tools.Result {
		return tools.Ok("found")
	})}
	wrapped := coord.wrapTools([]fantasy.AgentTool{tool}, nil, nil)
	model := &singleToolCallModel{toolName: name, toolInput: "{}"}
	a, resolved := testSessionAgent(env, model, nil, "", wrapped...)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	_, err = a.Run(t.Context(), SessionAgentCall{Agent: resolved, SessionID: sess.ID, Prompt: "search"})
	require.NoError(t, err)
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	var calls []message.ToolCall
	for _, msg := range msgs {
		calls = append(calls, msg.ToolCalls()...)
	}
	require.Len(t, calls, 1)
	require.Equal(t, name, calls[0].Name)
	require.Equal(t, "team_docs", calls[0].MCPServer)
	require.Equal(t, "search", calls[0].MCPTool)
}

func useStableDirectoryListings(t *testing.T) {
	t.Helper()

	// NOTE: The next model request includes ls output. Keep the names, not
	// timestamps, owners, or link counts from the host running the test.
	const script = `#!/bin/sh
case "$1" in
    -la|-al) shift; set -- -1a "$@" ;;
    -l)      shift; set -- -1 "$@" ;;
esac
LC_ALL=C command -p ls "$@"
`
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ls"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestCoderDirectoryListings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("coder recordings use a POSIX shell")
	}
	useStableDirectoryListings(t)
	dir := t.TempDir()
	for _, name := range []string{".hidden", "two words"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
	}

	for _, flag := range []string{"-la", "-al"} {
		out, err := exec.CommandContext(t.Context(), "ls", flag, dir).Output()
		require.NoError(t, err)
		require.Equal(t, ".\n..\n.hidden\ntwo words\n", string(out))
	}
	out, err := exec.CommandContext(t.Context(), "ls", "-l", dir).Output()
	require.NoError(t, err)
	require.Equal(t, "two words\n", string(out))
}

func TestCoderAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows for now")
	}

	useStableDirectoryListings(t)
	for _, pair := range modelPairs {
		t.Run(pair.name, func(t *testing.T) {
			t.Run("simple test", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "Hello",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)
				// Should have the agent and user message
				assert.Equal(t, len(msgs), 2)
			})
			t.Run("read a file", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)
				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "Read the go mod",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})

				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)
				foundFile := false
				var tcID string
			out:
				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Read {
								tcID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == tcID {
								if strings.Contains(tr.Content, "module example.com/testproject") {
									foundFile = true
									break out
								}
							}
						}
					}
				}
				require.True(t, foundFile)
			})
			t.Run("update a file", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "update the main.go file by changing the print to say hello from angela",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundRead := false
				foundWrite := false
				var readTCID, writeTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Read {
								readTCID = tc.ID
							}
							if tc.Name == toolnames.Edit || tc.Name == toolnames.Write {
								writeTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == readTCID {
								foundRead = true
							}
							if tr.ToolCallID == writeTCID {
								foundWrite = true
							}
						}
					}
				}

				require.True(t, foundRead, "Expected to find a read operation")
				require.True(t, foundWrite, "Expected to find a write operation")

				mainGoPath := filepath.Join(env.workingDir, "main.go")
				content, err := os.ReadFile(mainGoPath)
				require.NoError(t, err)
				require.Contains(t, strings.ToLower(string(content)), "hello from angela")
			})
			t.Run("bash tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "use bash to create a file named test.txt with content 'hello bash'. do not print its timestamp",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundBash := false
				var bashTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Bash {
								bashTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == bashTCID {
								foundBash = true
							}
						}
					}
				}

				require.True(t, foundBash, "Expected to find a bash operation")

				testFilePath := filepath.Join(env.workingDir, "test.txt")
				content, err := os.ReadFile(testFilePath)
				require.NoError(t, err)
				require.Contains(t, string(content), "hello bash")
			})
			t.Run("download tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "download the file from https://example-files.online-convert.com/document/txt/example.txt and save it as example.txt",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundDownload := false
				var downloadTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Download {
								downloadTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == downloadTCID {
								foundDownload = true
							}
						}
					}
				}

				require.True(t, foundDownload, "Expected to find a download operation")

				examplePath := filepath.Join(env.workingDir, "example.txt")
				_, err = os.Stat(examplePath)
				require.NoError(t, err, "Expected example.txt file to exist")
			})
			t.Run("fetch tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "fetch the content from https://example-files.online-convert.com/website/html/example.html and tell me if it contains the word 'John Doe'",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundFetch := false
				var fetchTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Fetch {
								fetchTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == fetchTCID {
								foundFetch = true
							}
						}
					}
				}

				require.True(t, foundFetch, "Expected to find a fetch operation")
			})
			t.Run("glob tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "use glob to find all .go files in the current directory",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundGlob := false
				var globTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Glob {
								globTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == globTCID {
								foundGlob = true
								require.Contains(t, tr.Content, "main.go", "Expected glob to find main.go")
							}
						}
					}
				}

				require.True(t, foundGlob, "Expected to find a glob operation")
			})
			t.Run("grep tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "use grep to search for the word 'package' in go files",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundGrep := false
				var grepTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Grep {
								grepTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == grepTCID {
								foundGrep = true
								require.Contains(t, tr.Content, "main.go", "Expected grep to find main.go")
							}
						}
					}
				}

				require.True(t, foundGrep, "Expected to find a grep operation")
			})
			t.Run("ls tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "use the LS tool to list the files in the current directory",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundLS := false
				var lsTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.LS {
								lsTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == lsTCID {
								foundLS = true
								require.Contains(t, tr.Content, "main.go", "Expected ls to list main.go")
								require.Contains(t, tr.Content, "go.mod", "Expected ls to list go.mod")
							}
						}
					}
				}

				require.True(t, foundLS, "Expected to find an ls operation")
			})
			t.Run("multiedit tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "use multiedit to change 'Hello, World!' to 'Hello, Angela!' and add a comment '// Greeting' above the fmt.Println line in main.go",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundMultiEdit := false
				var multiEditTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.MultiEdit {
								multiEditTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == multiEditTCID {
								foundMultiEdit = true
							}
						}
					}
				}

				require.True(t, foundMultiEdit, "Expected to find a multiedit operation")

				mainGoPath := filepath.Join(env.workingDir, "main.go")
				content, err := os.ReadFile(mainGoPath)
				require.NoError(t, err)
				require.Contains(t, string(content), "Hello, Angela!", "Expected file to contain 'Hello, Angela!'")
			})
			t.Run("sourcegraph tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "use sourcegraph to search for 'func main' in Go repositories",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundSourcegraph := false
				var sourcegraphTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Sourcegraph {
								sourcegraphTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == sourcegraphTCID {
								foundSourcegraph = true
							}
						}
					}
				}

				require.True(t, foundSourcegraph, "Expected to find a sourcegraph operation")
			})
			t.Run("write tool", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "use write to create a new file called config.json with content '{\"name\": \"test\", \"version\": \"1.0.0\"}'",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				foundWrite := false
				var writeTCID string

				for _, msg := range msgs {
					if msg.Role == message.Assistant {
						for _, tc := range msg.ToolCalls() {
							if tc.Name == toolnames.Write {
								writeTCID = tc.ID
							}
						}
					}
					if msg.Role == message.Tool {
						for _, tr := range msg.ToolResults() {
							if tr.ToolCallID == writeTCID {
								foundWrite = true
							}
						}
					}
				}

				require.True(t, foundWrite, "Expected to find a write operation")

				configPath := filepath.Join(env.workingDir, "config.json")
				content, err := os.ReadFile(configPath)
				require.NoError(t, err)
				require.Contains(t, string(content), "test", "Expected config.json to contain 'test'")
				require.Contains(t, string(content), "1.0.0", "Expected config.json to contain '1.0.0'")
			})
			t.Run("parallel tool calls", func(t *testing.T) {
				agent, resolved, env := setupAgent(t, pair)

				session, err := env.sessions.Create(t.Context(), "New Session")
				require.NoError(t, err)

				res, err := agent.Run(t.Context(), SessionAgentCall{
					Agent:           resolved,
					Prompt:          "use glob to find all .go files and use ls to list the current directory, it is very important that you run both tool calls in parallel",
					SessionID:       session.ID,
					MaxOutputTokens: 10000,
				})
				require.NoError(t, err)
				assert.NotNil(t, res)

				msgs, err := env.messages.List(t.Context(), session.ID)
				require.NoError(t, err)

				var assistantMsg *message.Message
				var toolMsgs []message.Message

				for _, msg := range msgs {
					if msg.Role == message.Assistant && len(msg.ToolCalls()) > 0 {
						assistantMsg = &msg
					}
					if msg.Role == message.Tool {
						toolMsgs = append(toolMsgs, msg)
					}
				}

				require.NotNil(t, assistantMsg, "Expected to find an assistant message with tool calls")
				require.NotNil(t, toolMsgs, "Expected to find a tool message")

				toolCalls := assistantMsg.ToolCalls()
				require.GreaterOrEqual(t, len(toolCalls), 2, "Expected at least 2 tool calls in parallel")

				foundGlob := false
				foundLS := false
				var globTCID, lsTCID string

				for _, tc := range toolCalls {
					if tc.Name == toolnames.Glob {
						foundGlob = true
						globTCID = tc.ID
					}
					if tc.Name == toolnames.LS {
						foundLS = true
						lsTCID = tc.ID
					}
				}

				require.True(t, foundGlob, "Expected to find a glob tool call")
				require.True(t, foundLS, "Expected to find an ls tool call")

				require.GreaterOrEqual(t, len(toolMsgs), 2, "Expected at least 2 tool results in the same message")

				foundGlobResult := false
				foundLSResult := false

				for _, msg := range toolMsgs {
					for _, tr := range msg.ToolResults() {
						if tr.ToolCallID == globTCID {
							foundGlobResult = true
							require.Contains(t, tr.Content, "main.go", "Expected glob result to contain main.go")
							require.False(t, tr.IsError, "Expected glob result to not be an error")
						}
						if tr.ToolCallID == lsTCID {
							foundLSResult = true
							require.Contains(t, tr.Content, "main.go", "Expected ls result to contain main.go")
							require.False(t, tr.IsError, "Expected ls result to not be an error")
						}
					}
				}

				require.True(t, foundGlobResult, "Expected to find glob tool result")
				require.True(t, foundLSResult, "Expected to find ls tool result")
			})
		})
	}
}

func makeTestTodos(n int) []session.Todo {
	todos := make([]session.Todo, n)
	for i := range n {
		todos[i] = session.Todo{
			Status:  session.TodoStatusPending,
			Content: fmt.Sprintf("Task %d: Implement feature with some description that makes it realistic", i),
		}
	}
	return todos
}

func BenchmarkBuildSummaryPrompt(b *testing.B) {
	cases := []struct {
		name     string
		numTodos int
	}{
		{"0todos", 0},
		{"5todos", 5},
		{"10todos", 10},
		{"50todos", 50},
	}

	for _, tc := range cases {
		todos := makeTestTodos(tc.numTodos)

		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				_ = buildSummaryPrompt(todos)
			}
		})
	}
}

func TestPreparePrompt_FiltersImageAttachments(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	// User message with text, a text attachment, and an image attachment.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "hello world"},
			message.BinaryContent{Path: "notes.txt", MIMEType: "text/plain", Data: []byte("important notes")},
			message.BinaryContent{Path: "image.png", MIMEType: "image/png", Data: []byte("fake-image-data")},
		},
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)

	// New-turn image attachment (not yet stored in the DB).
	imageAtt := message.Attachment{
		FileName: "screenshot.png",
		MimeType: "image/png",
		Content:  []byte("fake-screenshot"),
	}

	// When supportsImages is false, image attachments should be stripped
	// from history AND from the files list.
	history, files := agent.preparePrompt(msgs, false, imageAtt)
	require.Len(t, history, 1)
	require.Len(t, history[0].Content, 1)
	text, ok := fantasy.AsMessagePart[fantasy.TextPart](history[0].Content[0])
	require.True(t, ok)
	require.Contains(t, text.Text, "hello world")
	require.Contains(t, text.Text, "important notes")
	require.Empty(t, files, "image files should be excluded when model does not support images")

	// When supportsImages is true, image attachments should remain in
	// history and be included in the files list.
	history, files = agent.preparePrompt(msgs, true, imageAtt)
	require.Len(t, history, 1)
	require.Len(t, history[0].Content, 2)
	text, ok = fantasy.AsMessagePart[fantasy.TextPart](history[0].Content[0])
	require.True(t, ok)
	require.Contains(t, text.Text, "hello world")
	file, ok := fantasy.AsMessagePart[fantasy.FilePart](history[0].Content[1])
	require.True(t, ok)
	require.Equal(t, "image.png", file.Filename)
	require.Len(t, files, 1, "new-turn image attachment should be included when model supports images")
	require.Equal(t, "screenshot.png", files[0].Filename)
}

func TestCreateUserMessage_RetainsAllAttachments(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	// Mix of text and image attachments — all should be stored.
	call := SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "look at this image",
		Attachments: []message.Attachment{
			{FileName: "notes.txt", FilePath: "notes.txt", MimeType: "text/plain", Content: []byte("notes")},
			{FileName: "photo.png", FilePath: "photo.png", MimeType: "image/png", Content: []byte("fake-png")},
		},
	}

	msg, err := agent.createUserMessage(ctx, call)
	require.NoError(t, err)

	// All attachments should be present as BinaryContent parts.
	binaryParts := msg.BinaryContent()
	require.Len(t, binaryParts, 2, "both text and image attachments should be stored in the user message")
	require.Equal(t, "notes.txt", binaryParts[0].Path)
	require.Equal(t, "text/plain", binaryParts[0].MIMEType)
	require.Equal(t, "photo.png", binaryParts[1].Path)
	require.Equal(t, "image/png", binaryParts[1].MIMEType)

	// Reload from DB to verify persistence.
	reloaded, err := env.messages.Get(ctx, msg.ID)
	require.NoError(t, err)
	binaryParts = reloaded.BinaryContent()
	require.Len(t, binaryParts, 2, "attachments should survive DB round-trip")
	require.Equal(t, "photo.png", binaryParts[1].Path)
}

func TestPreparePrompt_OrphanedToolUse(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	// Create a user message.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "hello"},
		},
	})
	require.NoError(t, err)

	// Create an assistant message with a tool call but no tool result —
	// this simulates a cancelled/interrupted agent tool call.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: "let me check"},
			message.ToolCall{
				ID:       "call_orphaned_1",
				Name:     toolnames.Agent,
				Input:    `{"prompt":"do something"}`,
				Finished: true,
			},
		},
	})
	require.NoError(t, err)

	// Create the next user message (the one that interrupted the tool call).
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "Fix #2"},
		},
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)

	history, _ := agent.preparePrompt(msgs, true)

	// The history must contain a synthetic tool result for the orphaned call.
	found := false
	for _, msg := range history {
		if msg.Role != fantasy.MessageRoleTool {
			continue
		}
		for _, part := range msg.Content {
			if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok {
				if tr.ToolCallID == "call_orphaned_1" {
					found = true
					_, isError := tr.Output.(fantasy.ToolResultOutputContentError)
					require.True(t, isError, "orphaned tool result should be an error")
				}
			}
		}
	}
	require.True(t, found, "expected synthetic tool result for orphaned tool call")
}

func TestPreparePrompt_OrphanedToolUseMixed(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	ctx := t.Context()
	sess, err := env.sessions.Create(ctx, "test")
	require.NoError(t, err)

	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "hello"},
		},
	})
	require.NoError(t, err)

	// Assistant with 2 tool calls: one has a result, one is orphaned.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ToolCall{
				ID:       "call_ok",
				Name:     toolnames.Read,
				Input:    `{"path":"/foo"}`,
				Finished: true,
			},
			message.ToolCall{
				ID:       "call_orphaned",
				Name:     toolnames.Agent,
				Input:    `{"prompt":"search"}`,
				Finished: true,
			},
		},
	})
	require.NoError(t, err)

	// Only one tool result — for call_ok.
	_, err = env.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Tool,
		Parts: []message.ContentPart{
			message.ToolResult{
				ToolCallID: "call_ok",
				Name:       toolnames.Read,
				Content:    "file contents",
			},
		},
	})
	require.NoError(t, err)

	msgs, err := env.messages.List(ctx, sess.ID)
	require.NoError(t, err)

	history, _ := agent.preparePrompt(msgs, true)

	// Should have a synthetic result only for the orphaned call.
	var syntheticCount int
	for _, msg := range history {
		if msg.Role != fantasy.MessageRoleTool {
			continue
		}
		for _, part := range msg.Content {
			if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok {
				if tr.ToolCallID == "call_orphaned" {
					syntheticCount++
				}
			}
		}
	}
	require.Equal(t, 1, syntheticCount, "expected exactly one synthetic result for the orphaned call")
}

// historyShape renders a prepared history as one string per message, listing
// the tool calls or tool results it carries, so tests can assert ordering.
func historyShape(history []fantasy.Message) []string {
	shape := make([]string, 0, len(history))
	for _, msg := range history {
		var items []string
		for _, part := range msg.Content {
			if tc, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part); ok {
				items = append(items, tc.ToolCallID)
			}
			if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok {
				text := ""
				switch out := tr.Output.(type) {
				case fantasy.ToolResultOutputContentText:
					text = out.Text
				case fantasy.ToolResultOutputContentError:
					text = "error"
				}
				items = append(items, tr.ToolCallID+"="+text)
			}
		}
		shape = append(shape, string(msg.Role)+"["+strings.Join(items, ",")+"]")
	}
	return shape
}

func TestPreparePrompt_ToolResultsFollowTheirCalls(t *testing.T) {
	t.Parallel()

	toolCall := func(id string) message.ToolCall {
		return message.ToolCall{ID: id, Name: toolnames.Bash, Input: `{}`, Finished: true}
	}
	toolResult := func(id, content string) message.ToolResult {
		return message.ToolResult{ToolCallID: id, Name: toolnames.Bash, Content: content}
	}
	shellCommand := message.ShellCommand{Command: "ls", Output: "x"}

	type stored struct {
		role  message.MessageRole
		parts []message.ContentPart
	}
	tests := []struct {
		name  string
		parts []stored
		want  []string
	}{
		{
			name: "a user message stored between two results moves behind both",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_A"), toolCall("call_B")}},
				{message.Tool, []message.ContentPart{toolResult("call_A", "a")}},
				{message.User, []message.ContentPart{shellCommand}},
				{message.Tool, []message.ContentPart{toolResult("call_B", "b")}},
			},
			want: []string{"assistant[call_A,call_B]", "tool[call_A=a,call_B=b]", "user[]"},
		},
		{
			name: "a user message stored before the only result moves behind it",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_A")}},
				{message.User, []message.ContentPart{shellCommand}},
				{message.Tool, []message.ContentPart{toolResult("call_A", "a")}},
			},
			want: []string{"assistant[call_A]", "tool[call_A=a]", "user[]"},
		},
		{
			name: "results stored out of call order are emitted in call order",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_A"), toolCall("call_B")}},
				{message.Tool, []message.ContentPart{toolResult("call_B", "b")}},
				{message.Tool, []message.ContentPart{toolResult("call_A", "a")}},
			},
			want: []string{"assistant[call_A,call_B]", "tool[call_A=a,call_B=b]"},
		},
		{
			name: "a missing result is filled in without disturbing the others",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_A"), toolCall("call_B")}},
				{message.User, []message.ContentPart{shellCommand}},
				{message.Tool, []message.ContentPart{toolResult("call_B", "b")}},
			},
			want: []string{"assistant[call_A,call_B]", "tool[call_A=error,call_B=b]", "user[]"},
		},
		{
			name: "a result with no call is dropped",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_A")}},
				{message.Tool, []message.ContentPart{toolResult("call_A", "a")}},
				{message.Tool, []message.ContentPart{toolResult("call_Z", "z")}},
			},
			want: []string{"assistant[call_A]", "tool[call_A=a]"},
		},
		{
			name: "a premature error followed by the real output keeps the output",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_A")}},
				{message.Tool, []message.ContentPart{message.ToolResult{ToolCallID: "call_A", Name: toolnames.Bash, Content: "interrupted", IsError: true}}},
				{message.User, []message.ContentPart{shellCommand}},
				{message.Tool, []message.ContentPart{toolResult("call_A", "real")}},
			},
			want: []string{"assistant[call_A]", "tool[call_A=real]", "user[]"},
		},
		{
			name: "a real output followed by a late error keeps the output",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_A")}},
				{message.Tool, []message.ContentPart{toolResult("call_A", "real")}},
				{message.Tool, []message.ContentPart{message.ToolResult{ToolCallID: "call_A", Name: toolnames.Bash, Content: "late", IsError: true}}},
			},
			want: []string{"assistant[call_A]", "tool[call_A=real]"},
		},
		{
			name: "two real outputs for one call keep the first",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_A")}},
				{message.Tool, []message.ContentPart{toolResult("call_A", "first")}},
				{message.Tool, []message.ContentPart{toolResult("call_A", "second")}},
			},
			want: []string{"assistant[call_A]", "tool[call_A=first]"},
		},
		{
			name: "a provider that reuses an ID keeps each result with its own call",
			parts: []stored{
				{message.Assistant, []message.ContentPart{toolCall("call_0")}},
				{message.Tool, []message.ContentPart{toolResult("call_0", "first")}},
				{message.User, []message.ContentPart{shellCommand}},
				{message.Assistant, []message.ContentPart{toolCall("call_0")}},
				{message.Tool, []message.ContentPart{toolResult("call_0", "second")}},
			},
			want: []string{"assistant[call_0]", "tool[call_0=first]", "user[]", "assistant[call_0]", "tool[call_0=second]"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := testEnv(t)
			sa, _ := testSessionAgent(env, nil, nil, "test prompt")
			agent := sa.(*sessionAgent)

			ctx := t.Context()
			sess, err := env.sessions.Create(ctx, "test")
			require.NoError(t, err)
			for _, m := range tt.parts {
				_, err := env.messages.Create(ctx, sess.ID, message.CreateMessageParams{Role: m.role, Parts: m.parts})
				require.NoError(t, err)
			}
			msgs, err := env.messages.List(ctx, sess.ID)
			require.NoError(t, err)

			history, _ := agent.preparePrompt(msgs, true)
			require.Equal(t, tt.want, historyShape(history))
		})
	}
}

func TestWorkaroundProviderMediaLimitations_TextOnlyModel(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))

	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "call_1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
					},
				},
			},
		},
	}

	// Non-Anthropic provider, no image support — should replace media with
	// a text placeholder and not create a synthetic user message.
	largeModel := Model{
		ModelCfg: config.SelectedModel{Provider: "openai"},
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			SupportsImages: false,
		}},
	}

	result := agent.workaroundProviderMediaLimitations(messages, largeModel)

	// Should produce exactly one message: the tool message with a text
	// placeholder. No synthetic user message with FilePart.
	require.Len(t, result, 1)
	require.Equal(t, fantasy.MessageRoleTool, result[0].Role)

	tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](result[0].Content[0])
	require.True(t, ok)
	_, ok = fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](tr.Output)
	require.True(t, ok)
}

func TestWorkaroundProviderMediaLimitations_VisionModel(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))

	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "call_1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
					},
				},
			},
		},
	}

	// Non-Anthropic provider, image support — should create a synthetic
	// user message with FilePart.
	largeModel := Model{
		ModelCfg: config.SelectedModel{Provider: "openai"},
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			SupportsImages: true,
		}},
	}

	result := agent.workaroundProviderMediaLimitations(messages, largeModel)

	// Should produce two messages: tool message with placeholder text,
	// and synthetic user message with FilePart.
	require.Len(t, result, 2)
	require.Equal(t, fantasy.MessageRoleTool, result[0].Role)
	require.Equal(t, fantasy.MessageRoleUser, result[1].Role)

	// The tool message should have text placeholder.
	tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](result[0].Content[0])
	require.True(t, ok)
	textOutput, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](tr.Output)
	require.True(t, ok)
	require.Contains(t, textOutput.Text, "see attached file")

	// The synthetic user message should contain a TextPart and a FilePart.
	require.Len(t, result[1].Content, 2)
	file, ok := fantasy.AsMessagePart[fantasy.FilePart](result[1].Content[1])
	require.True(t, ok)
	require.Equal(t, "image/png", file.MediaType)
}

// TestWorkaroundProviderMediaLimitations_ConsecutiveToolResultsStayAdjacent
// guards against a synthetic user message landing between two tool results
// of the same assistant turn. Providers reject that ordering: Anthropic
// reports the later tool_use as missing its tool_result.
func TestWorkaroundProviderMediaLimitations_ConsecutiveToolResultsStayAdjacent(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))
	imageResult := func(id string) fantasy.Message {
		return fantasy.Message{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: id,
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
					},
				},
			},
		}
	}

	messages := []fantasy.Message{
		fantasy.NewUserMessage("first"),
		{Role: fantasy.MessageRoleAssistant},
		imageResult("call_1"),
		imageResult("call_2"),
		fantasy.NewUserMessage("next"),
	}

	model := Model{
		ModelCfg: config.SelectedModel{Provider: "openai"},
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			SupportsImages: true,
		}},
	}

	result := agent.workaroundProviderMediaLimitations(messages, model)

	roles := make([]fantasy.MessageRole, 0, len(result))
	for _, msg := range result {
		roles = append(roles, msg.Role)
	}
	require.Equal(t, []fantasy.MessageRole{
		fantasy.MessageRoleUser,
		fantasy.MessageRoleAssistant,
		fantasy.MessageRoleTool,
		fantasy.MessageRoleTool,
		fantasy.MessageRoleUser,
		fantasy.MessageRoleUser,
	}, roles)

	// Both images ride in the single synthetic message after the run.
	require.Len(t, result[4].Content, 3)
	for _, part := range result[4].Content[1:] {
		_, ok := fantasy.AsMessagePart[fantasy.FilePart](part)
		require.True(t, ok)
	}
}

// TestWorkaroundProviderMediaLimitations_TextOnlyModelPreservesCaption
// covers the "model doesn't support this media type" branch: the fixed
// placeholder text must still appear, but a caption carried on the
// media must be preserved rather than discarded.
func TestWorkaroundProviderMediaLimitations_TextOnlyModelPreservesCaption(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))

	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "call_1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
						Text:      "sunset-over-mountains-42",
					},
				},
			},
		},
	}

	// Non-Anthropic provider, no image support — should replace media
	// with a text placeholder, appending the caption rather than
	// dropping it.
	largeModel := Model{
		ModelCfg: config.SelectedModel{Provider: "openai"},
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			SupportsImages: false,
		}},
	}

	result := agent.workaroundProviderMediaLimitations(messages, largeModel)

	require.Len(t, result, 1)
	require.Equal(t, fantasy.MessageRoleTool, result[0].Role)

	tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](result[0].Content[0])
	require.True(t, ok)
	textOutput, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](tr.Output)
	require.True(t, ok)
	require.Contains(t, textOutput.Text, "not supported by this model")
	require.Contains(t, textOutput.Text, "sunset-over-mountains-42")
}

// TestWorkaroundProviderMediaLimitations_VisionModelPreservesCaption
// covers the "model does support this media type" branch: the fixed
// placeholder text and synthetic file attachment must still appear,
// but a caption carried on the media must be preserved rather than
// discarded.
func TestWorkaroundProviderMediaLimitations_VisionModelPreservesCaption(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))

	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "call_1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
						Text:      "sunset-over-mountains-42",
					},
				},
			},
		},
	}

	// Non-Anthropic provider, image support — should create a synthetic
	// user message with FilePart, appending the caption to the tool
	// result placeholder rather than dropping it.
	largeModel := Model{
		ModelCfg: config.SelectedModel{Provider: "openai"},
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			SupportsImages: true,
		}},
	}

	result := agent.workaroundProviderMediaLimitations(messages, largeModel)

	require.Len(t, result, 2)
	require.Equal(t, fantasy.MessageRoleTool, result[0].Role)
	require.Equal(t, fantasy.MessageRoleUser, result[1].Role)

	tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](result[0].Content[0])
	require.True(t, ok)
	textOutput, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](tr.Output)
	require.True(t, ok)
	require.Contains(t, textOutput.Text, "see attached file")
	require.Contains(t, textOutput.Text, "sunset-over-mountains-42")

	file, ok := fantasy.AsMessagePart[fantasy.FilePart](result[1].Content[1])
	require.True(t, ok)
	require.Equal(t, "image/png", file.MediaType)
}

// TestRun_ImageOnlyAttachmentSendsSuccessfully guards the fix for a
// message that carries only an image attachment and no typed text.
// fantasy.Agent.Stream rejects an empty Prompt whenever Files is
// non-empty ("prompt can't be empty when there are files"), so Run
// must substitute a placeholder prompt rather than pass the empty
// string through.
func TestRun_ImageOnlyAttachmentSendsSuccessfully(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	model := &finishStreamModel{text: "done"}
	sa, resolved := testSessionAgent(env, model, model, "system")
	resolved.Model.CatwalkCfg.SupportsImages = true

	sess, err := env.sessions.Create(t.Context(), "New Session")
	require.NoError(t, err)

	result, err := sa.Run(t.Context(), SessionAgentCall{
		Agent:     resolved,
		SessionID: sess.ID,
		Attachments: []message.Attachment{
			{FileName: "paste_1.png", MimeType: "image/png", Content: []byte("fake-png-bytes")},
		},
	})

	require.NoError(t, err)
	require.NotNil(t, result)
}

func TestWorkaroundProviderMediaLimitations_AnthropicProvider(t *testing.T) {
	env := testEnv(t)
	sa, _ := testSessionAgent(env, nil, nil, "test prompt")
	agent := sa.(*sessionAgent)

	pngBase64 := base64.StdEncoding.EncodeToString([]byte("fake-png-data"))

	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "call_1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      pngBase64,
						MediaType: "image/png",
					},
				},
			},
		},
	}

	// Anthropic provider — should return messages unchanged regardless of
	// SupportsImages, since Anthropic handles media in tool results natively.
	largeModel := Model{
		ModelCfg: config.SelectedModel{Provider: string(catwalk.InferenceProviderAnthropic)},
		CatwalkCfg: config.ProviderModel{Model: catwalk.Model{
			SupportsImages: true,
		}},
	}

	result := agent.workaroundProviderMediaLimitations(messages, largeModel)
	require.Len(t, result, 1)
	require.Equal(t, fantasy.MessageRoleTool, result[0].Role)

	// The media should still be in the tool result, untouched.
	tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](result[0].Content[0])
	require.True(t, ok)
	media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](tr.Output)
	require.True(t, ok)
	require.Equal(t, "image/png", media.MediaType)
}

func TestProviderRetryLogFields(t *testing.T) {
	t.Run("nil provider error", func(t *testing.T) {
		fields := providerRetryLogFields(nil, 2*time.Second)
		require.Equal(t, []any{"retry_delay", "2s"}, fields)
	})

	t.Run("provider error with title and message", func(t *testing.T) {
		fields := providerRetryLogFields(&fantasy.ProviderError{
			StatusCode: 429,
			Title:      "rate limit",
			Message:    "too many requests",
		}, 1500*time.Millisecond)
		require.Equal(t, []any{
			"retry_delay", "1.5s",
			"status_code", 429,
			"title", "rate limit",
			"message", "too many requests",
		}, fields)
	})

	t.Run("provider error without optional strings", func(t *testing.T) {
		fields := providerRetryLogFields(&fantasy.ProviderError{
			StatusCode: 503,
		}, time.Second)
		require.Equal(t, []any{
			"retry_delay", "1s",
			"status_code", 503,
		}, fields)
	})
}

func TestBuildPromptCacheKey(t *testing.T) {
	t.Run("format is session hash dash agent name", func(t *testing.T) {
		key := buildPromptCacheKey("session-1", "Coder")
		require.Equal(t, session.HashID("session-1")+"-Coder", key)
	})

	t.Run("same session and agent produce the same key", func(t *testing.T) {
		require.Equal(t, buildPromptCacheKey("session-1", "Coder"), buildPromptCacheKey("session-1", "Coder"))
	})

	t.Run("different sessions produce different keys", func(t *testing.T) {
		require.NotEqual(t, buildPromptCacheKey("session-1", "Coder"), buildPromptCacheKey("session-2", "Coder"))
	})

	t.Run("different agent names produce different keys", func(t *testing.T) {
		require.NotEqual(t, buildPromptCacheKey("session-1", "Coder"), buildPromptCacheKey("session-1", "Task"))
	})
}

func TestBuildAnthropicUserID(t *testing.T) {
	// Golden vectors captured from Claude Code's own
	// deriveClaudeCodeUserID (Node's crypto.createHash), with
	// promptCacheKey standing in for sessionID.
	t.Run("matches Claude Code's derivation scheme", func(t *testing.T) {
		require.Equal(t,
			"user_5b3871508930b814906b0b0f7b24b267a27836f6f28f4bcb5455a5ec277c5724_account_5fcca72c-0b64-473c-a74c-4e3493865342_session_35f673f9-9259-4666-a19c-a5c3c60a73e4",
			buildAnthropicUserID("abcd1234-session"))
		require.Equal(t,
			"user_4b82e80ed733527de6d70618b9b01a0b824daafbd8ca0528ae6d7ff0a871f2e0_account_5b714859-274b-47e1-8319-e369deea0c9b_session_0a05832c-f017-4f3c-86ff-07efd7c52d31",
			buildAnthropicUserID("test-cache-key-5-Coder"))
		require.Equal(t,
			"user_e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855_account_ccf1f0fb-14c5-4312-bcf6-45205f9091a5_session_0bc8506e-4d85-4e42-b899-63d502c77e41",
			buildAnthropicUserID(""))
	})

	t.Run("is shaped like user_<hex>_account_<uuidv4>_session_<uuidv4>", func(t *testing.T) {
		id := buildAnthropicUserID("session-1-Coder")
		require.Regexp(t,
			`^user_[0-9a-f]{64}_account_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}_session_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`,
			id)
	})

	t.Run("same input produces the same id", func(t *testing.T) {
		require.Equal(t, buildAnthropicUserID("session-1-Coder"), buildAnthropicUserID("session-1-Coder"))
	})

	t.Run("different inputs produce different ids", func(t *testing.T) {
		require.NotEqual(t, buildAnthropicUserID("session-1-Coder"), buildAnthropicUserID("session-2-Coder"))
	})
}
