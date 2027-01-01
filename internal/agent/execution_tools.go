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

// executionTools is the common factory for local execution, the definitions
// advertised by the parent and the real tools run by the sandbox. It needs
// neither a model provider nor any of the conversation services.
func (c *coordinator) executionTools(modelName string) ([]fantasy.AgentTool, error) {
	out, err := c.builtinExecutionTools(modelName)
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

func (c *coordinator) builtinExecutionTools(modelName string) ([]fantasy.AgentTool, error) {
	cfg := c.cfg.Config()
	wd := c.cfg.WorkingDir()
	logFile := filepath.Join(cfg.Options.DataDirectory, "logs", "angela.log")
	pageClient := browserhttp.NewClient(browserhttp.Options{})
	downloadClient := browserhttp.NewClient(browserhttp.Options{Timeout: tools.DownloadHTTPTimeout})
	webSearchRouter, err := c.newWebSearchRouter(pageClient)
	if err != nil {
		return nil, fmt.Errorf("build web search router: %w", err)
	}

	lspEnabled := len(cfg.LSP) > 0 || cfg.Options.AutoLSPEnabled()
	// Without any LSP, Read touches no shared state and can run in parallel.
	readLSPManager := c.lspManager
	if !lspEnabled {
		readLSPManager = nil
	}
	read := tools.NewReadTool(readLSPManager, c.filetracker, c.skillTracker, wd, cfg.Tools.Read, cfg.Options.SkillsPaths...)
	if c.execution != nil && lspEnabled && readLSPManager == nil {
		// Only the worker owns a manager. The parent must still advertise
		// the worker's serial Read, not the local no-LSP default.
		serial, ok := read.(interface{ SetParallel(bool) })
		if !ok {
			return nil, fmt.Errorf("cannot advertise a serial sandbox Read tool")
		}
		serial.SetParallel(false)
	}
	attribution := cfg.Options.Attribution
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
		tools.NewWebFetchTool(filepath.Join(cfg.Options.DataDirectory, scratch.WebFetchDir), pageClient, cfg.Tools.WebFetch),
		tools.NewWebSearchTool(webSearchRouter),
		tools.NewMultiSearchTool(webSearchRouter),
		tools.NewGlobTool(wd, cfg.Tools.Glob),
		tools.NewGrepTool(wd, cfg.Tools.Grep),
		tools.NewLsTool(wd, cfg.Tools.Ls),
		tools.NewSourcegraphTool(pageClient),
		read,
		tools.NewWriteTool(c.lspManager, c.history, c.filetracker, c.fileLocks, wd),
	}
	if lspEnabled {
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
	if len(cfg.MCP) > 0 {
		out = append(
			out,
			tools.NewListMCPResourcesTool(c.cfg, c.mcpClients),
			tools.NewReadMCPResourceTool(c.cfg, c.mcpClients),
		)
	}
	return out, nil
}
