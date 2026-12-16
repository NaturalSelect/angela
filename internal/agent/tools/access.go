package tools

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/filepathext"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// MergePermissionsParams is what the approval dialog renders for a
// merge. The proposal being handed back is shown as a diff, so it
// carries both sides like the file tools' equivalents do.
type MergePermissionsParams struct {
	Name       string `json:"name"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

// DiffPreview lets the permission package offer this merge proposal to
// an external code editor for review, without importing this package.
func (p MergePermissionsParams) DiffPreview() (filePath, oldContent, newContent string) {
	return p.Name, p.OldContent, p.NewContent
}

// MCPIdentity is implemented by the dynamic MCP tools, which carry the
// server and the tool they call.
//
// Their generated name cannot be taken apart again: both halves may
// hold underscores, so MCP_prod_admin_delete_user reads equally well as
// prod/admin_delete_user and prod_admin/delete_user. Guessing decides
// which rules apply, so the identity has to come from the tool.
type MCPIdentity interface {
	MCP() string
	MCPToolName() string
}

// AccessOfTool maps a tool call to the access it requests, with the
// tool itself in hand. Prefer it over AccessOf: it is the only form
// that can describe a dynamic MCP call correctly.
func AccessOfTool(tool fantasy.AgentTool, toolName, rawInput, workingDir string) (permission.Access, bool) {
	if id, ok := tool.(MCPIdentity); ok {
		return permission.Access{
			Tool:    toolName,
			Action:  permission.ActionMCP,
			Server:  id.MCP(),
			MCPTool: id.MCPToolName(),
		}, true
	}
	access, ok := AccessOf(toolName, rawInput, workingDir)
	if fetch, isFetch := tool.(*webFetchTool); isFetch && ok {
		if toolName != toolnames.WebFetch {
			return permission.Access{}, false
		}
		route, err := fetch.routeFor(access.URL)
		if err != nil {
			return permission.Access{}, false
		}
		access.URL = route.target
		if route.via != nil {
			access.ViaURL = route.via.endpoint
		}
	}
	return access, ok
}

// PreviewOfTool describes a call for the approval dialog, naming a
// dynamic MCP tool by the identity it reports rather than by a guess
// made from its name.
func PreviewOfTool(tool fantasy.AgentTool, toolName, rawInput, workingDir string) permission.Preview {
	if id, ok := tool.(MCPIdentity); ok {
		return permission.Preview{
			Description: fmt.Sprintf(
				"execute %s/%s with the following parameters:", id.MCP(), id.MCPToolName(),
			),
			Params: rawInput,
		}
	}
	if _, ok := tool.(*webFetchTool); ok {
		access, valid := AccessOfTool(tool, toolName, rawInput, workingDir)
		if !valid {
			return permission.Preview{}
		}
		return webFetchPreview(access.URL, access.ViaURL)
	}
	return PreviewOf(toolName, rawInput, workingDir)
}

func webFetchPreview(target, via string) permission.Preview {
	params := WebFetchPermissionsParams{URL: displayFetchURL(target)}
	description := "Fetch content from URL: " + params.URL
	if via != "" {
		endpoint, _ := url.Parse(via)
		params.ViaOrigin = endpoint.Scheme + "://" + endpoint.Host
		params.Notice = "The full query is forwarded. A temporary failure may trigger a direct request."
		description = fmt.Sprintf("Fetch via DeepSeek at %s. %s Target: %s", params.ViaOrigin, params.Notice, params.URL)
	}
	return permission.Preview{Description: description, Params: params}
}

// AccessOf maps a tool call to the access it requests. It is the only
// place in the permission system that knows about individual tools:
// everything downstream decides on the returned Access alone.
//
// It reports false for a tool it does not know and for input it cannot
// decode, which callers must treat as fail-closed. Adding a tool
// without adding it here therefore denies the tool rather than
// silently exempting it from permission checks.
//
// A dynamic MCP tool is among the ones it cannot describe, because only
// the tool knows which underscore in its name separates the server from
// the tool. Callers holding the tool use AccessOfTool instead.
func AccessOf(toolName, rawInput, workingDir string) (permission.Access, bool) {
	access := permission.Access{Tool: toolName}

	resolve := func(path string) string {
		switch {
		case path == "" || path == ".":
			return workingDir
		// SmartIsAbs, not filepath.IsAbs: the tools reach their files
		// through filepathext.SmartJoin, which on Windows treats a
		// leading slash as absolute even without a volume. Judging
		// such a path as workspace-relative would describe a file the
		// tool is not going to touch.
		case filepathext.SmartIsAbs(path):
			return filepath.Clean(path)
		default:
			return filepath.Join(workingDir, path)
		}
	}

	if strings.HasPrefix(toolName, toolnames.MCPPrefix) {
		return access, false
	}

	switch toolName {
	case toolnames.Bash:
		p, ok := decodeInput[BashParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionExecute
		access.Command = p.Command
		access.Path = resolve(p.WorkingDir)

	case toolnames.Git:
		// Runs git in argv form after the tool itself has judged the
		// verb read-only, so it reads the checkout the same way Grep
		// does rather than the open-ended way Bash does.
		access.Action = permission.ActionRead
		access.Path = resolve("")

	case toolnames.Edit:
		p, ok := decodeInput[EditParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionEdit
		access.Path = resolve(p.FilePath)

	case toolnames.MultiEdit:
		p, ok := decodeInput[MultiEditParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionEdit
		access.Path = resolve(p.FilePath)

	case toolnames.Write:
		p, ok := decodeInput[WriteParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionEdit
		access.Path = resolve(p.FilePath)

	case toolnames.LSPReplaceSymbol:
		p, ok := decodeInput[ReplaceSymbolParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionEdit
		access.Path = resolve(p.FilePath)

	case toolnames.LSPRename:
		p, ok := decodeInput[RenameParams](rawInput)
		if !ok {
			return access, false
		}
		// A rename rewrites every file holding a reference, so the
		// access covers the search root rather than one file.
		access.Action = permission.ActionEdit
		access.Path = resolve(p.Path)

	case toolnames.Read:
		p, ok := decodeInput[ReadParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionRead
		access.Path = resolve(p.FilePath)

	case toolnames.LS:
		p, ok := decodeInput[LSParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionList
		access.Path = resolve(p.Path)

	case toolnames.Glob:
		p, ok := decodeInput[GlobParams](rawInput)
		if !ok {
			return access, false
		}
		// The literal head of the pattern is part of the search root,
		// so a pattern climbing out with ".." stays visible.
		prefix, _ := filepathext.SplitGlobPrefix(p.Pattern)
		access.Action = permission.ActionList
		access.Path = resolve(filepathext.SmartJoin(p.Path, prefix))

	case toolnames.Grep:
		p, ok := decodeInput[GrepParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionRead
		access.Path = resolve(p.Path)

	case toolnames.LSPDiagnostics:
		p, ok := decodeInput[DiagnosticsParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionRead
		access.Path = resolve(p.FilePath)

	case toolnames.LSPSymbols:
		p, ok := decodeInput[SymbolsParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionRead
		access.Path = resolve(p.FilePath)

	case toolnames.LSPReferences:
		p, ok := decodeInput[ReferencesParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionRead
		access.Path = resolve(p.Path)

	case toolnames.LSPDefinition:
		p, ok := decodeInput[DefinitionParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionRead
		access.Path = resolve(p.Path)

	case toolnames.LSPCallHierarchy:
		p, ok := decodeInput[CallHierarchyParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionRead
		access.Path = resolve(p.Path)

	case toolnames.Download:
		p, ok := decodeInput[DownloadParams](rawInput)
		if !ok {
			return access, false
		}
		// A download both fetches and writes, so it carries the file it
		// lands in alongside the URL.
		access.Action = permission.ActionNetwork
		access.URL = p.URL
		access.Path = resolve(p.FilePath)

	case toolnames.Fetch:
		p, ok := decodeInput[FetchParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionNetwork
		access.URL = p.URL

	case toolnames.WebFetch:
		p, ok := decodeInput[WebFetchParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionNetwork
		access.URL = p.URL

	case toolnames.WebSearch:
		p, ok := decodeInput[WebSearchParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionNetwork
		access.URL = p.Query

	case toolnames.MultiSearch:
		p, ok := decodeInput[MultiSearchParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionNetwork
		access.URL = p.Query

	case toolnames.Sourcegraph:
		p, ok := decodeInput[SourcegraphParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionNetwork
		access.URL = p.Query

	case toolnames.ImageGenerate:
		if _, ok := decodeInput[ImageGenerateParams](rawInput); !ok {
			return access, false
		}
		// URL is a pseudo-host, not a real address: session-level network
		// grants are scoped by this string the same way they would be by
		// a domain, since there is no URL of the model's choosing here.
		access.Action = permission.ActionNetwork
		access.URL = "openai-images"

	case toolnames.ImageEdit:
		if _, ok := decodeInput[ImageEditParams](rawInput); !ok {
			return access, false
		}
		access.Action = permission.ActionNetwork
		access.URL = "openai-images"

	case toolnames.ListMCPResources:
		p, ok := decodeInput[ListMCPResourcesParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionMCP
		access.Server = p.MCPName

	case toolnames.ReadMCPResource:
		p, ok := decodeInput[ReadMCPResourceParams](rawInput)
		if !ok {
			return access, false
		}
		access.Action = permission.ActionMCP
		access.Server = p.MCPName
		access.MCPTool = p.URI

	case toolnames.JobKill:
		// Killing a job only reaches a shell this agent started under
		// an already approved bash call, so the gate sat on that call.
		access.Action = permission.ActionRead

	case toolnames.LSPRestart:
		// Restarts a server the user configured; it starts nothing new.
		access.Action = permission.ActionRead

	case toolnames.AngelaReload:
		// Reloading can start MCP server processes and activate hook
		// commands named in the config, so it counts as execution. It is
		// marked to always ask: no grant, hook or allow rule skips the
		// prompt, and only yolo mode does.
		access.Action = permission.ActionExecute
		access.AlwaysAsk = true

	case toolnames.Merge:
		// Reaches no file and runs nothing, but it is the one moment
		// the user decides whether this branch's result crosses back
		// and the branch ends. Never in scope: the gate always asks.
		access.Action = permission.ActionMerge

	case toolnames.ProposalWrite, toolnames.ProposalEdit, toolnames.ProposalRead:
		// The proposal is the branch's own draft, held in memory and
		// never written anywhere. The gate that matters sits on merge,
		// where the user decides whether the finished text crosses
		// back; stopping to approve each revision on the way there
		// would ask about a document that reaches nothing.
		access.Action = permission.ActionRead

	case toolnames.Agent, toolnames.Todos, toolnames.Question, toolnames.AngelaInfo,
		toolnames.AngelaLogs, toolnames.JobOutput, toolnames.LoadReport:
		// These read state the agent already has. The real gate sits on
		// the calls a subagent goes on to make.
		access.Action = permission.ActionRead

	case toolnames.AgentStatus, toolnames.AgentStop:
		// Both only reach background agents this very conversation
		// launched, each of which was gated when it was started. A
		// background branch is the one agent AgentStop must not end, since
		// that discards the user's work in it; the tool itself refuses.
		access.Action = permission.ActionRead

	default:
		return access, false
	}

	return access, true
}

// PreviewOf builds what the permission dialog shows for a tool call.
// It sits next to AccessOf because both answer a per-tool question the
// rest of the permission system must not have to ask: AccessOf says
// what a call reaches, PreviewOf says how to show it.
//
// Tools that render their own preview are absent here: they compute a
// diff from the file they are about to rewrite, which cannot be
// derived from the arguments alone. They get a ticket instead.
func PreviewOf(toolName, rawInput, workingDir string) permission.Preview {
	switch toolName {
	case toolnames.Bash:
		if p, ok := decodeInput[BashParams](rawInput); ok {
			return permission.Preview{
				Description: "Execute command: " + p.Command,
				Params:      BashPermissionsParams(p),
			}
		}

	case toolnames.Read:
		if p, ok := decodeInput[ReadParams](rawInput); ok {
			return permission.Preview{
				Description: "Read file outside working directory: " + p.FilePath,
				Params:      ReadPermissionsParams(p),
			}
		}

	case toolnames.LS:
		if p, ok := decodeInput[LSParams](rawInput); ok {
			return permission.Preview{
				Description: "List directory outside working directory: " + p.Path,
				Params:      LSPermissionsParams(p),
			}
		}

	case toolnames.Download:
		if p, ok := decodeInput[DownloadParams](rawInput); ok {
			return permission.Preview{
				Description: fmt.Sprintf("Download file from URL: %s to %s", p.URL, p.FilePath),
				Params:      DownloadPermissionsParams(p),
			}
		}

	case toolnames.Fetch:
		if p, ok := decodeInput[FetchParams](rawInput); ok {
			return permission.Preview{
				Description: "Fetch content from URL: " + p.URL,
				Params:      FetchPermissionsParams(p),
			}
		}

	case toolnames.WebFetch:
		if p, ok := decodeInput[WebFetchParams](rawInput); ok {
			return webFetchPreview(p.URL, "")
		}

	case toolnames.WebSearch:
		if p, ok := decodeInput[WebSearchParams](rawInput); ok {
			return permission.Preview{
				Description: "Search the web for: " + p.Query,
				Params:      WebSearchPermissionsParams(p),
			}
		}

	case toolnames.MultiSearch:
		if p, ok := decodeInput[MultiSearchParams](rawInput); ok {
			return permission.Preview{
				Description: "Search multiple web search engines for: " + p.Query,
				Params:      MultiSearchPermissionsParams(p),
			}
		}

	case toolnames.ImageGenerate:
		if p, ok := decodeInput[ImageGenerateParams](rawInput); ok {
			return permission.Preview{
				Description: "Generate image: " + p.Prompt,
				Params:      ImageGeneratePermissionsParams(p),
			}
		}

	case toolnames.ImageEdit:
		if p, ok := decodeInput[ImageEditParams](rawInput); ok {
			return permission.Preview{
				Description: fmt.Sprintf(
					"Edit image: %s (image_ids: [%s], file_paths: [%s])",
					p.Prompt, strings.Join(p.ImageIDs, ", "), strings.Join(p.FilePaths, ", "),
				),
				Params: ImageEditPermissionsParams(p),
			}
		}

	case toolnames.ListMCPResources:
		if p, ok := decodeInput[ListMCPResourcesParams](rawInput); ok {
			return permission.Preview{
				Description: "List MCP resources from " + p.MCPName,
				Params:      ListMCPResourcesPermissionsParams(p),
			}
		}

	case toolnames.ReadMCPResource:
		if p, ok := decodeInput[ReadMCPResourceParams](rawInput); ok {
			return permission.Preview{
				Description: "Read MCP resource from " + p.MCPName,
				Params:      ReadMCPResourcePermissionsParams(p),
			}
		}

	case toolnames.AngelaReload:
		return permission.Preview{
			Description: "Reload Angela config, skills and MCP servers from disk (may start or restart MCP server processes and activate changed hook commands)",
			Params:      AngelaReloadParams{},
		}
	}

	return permission.Preview{}
}

func decodeInput[T any](raw string) (T, bool) {
	var params T
	if strings.TrimSpace(raw) == "" {
		return params, true
	}
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		var zero T
		return zero, false
	}
	return params, true
}
