package tools

import (
	"encoding/json"

	"github.com/NaturalSelect/angela/internal/toolnames"
)

// FileChange describes one file rewritten by a tool. Path is recorded as
// supplied by the tool and may be relative to its working directory.
type FileChange struct {
	Path       string
	OldContent string
	NewContent string
	Created    bool
}

// DecodeFileChanges returns nil for untracked tools, invalid metadata or
// missing paths. Write records the new content in its input, not its result.
func DecodeFileChanges(toolName, callInput, resultMetadata string) []FileChange {
	data := []byte(resultMetadata)
	var change FileChange
	switch toolName {
	case toolnames.Edit:
		in, ok := decodeInput[EditParams](callInput)
		var meta EditResponseMetadata
		if !ok || json.Unmarshal(data, &meta) != nil {
			return nil
		}
		change = FileChange{in.FilePath, meta.OldContent, meta.NewContent, meta.Created}
	case toolnames.MultiEdit:
		in, ok := decodeInput[MultiEditParams](callInput)
		var meta MultiEditResponseMetadata
		if !ok || json.Unmarshal(data, &meta) != nil {
			return nil
		}
		change = FileChange{in.FilePath, meta.OldContent, meta.NewContent, meta.Created}
	case toolnames.Write:
		in, ok := decodeInput[WriteParams](callInput)
		var meta WriteResponseMetadata
		if !ok || json.Unmarshal(data, &meta) != nil {
			return nil
		}
		change = FileChange{in.FilePath, meta.OldContent, in.Content, meta.Created}
	case toolnames.LSPReplaceSymbol:
		var meta ReplaceSymbolResponseMetadata
		if json.Unmarshal(data, &meta) != nil {
			return nil
		}
		change = FileChange{Path: meta.FilePath, OldContent: meta.OldContent, NewContent: meta.NewContent}
	case toolnames.LSPRename:
		var meta RenameResponseMetadata
		if json.Unmarshal(data, &meta) != nil {
			return nil
		}
		var changes []FileChange
		for _, f := range meta.Files {
			if f.Path != "" {
				changes = append(changes, FileChange{Path: f.Path, OldContent: f.OldContent, NewContent: f.NewContent})
			}
		}
		return changes
	default:
		return nil
	}
	if change.Path == "" {
		return nil
	}
	return []FileChange{change}
}
