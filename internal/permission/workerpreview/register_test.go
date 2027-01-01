package workerpreview

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func TestWorkerPreviewRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "not-on-host")
	for _, tc := range []struct {
		tool   string
		action permission.Action
		params any
	}{
		{toolnames.Read, permission.ActionRead, tools.ReadPermissionsParams{FilePath: file, Offset: 7, Limit: 9}},
		{toolnames.LS, permission.ActionList, tools.LSPermissionsParams{Path: dir, Ignore: []string{"tmp"}, Depth: 2}},
		{toolnames.Bash, permission.ActionExecute, tools.BashPermissionsParams{Description: "Build", WorkingDir: dir, Command: "build"}},
		{toolnames.Write, permission.ActionEdit, tools.WritePermissionsParams{FilePath: file, NewContent: "new"}},
		{toolnames.Edit, permission.ActionEdit, tools.EditPermissionsParams{FilePath: file, OldContent: "old", NewContent: "new"}},
		{toolnames.MultiEdit, permission.ActionEdit, tools.MultiEditPermissionsParams{FilePath: file, OldContent: "old", NewContent: "new"}},
		{toolnames.LSPReplaceSymbol, permission.ActionEdit, tools.ReplaceSymbolPermissionsParams{FilePath: file, NewContent: "symbol"}},
		{toolnames.LSPRename, permission.ActionEdit, tools.RenamePermissionsParams{Symbol: "old", NewName: "new"}},
		{toolnames.Merge, permission.ActionMerge, tools.MergePermissionsParams{Name: "proposal", NewContent: "text"}},
		{toolnames.Download, permission.ActionNetwork, tools.DownloadPermissionsParams{URL: "https://example.org", FilePath: file}},
		{toolnames.Fetch, permission.ActionNetwork, tools.FetchPermissionsParams{URL: "https://example.org", Format: "text"}},
		{toolnames.WebFetch, permission.ActionNetwork, tools.WebFetchPermissionsParams{URL: "target", ViaOrigin: "proxy", Notice: "notice"}},
		{toolnames.WebSearch, permission.ActionNetwork, tools.WebSearchPermissionsParams{Query: "query"}},
		{toolnames.MultiSearch, permission.ActionNetwork, tools.MultiSearchPermissionsParams{Query: "query", Engines: []string{"engine"}}},
		{toolnames.ListMCPResources, permission.ActionMCP, tools.ListMCPResourcesPermissionsParams{MCPName: "server"}},
		{toolnames.ReadMCPResource, permission.ActionMCP, tools.ReadMCPResourcePermissionsParams{MCPName: "server", URI: "test://resource"}},
		{toolnames.MCPPrefix + "server_tool", permission.ActionMCP, `{"arg":"example"}`},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			parent := permission.NewPermissionService(dir, permission.ModeManual, nil)
			events := parent.Subscribe(t.Context())
			ask := func(ctx context.Context, prompt permission.WorkerPrompt) (permission.Decision, error) {
				data, err := json.Marshal(prompt)
				if err != nil {
					return permission.Decision{}, err
				}
				var decoded permission.WorkerPrompt
				if err := json.Unmarshal(data, &decoded); err != nil {
					return permission.Decision{}, err
				}
				return permission.ResolveWorkerPrompt(ctx, parent, decoded)
			}
			worker := permission.NewWorkerGate(parent, permission.SnapshotForWorker(parent, "s"), ask)
			done := make(chan permission.Decision, 1)
			go func() {
				done <- worker.Gate(t.Context(), permission.GateRequest{
					SessionID:  "s",
					ToolCallID: "call",
					Access:     permission.Access{Tool: tc.tool, Action: tc.action, AlwaysAsk: true},
					Preview:    permission.Preview{Description: "review", Params: tc.params},
				})
			}()
			select {
			case early := <-done:
				t.Fatalf("gate finished before prompting: %+v", early)
			case event := <-events:
				req := event.Payload
				require.Equal(t, tc.tool, req.ToolName)
				require.Equal(t, "review", req.Description)
				require.Equal(t, tc.params, req.Params)
				require.NotNil(t, req.Done)
				req.DenyReason = "not now"
				require.True(t, parent.Deny(req))
				require.Equal(t, permission.Decision{Outcome: permission.OutcomeUserDeny, Reason: req.DenyReason}, <-done)
			}
		})
	}
}
