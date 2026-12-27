package tools

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/filepathext"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
)

// jsonPath quotes a path for a JSON literal in slash form. Windows
// absolute paths carry a volume and backslashes; slashes keep the
// literal readable and are still recognised as absolute once the volume
// is there.
func jsonPath(p string) string {
	return fmt.Sprintf("%q", filepath.ToSlash(p))
}

func TestAccessOf(t *testing.T) {
	t.Parallel()

	// The roots come from the filesystem rather than a literal so the
	// table means the same thing on Windows, where an absolute path
	// needs a volume letter and the separator is not "/".
	workDir := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "hosts")

	cases := []struct {
		name  string
		tool  string
		input string
		want  permission.Access
	}{
		{
			name:  "bash carries the command and its directory",
			tool:  toolnames.Bash,
			input: `{"command":"go test ./...","working_dir":"sub"}`,
			want: permission.Access{
				Action:  permission.ActionExecute,
				Command: "go test ./...",
				Path:    filepath.Join(workDir, "sub"),
			},
		},
		{
			name:  "bash without a directory falls back to the working dir",
			tool:  toolnames.Bash,
			input: `{"command":"ls"}`,
			want: permission.Access{
				Action:  permission.ActionExecute,
				Command: "ls",
				Path:    workDir,
			},
		},
		{
			name:  "edit resolves a relative path",
			tool:  toolnames.Edit,
			input: `{"file_path":"internal/a.go","old_string":"x","new_string":"y"}`,
			want:  permission.Access{Action: permission.ActionEdit, Path: filepath.Join(workDir, "internal", "a.go")},
		},
		{
			name:  "write keeps an absolute path",
			tool:  toolnames.Write,
			input: fmt.Sprintf(`{"file_path":%s,"content":"x"}`, jsonPath(outsideFile)),
			want:  permission.Access{Action: permission.ActionEdit, Path: outsideFile},
		},
		{
			name:  "multiedit is an edit",
			tool:  toolnames.MultiEdit,
			input: `{"file_path":"a.go","edits":[]}`,
			want:  permission.Access{Action: permission.ActionEdit, Path: filepath.Join(workDir, "a.go")},
		},
		{
			name:  "replace symbol is an edit",
			tool:  toolnames.LSPReplaceSymbol,
			input: `{"symbol":"F","file_path":"a.go"}`,
			want:  permission.Access{Action: permission.ActionEdit, Path: filepath.Join(workDir, "a.go")},
		},
		{
			name:  "rename is an edit over its search root",
			tool:  toolnames.LSPRename,
			input: `{"symbol":"F","new_name":"G","path":"internal"}`,
			want:  permission.Access{Action: permission.ActionEdit, Path: filepath.Join(workDir, "internal")},
		},
		{
			name:  "read tool is a read",
			tool:  toolnames.Read,
			input: `{"file_path":"a.go"}`,
			want:  permission.Access{Action: permission.ActionRead, Path: filepath.Join(workDir, "a.go")},
		},
		{
			name:  "ls is a list",
			tool:  toolnames.LS,
			input: `{"path":"internal"}`,
			want:  permission.Access{Action: permission.ActionList, Path: filepath.Join(workDir, "internal")},
		},
		{
			name:  "glob folds the literal head of its pattern into the root",
			tool:  toolnames.Glob,
			input: `{"pattern":"internal/**/*.go"}`,
			want:  permission.Access{Action: permission.ActionList, Path: filepath.Join(workDir, "internal")},
		},
		{
			name:  "glob cannot climb out unnoticed",
			tool:  toolnames.Glob,
			input: `{"pattern":"../../etc/*.conf"}`,
			want:  permission.Access{Action: permission.ActionList, Path: filepath.Join(workDir, "..", "..", "etc")},
		},
		{
			name:  "glob discards a stray path hint when the pattern is already absolute",
			tool:  toolnames.Glob,
			input: fmt.Sprintf(`{"pattern":%s,"path":"sub"}`, jsonPath(filepath.Join(outside, "*.conf"))),
			want:  permission.Access{Action: permission.ActionList, Path: outside},
		},
		{
			name:  "grep is a read of its search root",
			tool:  toolnames.Grep,
			input: fmt.Sprintf(`{"pattern":"x","path":%s}`, jsonPath(outside)),
			want:  permission.Access{Action: permission.ActionRead, Path: outside},
		},
		{
			name:  "download carries both the url and the file it lands in",
			tool:  toolnames.Download,
			input: `{"url":"https://example.com/x.sh","file_path":"x.sh"}`,
			want: permission.Access{
				Action: permission.ActionNetwork,
				URL:    "https://example.com/x.sh",
				Path:   filepath.Join(workDir, "x.sh"),
			},
		},
		{
			name:  "web fetch is a network access",
			tool:  toolnames.WebFetch,
			input: `{"url":"https://example.com"}`,
			want:  permission.Access{Action: permission.ActionNetwork, URL: "https://example.com"},
		},
		{
			name:  "list mcp resources names its server",
			tool:  toolnames.ListMCPResources,
			input: `{"mcp_name":"docker"}`,
			want:  permission.Access{Action: permission.ActionMCP, Server: "docker"},
		},
		{
			name:  "job kill reaches only a shell this agent started",
			tool:  toolnames.JobKill,
			input: `{"shell_id":"abc"}`,
			want:  permission.Access{Action: permission.ActionRead},
		},
		{
			name:  "todos reads state the agent already has",
			tool:  toolnames.Todos,
			input: `{"todos":[]}`,
			want:  permission.Access{Action: permission.ActionRead},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := AccessOf(tc.tool, tc.input, workDir)
			require.True(t, ok)

			want := tc.want
			want.Tool = tc.tool
			require.Equal(t, want, got)
		})
	}
}

