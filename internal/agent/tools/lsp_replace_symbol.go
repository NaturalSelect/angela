package tools

import (
	"context"
	_ "embed"
	"fmt"
	"math"
	"os"
	"strings"
	"unicode"

	"charm.land/fantasy"
	powernap "github.com/charmbracelet/x/powernap/pkg/lsp"
	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"

	"github.com/NaturalSelect/angela/internal/diff"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/lsp"
	lsputil "github.com/NaturalSelect/angela/internal/lsp/util"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

type ReplaceSymbolParams struct {
	Symbol      string `json:"symbol" description:"The symbol name to target (e.g., function name, method name, type name)"`
	FilePath    string `json:"file_path" description:"The path to the file containing the symbol"`
	Replacement string `json:"replacement,omitempty" description:"The replacement text. Required for 'replace' action. For 'add_before'/'add_after', the text to insert. Ignored for 'delete'."`
	Action      string `json:"action,omitempty" description:"Operation to perform: 'replace' (default, replace entire symbol), 'add_before' (insert before symbol), 'add_after' (insert after symbol), 'delete' (remove symbol entirely)"`
}

//go:embed lsp_replace_symbol.md
var replaceSymbolDescription string

// ReplaceSymbolResponseMetadata carries diff data for the renderer.
type ReplaceSymbolResponseMetadata struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content"`
	NewContent string `json:"new_content"`
	Action     string `json:"action"`
	Additions  int    `json:"additions"`
	Removals   int    `json:"removals"`
}

// ReplaceSymbolPermissionsParams carries diff data for the permission dialog.
type ReplaceSymbolPermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content"`
	NewContent string `json:"new_content"`
}

// DiffPreview lets the permission package offer this replacement to an
// external code editor for review.
func (p ReplaceSymbolPermissionsParams) DiffPreview() (filePath, oldContent, newContent string) {
	return p.FilePath, p.OldContent, p.NewContent
}

type replaceSymbolTool struct {
	fantasy.AgentTool

	lspManager  *lsp.Manager
	files       history.Service
	filetracker filetracker.Service
}

func NewReplaceSymbolTool(
	lspManager *lsp.Manager,
	files history.Service,
	filetracker filetracker.Service,
) fantasy.AgentTool {
	t := &replaceSymbolTool{
		lspManager:  lspManager,
		files:       files,
		filetracker: filetracker,
	}
	t.AgentTool = NewTool(toolnames.LSPReplaceSymbol, replaceSymbolDescription, t.run)
	return t
}

func (t *replaceSymbolTool) run(ctx context.Context, params ReplaceSymbolParams, call fantasy.ToolCall) Result {
	plan := t.plan(ctx, params)
	if plan.Response != nil {
		return *plan.Response
	}
	return plan.Apply(ctx)
}

func (t *replaceSymbolTool) Plan(ctx context.Context, call fantasy.ToolCall) (Plan, error) {
	params, ok := decodeInput[ReplaceSymbolParams](call.Input)
	if !ok {
		return settled(Fail(fmt.Sprintf("invalid input for %s", toolnames.LSPReplaceSymbol))), nil
	}
	return t.plan(ctx, params), nil
}

// plan locates the symbol and works out the file's new content. Every
// query it makes is read-only: the language server is only asked where
// the symbol is, and the file is only read.
func (t *replaceSymbolTool) plan(ctx context.Context, params ReplaceSymbolParams) Plan {
	if params.Symbol == "" {
		return settled(Fail("symbol is required"))
	}
	if params.FilePath == "" {
		return settled(Fail("file_path is required"))
	}

	action := params.Action
	if action == "" {
		action = "replace"
	}
	switch action {
	case "replace", "add_before", "add_after", "delete":
	default:
		return settled(Failf("invalid action %q: must be replace, add_before, add_after, or delete", action))
	}
	if action != "delete" && params.Replacement == "" {
		return settled(Failf("replacement is required for action %q", action))
	}

	t.lspManager.Start(ctx, params.FilePath)

	client := findLSPClient(t.lspManager, params.FilePath)
	if client == nil {
		return settled(Failf("no LSP client handles file: %s", params.FilePath))
	}

	symbols, err := client.DocumentSymbols(ctx, params.FilePath)
	if err != nil {
		return settled(Failf("failed to get document symbols: %s", err))
	}

	target := findSymbolByName(symbols, params.Symbol)
	if target == nil {
		return settled(Failf("symbol '%s' not found in %s", params.Symbol, params.FilePath))
	}

	return t.planRange(ctx, params, action, target.GetRange(), client.GetOffsetEncoding())
}

