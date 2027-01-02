// Package workerpreview registers the tool parameter types used by both
// ends of the worker permission protocol.
package workerpreview

import (
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

func init() {
	permission.RegisterWorkerParams[tools.BashPermissionsParams](toolnames.Bash)
	permission.RegisterWorkerParams[tools.ReadPermissionsParams](toolnames.Read)
	permission.RegisterWorkerParams[tools.LSPermissionsParams](toolnames.LS)
	permission.RegisterWorkerParams[tools.EditPermissionsParams](toolnames.Edit)
	permission.RegisterWorkerParams[tools.WritePermissionsParams](toolnames.Write)
	permission.RegisterWorkerParams[tools.MultiEditPermissionsParams](toolnames.MultiEdit)
	permission.RegisterWorkerParams[tools.ReplaceSymbolPermissionsParams](toolnames.LSPReplaceSymbol)
	permission.RegisterWorkerParams[tools.RenamePermissionsParams](toolnames.LSPRename)
	permission.RegisterWorkerParams[tools.MergePermissionsParams](toolnames.Merge)
	permission.RegisterWorkerParams[tools.DownloadPermissionsParams](toolnames.Download)
	permission.RegisterWorkerParams[tools.FetchPermissionsParams](toolnames.Fetch)
	permission.RegisterWorkerParams[tools.WebFetchPermissionsParams](toolnames.WebFetch)
	permission.RegisterWorkerParams[tools.WebSearchPermissionsParams](toolnames.WebSearch)
	permission.RegisterWorkerParams[tools.MultiSearchPermissionsParams](toolnames.MultiSearch)
	permission.RegisterWorkerParams[tools.ImageGeneratePermissionsParams](toolnames.ImageGenerate)
	permission.RegisterWorkerParams[tools.ImageEditPermissionsParams](toolnames.ImageEdit)
	permission.RegisterWorkerParams[tools.ListMCPResourcesPermissionsParams](toolnames.ListMCPResources)
	permission.RegisterWorkerParams[tools.ReadMCPResourcePermissionsParams](toolnames.ReadMCPResource)
	permission.RegisterWorkerParams[tools.AngelaReloadParams](toolnames.AngelaReload)
}