// TestAccessOfFailsClosed pins that anything the mapping does not
// understand is reported as unknown, so a caller denies it rather than
// letting it through unchecked.
func TestAccessOfFailsClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		tool  string
		input string
	}{
		{"unregistered tool", "brand_new_tool", `{}`},
		{"malformed input", toolnames.Bash, `{"command":`},
		{"wrongly typed field", toolnames.Read, `{"file_path":42}`},
		{"mcp prefix without a tool name", toolnames.MCPPrefix + "docker", `{}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, ok := AccessOf(tc.tool, tc.input, "/work")
			require.False(t, ok)
		})
	}
}

// TestAccessOfCoversEveryTool pins that every tool name the coordinator
// can register has a mapping. A tool missing here would be denied at
// run time, so the gap must fail the build instead.
func TestAccessOfCoversEveryTool(t *testing.T) {
	t.Parallel()

	toolNames := []string{
		toolnames.Agent,
		toolnames.AgentStatus,
		toolnames.AgentStop,
		toolnames.AngelaInfo,
		toolnames.AngelaLogs,
		toolnames.AngelaReload,
		toolnames.Bash,
		toolnames.Git,
		toolnames.LSPCallHierarchy,
		toolnames.LSPDefinition,
		toolnames.LSPDiagnostics,
		toolnames.Download,
		toolnames.Edit,
		toolnames.Fetch,
		toolnames.Glob,
		toolnames.Grep,
		toolnames.ImageEdit,
		toolnames.ImageGenerate,
		toolnames.JobKill,
		toolnames.JobOutput,
		toolnames.LSPRestart,
		toolnames.LS,
		toolnames.ListMCPResources,
		toolnames.LoadReport,
		toolnames.Merge,
		toolnames.MultiEdit,
		toolnames.ProposalEdit,
		toolnames.ProposalRead,
		toolnames.ProposalWrite,
		toolnames.Question,
		toolnames.ReadMCPResource,
		toolnames.LSPReferences,
		toolnames.LSPRename,
		toolnames.LSPReplaceSymbol,
		toolnames.Sourcegraph,
		toolnames.LSPSymbols,
		toolnames.Todos,
		toolnames.Read,
		toolnames.WebFetch,
		toolnames.WebSearch,
		toolnames.MultiSearch,
		toolnames.Write,
	}

	for _, name := range toolNames {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			access, ok := AccessOf(name, "{}", "/work")
			require.True(t, ok, "tool %q has no access mapping", name)
			require.Equal(t, name, access.Tool)
		})
	}
}

func TestAccessOfResolvesPathsAbsolutely(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	access, ok := AccessOf(toolnames.Read, `{"file_path":"a/../b.go"}`, workDir)
	require.True(t, ok)
	require.True(t, filepath.IsAbs(access.Path))
	require.Equal(t, filepath.Join(workDir, "b.go"), access.Path)
}

// TestAccessOfJudgesThePathTheToolWillTouch pins that the permission
// system resolves a path the same way the tools do. The tools reach
// their files through filepathext.SmartJoin; resolving differently here
// would describe one file to the user and open another, which on
// Windows is exactly what a leading slash used to do.
func TestAccessOfJudgesThePathTheToolWillTouch(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()

	for _, input := range []string{"/etc/hosts", "sub/a.go", "a/../b.go", "."} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			access, ok := AccessOf(toolnames.Read,
				fmt.Sprintf(`{"file_path":%q}`, input), workDir)
			require.True(t, ok)
			require.Equal(t,
				filepath.Clean(filepathext.SmartJoin(workDir, input)),
				access.Path,
				"the judged path must be the one the tool opens")
		})
	}
}

func TestWebFetchAccessAndPreview(t *testing.T) {
	t.Parallel()
	tool := &webFetchTool{remote: &deepSeekFetcher{endpoint: "https://proxy.example:8443/private/path/v1/tools/fetch", apiKey: "test-key"}}
	for _, tc := range []struct {
		input, display string
		via            bool
	}{
		{"https://docs.example/path?a=1#hidden", "https://docs.example/path?a=1", true},
		{"http://localhost/doc", "http://localhost/doc", false},
		{"https://user:password@docs.example/", "https://docs.example/", false},
	} {
		raw := fmt.Sprintf(`{"url":%q,"via_url":"https://spoof.example"}`, tc.input)
		access, ok := AccessOfTool(tool, toolnames.WebFetch, raw, "")
		require.True(t, ok)
		require.Equal(t, permission.ActionNetwork, access.Action)
		preview := PreviewOfTool(tool, toolnames.WebFetch, raw, "")
		params := preview.Params.(WebFetchPermissionsParams)
		require.Equal(t, tc.display, params.URL)
		require.Contains(t, preview.Description, params.URL)
		for _, secret := range []string{"password", "private/path", "test-key", "spoof.example", "#hidden"} {
			require.NotContains(t, fmt.Sprint(preview), secret)
		}
		if tc.via {
			require.Equal(t, tc.display, access.URL)
			require.Equal(t, tool.remote.endpoint, access.ViaURL)
			require.Equal(t, "https://proxy.example:8443", params.ViaOrigin)
			require.Contains(t, preview.Description, params.ViaOrigin)
			require.Contains(t, params.Notice, "query")
			require.Contains(t, params.Notice, "direct request")
		} else {
			require.Empty(t, access.ViaURL)
			require.Empty(t, params.ViaOrigin)
			require.Empty(t, params.Notice)
		}
	}
	_, ok := AccessOfTool(tool, toolnames.WebFetch, `{"url":"file:///tmp/test"}`, "")
	require.False(t, ok)
}

// TestPreviewOfFeedsTheDialog pins that every tool whose permission
// dialog renders typed params actually receives them. The dialog type
// asserts on a concrete struct and silently renders nothing when the
// assertion fails, so a missing entry here is invisible until a user
// sees an empty prompt.
func TestPreviewOfFeedsTheDialog(t *testing.T) {
	t.Parallel()

	cases := []struct {
		tool  string
		input string
		want  any
	}{
		{toolnames.Bash, `{"command":"rm -rf x","description":"clean"}`, BashPermissionsParams{}},
		{toolnames.Read, `{"file_path":"/etc/hosts"}`, ReadPermissionsParams{}},
		{toolnames.LS, `{"path":"/etc"}`, LSPermissionsParams{}},
		{toolnames.Download, `{"url":"https://x/y","file_path":"y"}`, DownloadPermissionsParams{}},
		{toolnames.Fetch, `{"url":"https://x"}`, FetchPermissionsParams{}},
		{toolnames.WebFetch, `{"url":"https://x"}`, WebFetchPermissionsParams{}},
		{toolnames.WebSearch, `{"query":"go"}`, WebSearchPermissionsParams{}},
		{toolnames.MultiSearch, `{"query":"go"}`, MultiSearchPermissionsParams{}},
		{toolnames.ListMCPResources, `{"mcp_name":"srv"}`, ListMCPResourcesPermissionsParams{}},
		{toolnames.ReadMCPResource, `{"mcp_name":"srv","uri":"u"}`, ReadMCPResourcePermissionsParams{}},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			preview := PreviewOf(tc.tool, tc.input, "/work")
			require.NotEmpty(t, preview.Description, "the dialog needs a description")
			require.NotNil(t, preview.Params, "the dialog type asserts on these params")
			require.IsType(t, tc.want, preview.Params)
		})
	}
}

// TestPreviewOfSkipsPlanners pins that the tools which build their own
// diff get no default preview. A preview built from their arguments
// would show the user the raw call rather than the change, so these
// tools reach the prompt through their plan instead.
func TestPreviewOfSkipsPlanners(t *testing.T) {
	t.Parallel()

	for _, tool := range []string{
		toolnames.Edit, toolnames.MultiEdit, toolnames.Write,
		toolnames.LSPReplaceSymbol, toolnames.LSPRename, toolnames.Merge,
	} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			require.Nil(t, PreviewOf(tool, `{"file_path":"a.go"}`, "/work").Params)
		})
	}
}

// TestWriteToolPlans pins that write reaches the gate as a planner. The
// decorator picks the plan path by type assertion, so a tool that stops
// satisfying the interface silently loses its diff preview.
func TestWriteToolPlans(t *testing.T) {
	t.Parallel()

	require.Implements(t, (*Planner)(nil),
		NewWriteTool(nil, nil, nil, nil, t.TempDir()))
}

// TestPreviewOfDynamicMCP pins that a dynamic MCP tool still shows the
// user the arguments it was called with, named by the identity it
// reports rather than by a guess made from its name.
func TestPreviewOfDynamicMCP(t *testing.T) {
	t.Parallel()

	tool := &Tool{source: mcp.ToolSource{Name: "srv"}, tool: &mcp.Tool{Name: "do-thing"}}
	preview := PreviewOfTool(tool, tool.Name(), `{"a":1}`, "/work")
	require.Contains(t, preview.Description, "srv/do-thing")
	require.Equal(t, `{"a":1}`, preview.Params)
}

// TestMCPIdentityComesFromTheTool pins that a dynamic MCP call is
// described by what the tool reports rather than by cutting its
// generated name at the first underscore. A server name and a tool name
// may both contain one, so the split is a guess — and the guess decides
// which rules apply, naming a server the user never wrote a rule for.
func TestMCPIdentityComesFromTheTool(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, server, mcpTool string }{
		{"plain names", "docker", "mcp-find"},
		{"underscore in the server name", "prod_admin", "delete_user"},
		{"underscore in the tool name", "docker", "compose_up"},
		{"underscores on both sides", "a_b", "c_d"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tool := &Tool{source: mcp.ToolSource{Name: tc.server}, tool: &mcp.Tool{Name: tc.mcpTool}}

			access, ok := AccessOfTool(tool, tool.Name(), `{}`, "/work")
			require.True(t, ok)
			require.Equal(t, permission.Access{
				Tool:    tool.Name(),
				Action:  permission.ActionMCP,
				Server:  tc.server,
				MCPTool: tc.mcpTool,
			}, access)
		})
	}
}

// TestAccessOfMerge covers the one tool whose approval is not about
// reaching anything. A merge touches no file and runs no command, so
// every field but the action stays empty — and the action has to be its
// own, or the call inherits whatever the neighbouring category permits.
func TestAccessOfMerge(t *testing.T) {
	t.Parallel()

	access, ok := AccessOf(toolnames.Merge, `{}`, "/work")
	require.True(t, ok)
	require.Equal(t, permission.Access{
		Tool:   toolnames.Merge,
		Action: permission.ActionMerge,
	}, access)
}

// The proposal tools reach nothing: they revise a document held in
// memory for one branch. Mapping them anywhere stricter would put an
// approval prompt in front of every keystroke of drafting, and the gate
// that decides whether the result crosses back sits on merge.
func TestAccessOfProposalToolsOnlyRead(t *testing.T) {
	t.Parallel()

	for _, name := range []string{toolnames.ProposalWrite, toolnames.ProposalEdit, toolnames.ProposalRead} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			access, ok := AccessOf(name, `{}`, "/work")
			require.True(t, ok)
			require.Equal(t, permission.Access{
				Tool:   name,
				Action: permission.ActionRead,
			}, access)
		})
	}
}

// TestDiffPreview_ImplementedByEditShapedParams pins that every Params
// type an edit-shaped permission request can carry implements the
// structural interface permission matches against to offer a request
// to an external editor for review (see permission.diffPreview).
// permission can't import this package to assert that directly
// without an import cycle, so this test guards it from this side.
func TestDiffPreview_ImplementedByEditShapedParams(t *testing.T) {
	t.Parallel()

	type diffPreview interface {
		DiffPreview() (filePath, oldContent, newContent string)
	}

	cases := []struct {
		name                           string
		params                         diffPreview
		wantFilePath, wantOld, wantNew string
	}{
		{
			name:         "edit",
			params:       EditPermissionsParams{FilePath: "/work/a.go", OldContent: "old", NewContent: "new"},
			wantFilePath: "/work/a.go", wantOld: "old", wantNew: "new",
		},
		{
			name:         "write",
			params:       WritePermissionsParams{FilePath: "/work/b.go", OldContent: "old2", NewContent: "new2"},
			wantFilePath: "/work/b.go", wantOld: "old2", wantNew: "new2",
		},
		{
			name:         "multiedit",
			params:       MultiEditPermissionsParams{FilePath: "/work/c.go", OldContent: "old3", NewContent: "new3"},
			wantFilePath: "/work/c.go", wantOld: "old3", wantNew: "new3",
		},
		{
			name:         "merge",
			params:       MergePermissionsParams{Name: ProposalDocumentName, OldContent: "", NewContent: "proposed"},
			wantFilePath: ProposalDocumentName, wantOld: "", wantNew: "proposed",
		},
		{
			name:         "lsp_replace_symbol",
			params:       ReplaceSymbolPermissionsParams{FilePath: "/work/d.go", OldContent: "old4", NewContent: "new4"},
			wantFilePath: "/work/d.go", wantOld: "old4", wantNew: "new4",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			filePath, oldContent, newContent := tc.params.DiffPreview()
			require.Equal(t, tc.wantFilePath, filePath)
			require.Equal(t, tc.wantOld, oldContent)
			require.Equal(t, tc.wantNew, newContent)
		})
	}
}