// planRange previews the replacement once the language server has located it.
func (t *replaceSymbolTool) planRange(ctx context.Context, params ReplaceSymbolParams, action string, rng protocol.Range, encoding powernap.OffsetEncoding) Plan {
	content, err := os.ReadFile(params.FilePath)
	if err != nil {
		return settled(FailErr("failed to read file", err))
	}

	planned := diskState{exists: true, content: content}
	oldContent := string(content)
	lines := strings.Split(oldContent, "\n")
	rng = inclusiveEnd(rng)
	startLine := int(rng.Start.Line)
	endLine := int(rng.End.Line)
	if startLine >= len(lines) || endLine >= len(lines) {
		return settled(Fail("symbol range exceeds file length"))
	}

	newContent := spliceSymbol(lines, action, params.Replacement, rng, encoding)
	sessionID := GetSessionFromContext(ctx)

	return Plan{
		Preview: permission.Preview{
			Description: fmt.Sprintf("%s symbol '%s' in %s", action, params.Symbol, params.FilePath),
			Params: ReplaceSymbolPermissionsParams{
				FilePath:   params.FilePath,
				OldContent: oldContent,
				NewContent: newContent,
			},
		},
		Apply: func(ctx context.Context) Result {
			return t.apply(ctx, params, action, sessionID, planned, newContent, startLine, endLine)
		},
	}
}

// inclusiveEnd turns an end at column 0 of a later line into the end of the
// previous line.
//
// NOTE: Some servers, such as python-lsp-server, end a symbol after its
// trailing newline, so the next line would otherwise count as the symbol's
// suffix and be glued onto the replacement.
func inclusiveEnd(rng protocol.Range) protocol.Range {
	if rng.End.Character == 0 && rng.End.Line > rng.Start.Line {
		rng.End.Line--
		rng.End.Character = math.MaxUint32
	}
	return rng
}

// spliceSymbol rebuilds the file's lines with the symbol's range
// replaced, surrounded or removed.
func spliceSymbol(lines []string, action, replacement string, rng protocol.Range, encoding powernap.OffsetEncoding) string {
	startLine, endLine := rng.Start.Line, rng.End.Line

	var newLines []string
	switch action {
	case "replace", "delete":
		first, last := lines[startLine], lines[endLine]
		prefix := first[:lsputil.CharacterToByteOffset(first, rng.Start.Character, encoding)]
		suffix := last[lsputil.CharacterToByteOffset(last, rng.End.Character, encoding):]
		if action == "delete" {
			prefix = keepBeforeDeletion(prefix)
			replacement = ""
		} else {
			prefix = keepBeforeReplacement(prefix, replacement)
		}
		newLines = make([]string, 0, len(lines))
		newLines = append(newLines, lines[:startLine]...)
		if strings.TrimSpace(prefix) != "" || strings.TrimSpace(suffix) != "" {
			newLines = append(newLines, prefix+replacement+suffix)
		} else if action == "replace" {
			newLines = append(newLines, replacement)
		}
		newLines = append(newLines, lines[endLine+1:]...)
	case "add_before":
		inserted := strings.Split(replacement, "\n")
		newLines = make([]string, 0, len(lines)+len(inserted))
		newLines = append(newLines, lines[:startLine]...)
		newLines = append(newLines, inserted...)
		newLines = append(newLines, lines[startLine:]...)
	case "add_after":
		inserted := strings.Split(replacement, "\n")
		newLines = make([]string, 0, len(lines)+len(inserted))
		newLines = append(newLines, lines[:endLine+1]...)
		newLines = append(newLines, inserted...)
		newLines = append(newLines, lines[endLine+1:]...)
	}
	return strings.Join(newLines, "\n")
}

// keepBeforeDeletion returns the text ahead of a deleted symbol that stays.
// The declaration words that start the symbol go with it.
func keepBeforeDeletion(prefix string) string {
	return prefix[:declarationHeadStart(prefix)]
}

