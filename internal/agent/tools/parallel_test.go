package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/stretchr/testify/require"
)

func TestParallelToolCallsKeepResultsSeparate(t *testing.T) {
	dir := t.TempDir()
	const sessionID = "shared-session"
	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	q := db.New(conn)
	_, err = q.CreateSession(t.Context(), db.CreateSessionParams{ID: sessionID, Title: "files"})
	require.NoError(t, err)
	tracker := filetracker.NewService(q)
	names := []string{"redwood", "cypress"}
	env := newReportEnv(t)
	reportSession := env.newSession(t, "reports")
	type invoke struct {
		tool    fantasy.AgentTool
		params  any
		want    string
		session string
	}
	var calls []invoke
	read := NewReadTool(nil, tracker, nil, dir, config.ToolRead{})
	glob := NewGlobTool(dir, config.ToolGlob{})
	grep := NewGrepTool(dir, config.ToolGrep{})
	ls := NewLsTool(dir, config.ToolLs{})
	logs := NewAngelaLogsTool(filepath.Join(dir, "runtime.log"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "runtime.log"), []byte(`{"msg":"both entries"}`+"\n"+`{"msg":"last entry"}`+"\n"), 0o600))
	report := NewLoadReportTool(env.sessions, env.messages)
	var paths []string
	for _, name := range names {
		subdir := filepath.Join(dir, name)
		require.NoError(t, os.Mkdir(subdir, 0o700))
		path := filepath.Join(subdir, name+".txt")
		paths = append(paths, path)
		require.NoError(t, os.WriteFile(path, []byte(name), 0o600))
		reportID := env.dispatch(t, reportSession, name, "explore", name, name, false)
		calls = append(
			calls,
			invoke{read, ReadParams{FilePath: path}, name, sessionID},
			invoke{glob, GlobParams{Pattern: "*.txt", Path: subdir}, name + ".txt", sessionID},
			invoke{grep, GrepParams{Pattern: name, Path: subdir}, name + ".txt", sessionID},
			invoke{ls, LSParams{Path: subdir}, name + ".txt", sessionID},
			invoke{report, LoadReportParams{ID: reportID}, name, reportSession},
		)
	}
	calls = append(calls, invoke{logs, AngelaLogsParams{Lines: 1}, "last entry", sessionID}, invoke{logs, AngelaLogsParams{Lines: 2}, "both entries", sessionID})
	t.Run("calls", func(t *testing.T) {
		for i, c := range calls {
			info := c.tool.Info()
			t.Run(info.Name+"/"+c.want, func(t *testing.T) {
				t.Parallel()
				require.True(t, info.Parallel)
				input, err := json.Marshal(c.params)
				require.NoError(t, err)
				ctx := context.WithValue(t.Context(), SessionIDContextKey, c.session)
				result, err := c.tool.Run(ctx, fantasy.ToolCall{ID: fmt.Sprint(i), Name: info.Name, Input: string(input)})
				require.NoError(t, err)
				require.False(t, result.IsError, result.Content)
				require.Contains(t, result.Content, c.want)
			})
		}
	})
	tracked, err := tracker.ListReadFiles(t.Context(), sessionID)
	require.NoError(t, err)
	require.ElementsMatch(t, paths, tracked)
}

func TestSideEffectingToolsAreSchedulingBarriers(t *testing.T) {
	t.Parallel()
	for _, tool := range []fantasy.AgentTool{
		NewBashTool(t.TempDir(), &config.Attribution{}, ""),
		NewGitTool(""),
		NewEditTool(nil, nil, nil, nil, ""),
		NewMultiEditTool(nil, nil, nil, nil, ""),
		NewWriteTool(nil, nil, nil, nil, ""),
		NewReadTool(&lsp.Manager{}, nil, nil, "", config.ToolRead{}),
		NewSymbolsTool(nil),
		NewReferencesTool(nil),
		NewDiagnosticsTool(nil),
		NewCallHierarchyTool(nil),
		NewDefinitionTool(nil),
		NewLSPRestartTool(nil),
		NewRenameTool(nil, nil, nil, nil),
		NewReplaceSymbolTool(nil, nil, nil, nil),
		NewAngelaInfoTool(nil, nil, nil, nil, mcp.NewClientSet()),
		NewAngelaReloadTool(nil),
		NewQuestionTool(nil, nil),
		NewTodosTool(nil, nil),
		NewJobOutputTool(),
		NewJobKillTool(),
		NewProposalWriteTool(nil),
		NewProposalEditTool(nil),
	} {
		require.False(t, tool.Info().Parallel, tool.Info().Name)
	}
}
