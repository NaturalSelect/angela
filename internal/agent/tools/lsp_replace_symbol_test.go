package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	powernap "github.com/charmbracelet/x/powernap/pkg/lsp"
	"github.com/charmbracelet/x/powernap/pkg/lsp/protocol"
	"github.com/stretchr/testify/require"
)

func TestReplaceSymbolRejectsChangedFileAfterPreview(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file.go")
	require.NoError(t, os.WriteFile(path, []byte("func Foo() {}\n"), 0o644))
	tool := NewReplaceSymbolTool(nil, nil, nil, nil).(*replaceSymbolTool)
	params := ReplaceSymbolParams{FilePath: path, Symbol: "Foo", Replacement: "func Bar() {}"}
	rng := protocol.Range{End: protocol.Position{Character: 13}}
	plan := tool.planRange(t.Context(), params, "replace", rng, powernap.UTF8)
	requireStalePlan(t, t.Context(), plan, path, "func Updated() {}\n")
}

// TestReplaceSymbolRecordsBothSides pins that applying a symbol
// replacement leaves both the old and the new content in history.
// Recording only the old side means the timeline can say what a file
// was but not what it became, so the file viewer shows a change that
// appears to go nowhere.
//
// The plan phase needs a live language server, so this drives the apply
// closure directly — that is where the history write lives.
func TestReplaceSymbolRecordsBothSides(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o644))

	files, recorded := newRecordingHistoryService(t, "", true)
	tool := NewReplaceSymbolTool(nil, files, newFileTracker(t, time.Now()), nil).(*replaceSymbolTool)

	resp := tool.apply(t.Context(),
		ReplaceSymbolParams{Symbol: "Foo", FilePath: path},
		"replace", "s1", diskState{exists: true, content: []byte("old\n")}, "new\n", 0, 0).Response()
	require.False(t, resp.IsError)

	require.Equal(t, []string{"old\n", "new\n"}, *recorded,
		"history must hold both sides of the change")

	written, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new\n", string(written))
}

// TestReplaceSymbolRecordsAdditionsAndRemovals pins that, like Edit,
// Write and MultiEdit, the applied change carries a precomputed +N/-M
// count in its metadata. The renderer's summary line reads these fields
// directly rather than diffing at render time.
func TestReplaceSymbolRecordsAdditionsAndRemovals(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o644))

	tool := NewReplaceSymbolTool(nil, newHistoryService(t, "", true), newFileTracker(t, time.Now()), nil).(*replaceSymbolTool)

	resp := tool.apply(t.Context(),
		ReplaceSymbolParams{Symbol: "Foo", FilePath: path},
		"replace", "s1", diskState{exists: true, content: []byte("old\n")}, "new\n", 0, 0).Response()
	require.False(t, resp.IsError)

	var meta ReplaceSymbolResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Equal(t, 1, meta.Additions)
	require.Equal(t, 1, meta.Removals)
}

// TestReplaceSymbolKeepsContentChangedOutsideTheSession pins that a file
// edited behind Angela's back keeps that state in the timeline, rather
// than having it overwritten as if it had never existed.
func TestReplaceSymbolKeepsContentChangedOutsideTheSession(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	const before = "what is on disk now"
	require.NoError(t, os.WriteFile(path, []byte(before), 0o644))

	files, recorded := newRecordingHistoryService(t, "what history last saw", false)
	tool := NewReplaceSymbolTool(nil, files, newFileTracker(t, time.Now()), nil).(*replaceSymbolTool)

	tool.apply(t.Context(),
		ReplaceSymbolParams{Symbol: "Foo", FilePath: path},
		"replace", "s1", diskState{exists: true, content: []byte(before)}, "new", 0, 0)

	require.Equal(t, []string{"what is on disk now", "new"}, *recorded)
}