// keepBeforeReplacement returns the text ahead of a replaced symbol that
// stays. Everything is kept except the declaration words the replacement
// repeats, so "type " before "Foo struct{}" is not doubled by a replacement
// that starts with "type".
//
// NOTE: A prefix that is only whitespace is dropped, whether or not code
// follows the symbol, so a replacement always carries the indentation it
// should end up with.
func keepBeforeReplacement(prefix, replacement string) string {
	kept := prefix
	headStart := declarationHeadStart(prefix)
	head := strings.TrimRight(prefix[headStart:], " \t")
	repeating := strings.TrimLeft(replacement, " \t")
	for i := range len(head) {
		if isBlank(head[i]) || (i > 0 && !isBlank(head[i-1])) {
			continue
		}
		rest, repeated := strings.CutPrefix(repeating, head[i:])
		if repeated && (rest == "" || isBlank(rest[0]) || rest[0] == '\n') {
			kept = prefix[:headStart+i]
			break
		}
	}
	if strings.TrimSpace(kept) == "" {
		return ""
	}
	return kept
}

// declarationHeadStart returns where the run of bare words ending prefix
// begins, such as the "pub async" before a function. Some language servers
// start a symbol's range after those words, so they belong to the symbol.
// Anything with punctuation, such as a sibling's "x: i32,", is other code and
// ends the run. It returns len(prefix) when prefix does not end in a bare word.
func declarationHeadStart(prefix string) int {
	start := len(prefix)
	end := len(strings.TrimRight(prefix, " \t"))
	for end > 0 {
		wordStart := strings.LastIndexAny(prefix[:end], " \t") + 1
		if !isBareWord(prefix[wordStart:end]) {
			break
		}
		start = wordStart
		end = len(strings.TrimRight(prefix[:wordStart], " \t"))
	}
	return start
}

func isBareWord(word string) bool {
	if word == "" {
		return false
	}
	for _, r := range word {
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isBlank(b byte) bool {
	return b == ' ' || b == '\t'
}

func (t *replaceSymbolTool) apply(
	ctx context.Context,
	params ReplaceSymbolParams,
	action, sessionID string,
	planned diskState,
	newContent string,
	startLine, endLine int,
) Result {
	oldContent := string(planned.content)
	c := fileCommitter{t.files, t.filetracker}
	if err := c.commit(ctx, sessionID, params.FilePath, planned, oldContent, newContent); err != nil {
		return Fail(err.Error())
	}

	notifyLSPs(ctx, t.lspManager, params.FilePath)

	var summary string
	switch action {
	case "replace":
		summary = fmt.Sprintf("Replaced symbol '%s' in %s (lines %d-%d)", params.Symbol, params.FilePath, startLine+1, endLine+1)
	case "add_before":
		summary = fmt.Sprintf("Inserted before symbol '%s' in %s (before line %d)", params.Symbol, params.FilePath, startLine+1)
	case "add_after":
		summary = fmt.Sprintf("Inserted after symbol '%s' in %s (after line %d)", params.Symbol, params.FilePath, endLine+1)
	case "delete":
		summary = fmt.Sprintf("Deleted symbol '%s' from %s (lines %d-%d)", params.Symbol, params.FilePath, startLine+1, endLine+1)
	}

	_, additions, removals := diff.GenerateDiff(oldContent, newContent, params.FilePath)
	return Ok(summary + "\n" + getDiagnostics(params.FilePath, t.lspManager)).WithMetadata(ReplaceSymbolResponseMetadata{
		FilePath:   params.FilePath,
		OldContent: oldContent,
		NewContent: newContent,
		Action:     action,
		Additions:  additions,
		Removals:   removals,
	})
}

// findSymbolByName searches for a symbol by name in the document symbol tree.
func findSymbolByName(symbols []protocol.DocumentSymbolResult, name string) protocol.DocumentSymbolResult {
	for _, sym := range symbols {
		if sym.GetName() == name {
			return sym
		}
		if ds, ok := sym.(*protocol.DocumentSymbol); ok && len(ds.Children) > 0 {
			children := make([]protocol.DocumentSymbolResult, len(ds.Children))
			for i := range ds.Children {
				children[i] = &ds.Children[i]
			}
			if found := findSymbolByName(children, name); found != nil {
				return found
			}
		}
	}
	return nil
}
