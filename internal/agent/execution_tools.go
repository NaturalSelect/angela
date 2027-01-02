package agent

import (
	"fmt"
	"path/filepath"

	"charm.land/fantasy"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/browserhttp"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/scratch"
)

// NOTE: Freeze tool inputs, not the worker's permissions or live services.
type builtinSettings struct {
	LSPEnabled   bool                    `json:"lsp_enabled"`
	MCPResources bool                    `json:"mcp_resources"`
	SkillsPaths  []string                `json:"skills_paths,omitempty"`
	Attribution  *config.Attribution     `json:"attribution,omitempty"`
	Tools        config.Tools            `json:"tools"`
	Web          config.ResolvedWebTools `json:"web"`
}

func newBuiltinSettings(cfg *config.Config) (builtinSettings, error) {
	keys, err := webSearchKeys(cfg.Tools.WebSearch)
	if err != nil {
		return builtinSettings{}, fmt.Errorf("build web search router: %w", err)
	}
	// NOTE: Keep only the resolved endpoints and keys, not their templates.
	search := cfg.Tools.WebSearch
	search.APIKeys = keys
	search.BaseURLs = nil
	return builtinSettings{
		LSPEnabled:   len(cfg.LSP) > 0 || cfg.Options.AutoLSPEnabled(),
		MCPResources: len(cfg.MCP) > 0,
		SkillsPaths:  cfg.Options.SkillsPaths,
		Attribution:  cfg.Options.Attribution,
		Tools: config.Tools{
			Read: cfg.Tools.Read, Ls: cfg.Tools.Ls, Glob: cfg.Tools.Glob, Grep: cfg.Tools.Grep,
			WebSearch: search,
			WebFetch:  config.ToolWebFetch{Engine: cfg.Tools.WebFetch.Engine},
		},
		Web: cfg.Tools.ResolvedWebTools(),
	}, nil
}

// executionTools is the common factory for local execution, the definitions
// advertised by the parent and the real tools run by the sandbox. It needs
// neither a model provider nor any of the conversation services.
func (c *coordinator) executionTools(modelName string, settings builtinSettings) ([]fantasy.AgentTool, error) {
	out, err := c.builtinExecutionTools(modelName, settings)
	if err != nil {
		return nil, err
	}
	if c.mcpClients != nil {
		for _, tool := range tools.GetMCPTools(c.cfg, c.cfg.WorkingDir(), c.mcpClients) {
			out = append(out, tool)
		}
	}
	return out, nil
}

func (c *coordinator) builtinExecutionTools(modelName string, settings builtinSettings) ([]fantasy.AgentTool, error) {
	cfg := settings.Tools.WithResolvedWebTools(settings.Web)
	wd := c.cfg.WorkingDir()
	dataDir := c.cfg.Config().Options.DataDirectory
	logFile := filepath.Join(dataDir, "logs", "angela.log")
	pageClient := browserhttp.NewClient(browserhttp.Options{})
	downloadClient := browserhttp.NewClient(browserhttp.Options{Timeout: tools.DownloadHTTPTimeout})
	webSearchRouter, err := newWebSearchRouter(pageClient, cfg.WebSearch)
	if err != nil {
		return nil, fmt.Errorf("build web search router: %w", err)
	}

	// Without any LSP, Read touches no shared state and can run in parallel.
	readLSPManager := c.lspManager
	if !settings.LSPEnabled {
		readLSPManager = nil
	}
	read := tools.NewReadTool(readLSPManager, c.filetracker, c.skillTracker, wd, cfg.Read, settings.SkillsPaths...)
	if c.execution != nil && settings.LSPEnabled && readLSPManager == nil {
		// Only the worker owns a manager. The parent must still advertise
		// the worker's serial Read, not the local no-LSP default.
		serial, ok := read.(interface{ SetParallel(bool) })
		if !ok {
			return nil, fmt.Errorf("cannot advertise a serial sandbox Read tool")
		}
		serial.SetParallel(false)
	}
	attribution := settings.Attribution
	if attribution == nil {
		attribution = &config.Attribution{}
	}
	out := []fantasy.AgentTool{
		tools.NewBashTool(wd, attribution, modelName),
		tools.NewGitTool(wd),
		tools.NewAngelaLogsTool(logFile),
		tools.NewJobOutputTool(),
		tools.NewJobKillTool(),
		tools.NewDownloadTool(wd, downloadClient),
		tools.NewEditTool(c.lspManager, c.history, c.filetracker, c.fileLocks, wd),
		tools.NewMultiEditTool(c.lspManager, c.history, c.filetracker, c.fileLocks, wd),
		tools.NewFetchTool(wd, pageClient),
		tools.NewWebFetchTool(filepath.Join(dataDir, scratch.WebFetchDir), pageClient, cfg.WebFetch),
		tools.NewWebSearchTool(webSearchRouter),
		tools.NewMultiSearchTool(webSearchRouter),
		tools.NewGlobTool(wd, cfg.Glob),
		tools.NewGrepTool(wd, cfg.Grep),
		tools.NewLsTool(wd, cfg.Ls),
		tools.NewSourcegraphTool(pageClient),
		read,
		tools.NewWriteTool(c.lspManager, c.history, c.filetracker, c.fileLocks, wd),
	}
	if settings.LSPEnabled {
		out = append(
			out,
			tools.NewDiagnosticsTool(c.lspManager),
			tools.NewReferencesTool(c.lspManager),
			tools.NewLSPRestartTool(c.lspManager),
			tools.NewSymbolsTool(c.lspManager),
			tools.NewDefinitionTool(c.lspManager),
			tools.NewCallHierarchyTool(c.lspManager),
			tools.NewRenameTool(c.lspManager, c.history, c.filetracker, c.fileLocks),
			tools.NewReplaceSymbolTool(c.lspManager, c.history, c.filetracker, c.fileLocks),
		)
	}
	if settings.MCPResources {
		out = append(
			out,
			tools.NewListMCPResourcesTool(c.cfg, c.mcpClients),
			tools.NewReadMCPResourceTool(c.cfg, c.mcpClients),
		)
	}
	return out, nil
}