// TestSpliceSymbol pins the four ways a symbol's range can be rewritten.
// The line arithmetic is off-by-one prone and silently produces a valid
// but wrong file, which no compiler catches.
func TestSpliceSymbol(t *testing.T) {
	t.Parallel()

	lines := []string{"a", "b", "c", "d"}
	rng := protocol.Range{Start: protocol.Position{Line: 1}, End: protocol.Position{Line: 2, Character: 1}}

	cases := map[string]struct {
		action string
		want   string
	}{
		"replace swaps the range":     {"replace", "a\nX\nd"},
		"add_before keeps the symbol": {"add_before", "a\nX\nb\nc\nd"},
		"add_after keeps the symbol":  {"add_after", "a\nb\nc\nX\nd"},
		"delete removes the range":    {"delete", "a\nd"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, spliceSymbol(lines, tc.action, "X", rng, powernap.UTF8))
		})
	}
}

func TestSpliceSymbolSharedLines(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, content string
		start, end    uint32
		encoding      powernap.OffsetEncoding
		replaced      string
		deleted       string
	}{
		{"shared start", "left; old\nbody", 6, 4, powernap.UTF8, "left; X\nY", "left; "},
		{"shared end", "  old\nbody; right", 2, 4, powernap.UTF8, "X\nY; right", "   right"},
		{"shared ends", "left; old\nbody; right", 6, 4, powernap.UTF8, "left; X\nY; right", "left;  right"},
		{"only whitespace", "  old\nbody\t", 2, 4, powernap.UTF8, "X\nY", ""},
		{"sibling before the range", "A, old\nbody, C", 3, 4, powernap.UTF8, "A, X\nY, C", "A,  C"},
		{"block opener before the range", "class A { old\nbody }", 10, 4, powernap.UTF8, "class A { X\nY }", "class A {  }"},
		{"multibyte UTF-8", "𐐀; 旧;余", 6, 9, powernap.UTF8, "𐐀; X\nY;余", "𐐀; 余"},
		{"multibyte UTF-16", "𐐀; 旧;余", 4, 5, powernap.UTF16, "𐐀; X\nY;余", "𐐀; 余"},
		{"multibyte UTF-32", "𐐀; 旧;余", 3, 4, powernap.UTF32, "𐐀; X\nY;余", "𐐀; 余"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lines := strings.Split(tc.content, "\n")
			rng := protocol.Range{
				Start: protocol.Position{Character: tc.start},
				End:   protocol.Position{Line: uint32(len(lines) - 1), Character: tc.end},
			}
			require.Equal(t, tc.replaced, spliceSymbol(lines, "replace", "X\nY", rng, tc.encoding))
			require.Equal(t, tc.deleted, spliceSymbol(lines, "delete", "ignored", rng, tc.encoding))
		})
	}
}

// NOTE: Siblings that share the symbol's line are separated by punctuation,
// so the text before the range must survive unless it is the symbol's own
// declaration words, which the replacement repeats.
func TestSpliceSymbolKeepsSiblingsAndDropsDeclarationWords(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, content string
		line          uint32
		start, end    uint32
		action        string
		replacement   string
		want          string
	}{
		{"struct field replaced", "struct Point { x: i32, y: i32 }", 0, 23, 29, "replace", "y: f64", "struct Point { x: i32, y: f64 }"},
		{"struct field deleted", "struct Point { x: i32, y: i32 }", 0, 23, 29, "delete", "", "struct Point { x: i32,  }"},
		{"first struct field replaced", "struct Point { x: i32, y: i32 }", 0, 15, 21, "replace", "x: f64", "struct Point { x: f64, y: i32 }"},
		{"enum variant replaced", "enum E { A, B, C }", 0, 12, 13, "replace", "B2", "enum E { A, B2, C }"},
		{"enum variant deleted", "enum E { A, B, C }", 0, 12, 13, "delete", "", "enum E { A,  C }"},
		{"first element deleted", "{ A, B }", 0, 2, 3, "delete", "", "{  B }"},
		{"a deleted field takes its comma", "    x: i32,", 0, 4, 10, "delete", "", ""},
		{"a deleted statement takes its semicolon", "int x = 1;", 0, 0, 9, "delete", "", ""},
		{"a deleted field takes its comma and keeps a comment", "    x: i32, // note", 0, 4, 10, "delete", "", "     // note"},
		{"a field's comma is not doubled", "    x: i32,", 0, 4, 10, "replace", "    x: i64,", "    x: i64,"},
		{"a statement's semicolon is not doubled", "int x = 1;", 0, 0, 9, "replace", "int x = 2;", "int x = 2;"},
		{"a separator before a comment is not doubled", "    x: i32, // note", 0, 4, 10, "replace", "    x: i64,", "    x: i64, // note"},
		{"a separator is kept when the replacement omits it", "    x: i32,", 0, 4, 10, "replace", "    x: i64", "    x: i64,"},
		{"a trailing newline does not hide the separator", "x: i32,", 0, 0, 6, "replace", "x: i64,\n", "x: i64,\n"},
		{"a different separator is kept", "    x: i32,", 0, 4, 10, "replace", "    x: i64;", "    x: i64;,"},
		{"a separator is not doubled before a sibling", "{ x: i32, y: i32 }", 0, 2, 8, "replace", "x: i64,", "{ x: i64, y: i32 }"},
		{"a repeated keyword is not doubled", "\ttype old; z", 0, 6, 9, "replace", "\ttype New", "\ttype New; z"},
		{"indentation comes from the replacement", "\ttype old; z", 0, 6, 9, "replace", "type New", "type New; z"},
		{"indented symbol with a trailing comment", "    fn a() {} // note", 0, 4, 13, "replace", "    fn a() { 1 }", "    fn a() { 1 } // note"},
		{"unindented replacement with a trailing comment", "    fn a() {} // note", 0, 4, 13, "replace", "fn a() { 1 }", "fn a() { 1 } // note"},
		{"indented symbol alone on its line", "    fn a() {}", 0, 4, 13, "replace", "    fn a() { 1 }", "    fn a() { 1 }"},
		{"unindented replacement alone on its line", "    fn a() {}", 0, 4, 13, "replace", "fn a() { 1 }", "fn a() { 1 }"},
		{"declaration words go with the symbol", "const old = 1", 0, 6, 9, "replace", "X", "X = 1"},
		{"modifiers go with the symbol", "pub async old", 0, 10, 13, "replace", "fn new", "fn new"},
		{"repeated modifiers are not doubled", "pub async old", 0, 10, 13, "replace", "pub async fn new", "pub async fn new"},
		{"keyword dropped with a deleted symbol", "a\n\ttype old\nb", 1, 6, 9, "delete", "", "a\nb"},
		{"modifiers dropped with a deleted symbol", "x; pub async old; y", 0, 13, 16, "delete", "", "x;  y"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rng := protocol.Range{
				Start: protocol.Position{Line: tc.line, Character: tc.start},
				End:   protocol.Position{Line: tc.line, Character: tc.end},
			}
			require.Equal(t, tc.want, spliceSymbol(strings.Split(tc.content, "\n"), tc.action, tc.replacement, rng, powernap.UTF8))
		})
	}
}

// NOTE: gopls starts the range of an ungrouped type, const or var spec after
// its keyword, so a replacement that repeats the keyword must not double it.
func TestSpliceSymbolKeepsGoDeclarationKeywordsOnce(t *testing.T) {
	t.Parallel()

	lines := []string{"package p", "", "type Foo struct{}", "", "const X = 1", "var y = 2"}
	cases := []struct {
		name       string
		start, end protocol.Position
		replaced   string
		deleted    string
	}{
		{
			"type",
			protocol.Position{Line: 2, Character: 5},
			protocol.Position{Line: 2, Character: 17},
			"package p\n\ntype Foo struct{ A int }\n\nconst X = 1\nvar y = 2",
			"package p\n\n\nconst X = 1\nvar y = 2",
		},
		{
			"const",
			protocol.Position{Line: 4, Character: 6},
			protocol.Position{Line: 4, Character: 11},
			"package p\n\ntype Foo struct{}\n\nconst X = 1\nvar y = 2",
			"package p\n\ntype Foo struct{}\n\nvar y = 2",
		},
		{
			"var",
			protocol.Position{Line: 5, Character: 4},
			protocol.Position{Line: 5, Character: 9},
			"package p\n\ntype Foo struct{}\n\nconst X = 1\nvar y = 2",
			"package p\n\ntype Foo struct{}\n\nconst X = 1",
		},
	}
	replacements := map[string]string{
		"type":  "type Foo struct{ A int }",
		"const": "const X = 1",
		"var":   "var y = 2",
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rng := protocol.Range{Start: tc.start, End: tc.end}
			require.Equal(t, tc.replaced, spliceSymbol(lines, "replace", replacements[tc.name], rng, powernap.UTF8))
			require.Equal(t, tc.deleted, spliceSymbol(lines, "delete", "ignored", rng, powernap.UTF8))
		})
	}
}

// NOTE: A replacement may start with a doc comment or a blank line. The
// declaration words before a range that starts after them belong to the
// symbol, so they must not end up glued onto the front of the replacement.
func TestSpliceSymbolReplacementMayStartWithACommentOrBlankLine(t *testing.T) {
	t.Parallel()

	lines := []string{"package p", "", "type Foo struct{}", ""}
	rng := protocol.Range{
		Start: protocol.Position{Line: 2, Character: 5},
		End:   protocol.Position{Line: 2, Character: 17},
	}
	for name, replacement := range map[string]string{
		"doc comment": "// Foo is a type.\ntype Foo struct{ A int }",
		"blank line":  "\ntype Foo struct{ A int }",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := "package p\n\n" + replacement + "\n"
			require.Equal(t, want, spliceSymbol(lines, "replace", replacement, rng, powernap.UTF8))
		})
	}
}

// NOTE: Servers such as python-lsp-server end a symbol after its trailing
// newline, which is column 0 of the next line. That line is not part of the
// symbol and must survive on its own line.
func TestReplaceSymbolPlanTreatsAnEndAtColumnZeroAsThePreviousLinesEnd(t *testing.T) {
	t.Parallel()

	const python = "def f():\n    return 1\nx = 2\n"
	cases := []struct {
		name, content, action, replacement string
		end                                protocol.Position
		want                               string
	}{
		{"replace", python, "replace", "def f(): pass", protocol.Position{Line: 2}, "def f(): pass\nx = 2\n"},
		{"delete", python, "delete", "", protocol.Position{Line: 2}, "x = 2\n"},
		{"add after", python, "add_after", "# after", protocol.Position{Line: 2}, "def f():\n    return 1\n# after\nx = 2\n"},
		{"replace at the end of a file without a newline", "def f():\n    return 1", "replace", "def f(): pass", protocol.Position{Line: 2}, "def f(): pass"},
		{"replace with an end on the last line", python, "replace", "def f(): pass", protocol.Position{Line: 1, Character: 12}, "def f(): pass\nx = 2\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "a.py")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o644))
			tool := NewReplaceSymbolTool(nil, nil, nil, nil).(*replaceSymbolTool)
			params := ReplaceSymbolParams{FilePath: path, Symbol: "f", Replacement: tc.replacement}
			rng := protocol.Range{End: tc.end}

			plan := tool.planRange(t.Context(), params, tc.action, rng, powernap.UTF16)

			require.Nil(t, plan.Response, "plan failed: %v", plan.Response)
			preview, ok := plan.Preview.Params.(ReplaceSymbolPermissionsParams)
			require.True(t, ok)
			require.Equal(t, tc.want, preview.NewContent)
		})
	}
}

// TestReplaceSymbolPlanRejectsBadInput pins that input problems are
// settled during planning, so the user is never asked to approve a call
// that cannot run.
func TestReplaceSymbolPlanRejectsBadInput(t *testing.T) {
	t.Parallel()

	tool := NewReplaceSymbolTool(nil, nil, nil, nil).(*replaceSymbolTool)

	cases := map[string]ReplaceSymbolParams{
		"no symbol":            {FilePath: "a.go"},
		"no file":              {Symbol: "Foo"},
		"unknown action":       {Symbol: "Foo", FilePath: "a.go", Action: "rewrite"},
		"replace needs a body": {Symbol: "Foo", FilePath: "a.go", Action: "replace"},
	}

	for name, params := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan := tool.plan(context.Background(), params)
			require.NotNil(t, plan.Response, "bad input is settled, not prompted")
			require.True(t, plan.Response.Response().IsError)
			require.Nil(t, plan.Apply)
		})
	}
}

// TestReplaceSymbolPlans pins that the tool reaches the gate as a
// planner, which is how its diff gets into the dialog.
func TestReplaceSymbolPlans(t *testing.T) {
	t.Parallel()

	require.Implements(t, (*Planner)(nil), NewReplaceSymbolTool(nil, nil, nil, nil))
}

// TestReplaceSymbolToolRun_PropagatesPlanResponse pins that run()
// returns whatever plan() settled on directly, without invoking
// Apply.
func TestReplaceSymbolToolRun_PropagatesPlanResponse(t *testing.T) {
	t.Parallel()

	tool := NewReplaceSymbolTool(nil, nil, nil, nil).(*replaceSymbolTool)

	resp := tool.run(t.Context(), ReplaceSymbolParams{FilePath: "a.go"}, fantasy.ToolCall{}).Response()
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "symbol is required")
}

// TestReplaceSymbolToolPlanCapitalized pins that the exported Plan
// method decodes the call's JSON input before delegating to plan(),
// and reports malformed input instead of panicking on it.
func TestReplaceSymbolToolPlanCapitalized(t *testing.T) {
	t.Parallel()

	tool := NewReplaceSymbolTool(nil, nil, nil, nil).(*replaceSymbolTool)

	t.Run("decodes valid input", func(t *testing.T) {
		t.Parallel()
		input, err := json.Marshal(ReplaceSymbolParams{Symbol: "Foo"})
		require.NoError(t, err)

		plan, err := tool.Plan(t.Context(), fantasy.ToolCall{Input: string(input)})
		require.NoError(t, err)
		require.NotNil(t, plan.Response)
		require.True(t, plan.Response.Response().IsError)
		require.Contains(t, plan.Response.Response().Content, "file_path is required")
	})

	t.Run("rejects malformed input", func(t *testing.T) {
		t.Parallel()
		plan, err := tool.Plan(t.Context(), fantasy.ToolCall{Input: `{not valid json`})
		require.NoError(t, err)
		require.NotNil(t, plan.Response)
		require.True(t, plan.Response.Response().IsError)
	})
}

// TestFindSymbolByName pins the recursive search through a document
// symbol tree: a top-level match is returned directly, a nested match
// is found by descending into children, and a name present nowhere in
// the tree reports nil rather than panicking.
func TestFindSymbolByName(t *testing.T) {
	t.Parallel()

	tree := []protocol.DocumentSymbolResult{
		&protocol.DocumentSymbol{
			Name: "Outer",
			Children: []protocol.DocumentSymbol{
				{Name: "Inner", Range: protocol.Range{Start: protocol.Position{Line: 3}}},
			},
		},
		&protocol.SymbolInformation{Name: "TopLevel"},
	}

	t.Run("finds a top-level match", func(t *testing.T) {
		t.Parallel()
		got := findSymbolByName(tree, "TopLevel")
		require.NotNil(t, got)
		require.Equal(t, "TopLevel", got.GetName())
	})

	t.Run("descends into children", func(t *testing.T) {
		t.Parallel()
		got := findSymbolByName(tree, "Inner")
		require.NotNil(t, got)
		require.Equal(t, "Inner", got.GetName())
		require.Equal(t, uint32(3), got.GetRange().Start.Line)
	})

	t.Run("missing name returns nil", func(t *testing.T) {
		t.Parallel()
		require.Nil(t, findSymbolByName(tree, "NoSuchSymbol"))
	})
}

func TestReplaceSymbolCommittedResultSurvivesCancel(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "a.go")
	require.NoError(t, os.WriteFile(path, []byte("func Foo() {}\n"), 0o644))

	tool := NewReplaceSymbolTool(nil, newHistoryService(t, "", false), newFileTracker(t, time.Now()), nil).(*replaceSymbolTool)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "session")
	plan := tool.planRange(ctx, ReplaceSymbolParams{
		FilePath:    path,
		Symbol:      "Foo",
		Replacement: "func Foo() { println(1) }",
	}, "replace", protocol.Range{End: protocol.Position{Line: 0, Character: 13}}, powernap.UTF16)
	require.Nil(t, plan.Response)

	res := plan.Apply(ctx)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	resp, err := res.Deliver(canceled)
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.NotEmpty(t, resp.Metadata)
}
