package skills

import (
	"context"
	"encoding/xml"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		content     string
		wantName    string
		wantDesc    string
		wantLicense string
		wantCompat  string
		wantMeta    map[string]string
		wantTools   string
		wantInstr   string
		wantErr     bool
	}{
		{
			name: "full skill",
			content: `---
name: pdf-processing
description: Extracts text and tables from PDF files, fills PDF forms, and merges multiple PDFs.
license: Apache-2.0
compatibility: Requires python 3.8+, pdfplumber, pdfrw libraries
metadata:
  author: example-org
  version: "1.0"
---

# PDF Processing

## When to use this skill
Use this skill when the user needs to work with PDF files.
`,
			wantName:    "pdf-processing",
			wantDesc:    "Extracts text and tables from PDF files, fills PDF forms, and merges multiple PDFs.",
			wantLicense: "Apache-2.0",
			wantCompat:  "Requires python 3.8+, pdfplumber, pdfrw libraries",
			wantMeta:    map[string]string{"author": "example-org", "version": "1.0"},
			wantInstr:   "# PDF Processing\n\n## When to use this skill\nUse this skill when the user needs to work with PDF files.",
		},
		{
			name: "minimal skill",
			content: `---
name: my-skill
description: A simple skill for testing.
---

# My Skill

Instructions here.
`,
			wantName:  "my-skill",
			wantDesc:  "A simple skill for testing.",
			wantInstr: "# My Skill\n\nInstructions here.",
		},
		{
			name: "frontmatter with utf8 bom",
			content: "\uFEFF---\n" +
				"name: bom-skill\n" +
				"description: Skill with bom.\n" +
				"---\n\n" +
				"# BOM Skill\n",
			wantName:  "bom-skill",
			wantDesc:  "Skill with bom.",
			wantInstr: "# BOM Skill",
		},
		{
			name: "frontmatter with leading blank lines",
			content: "\n\n---\n" +
				"name: blank-prefix\n" +
				"description: Skill with leading blank lines.\n" +
				"---\n\n" +
				"# Blank Prefix\n",
			wantName:  "blank-prefix",
			wantDesc:  "Skill with leading blank lines.",
			wantInstr: "# Blank Prefix",
		},
		{
			name: "frontmatter delimiter with trailing spaces",
			content: "---   \n" +
				"name: spaced-delimiter\n" +
				"description: Delimiter has spaces.\n" +
				"---   \n\n" +
				"# Spaced Delimiter\n",
			wantName:  "spaced-delimiter",
			wantDesc:  "Delimiter has spaces.",
			wantInstr: "# Spaced Delimiter",
		},
		{
			name:    "no frontmatter",
			content: "# Just Markdown\n\nNo frontmatter here.",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Write content to temp file.
			dir := t.TempDir()
			path := filepath.Join(dir, "SKILL.md")
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o644))

			skill, err := Parse(path)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			require.Equal(t, tt.wantName, skill.Name)
			require.Equal(t, tt.wantDesc, skill.Description)
			require.Equal(t, tt.wantLicense, skill.License)
			require.Equal(t, tt.wantCompat, skill.Compatibility)

			if tt.wantMeta != nil {
				require.Equal(t, tt.wantMeta, skill.Metadata)
			}

			require.Equal(t, tt.wantInstr, skill.Instructions)
		})
	}
}

func TestSkillValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		skill   Skill
		wantErr bool
		errMsg  string
	}{
		{
			name: "valid skill",
			skill: Skill{
				Name:        "pdf-processing",
				Description: "Processes PDF files.",
				Path:        "/skills/pdf-processing",
			},
		},
		{
			name:    "missing name",
			skill:   Skill{Description: "Some description."},
			wantErr: true,
			errMsg:  "name is required",
		},
		{
			name:    "missing description",
			skill:   Skill{Name: "my-skill", Path: "/skills/my-skill"},
			wantErr: true,
			errMsg:  "description is required",
		},
		{
			name:    "name too long",
			skill:   Skill{Name: strings.Repeat("a", 65), Description: "Some description."},
			wantErr: true,
			errMsg:  "exceeds",
		},
		{
			name:    "valid name - mixed case",
			skill:   Skill{Name: "MySkill", Description: "Some description.", Path: "/skills/MySkill"},
			wantErr: false,
		},
		{
			name:    "invalid name - starts with hyphen",
			skill:   Skill{Name: "-my-skill", Description: "Some description."},
			wantErr: true,
			errMsg:  "alphanumeric with hyphens",
		},
		{
			name:    "name doesn't match directory",
			skill:   Skill{Name: "my-skill", Description: "Some description.", Path: "/skills/other-skill"},
			wantErr: true,
			errMsg:  "must match directory",
		},
		{
			name:    "description too long",
			skill:   Skill{Name: "my-skill", Description: strings.Repeat("a", 10241), Path: "/skills/my-skill"},
			wantErr: true,
			errMsg:  "description exceeds",
		},
		{
			// "中" is 3 bytes in UTF-8, so 3414 runes is 10242 bytes: over the
			// limit in bytes but under it in runes. The limit is rune-based.
			name:    "multi-byte description under rune limit but over byte limit",
			skill:   Skill{Name: "my-skill", Description: strings.Repeat("中", 3414), Path: "/skills/my-skill"},
			wantErr: false,
		},
		{
			name:    "multi-byte description over rune limit",
			skill:   Skill{Name: "my-skill", Description: strings.Repeat("中", 10241), Path: "/skills/my-skill"},
			wantErr: true,
			errMsg:  "description exceeds",
		},
		{
			name:    "compatibility too long",
			skill:   Skill{Name: "my-skill", Description: "desc", Compatibility: strings.Repeat("a", 501), Path: "/skills/my-skill"},
			wantErr: true,
			errMsg:  "compatibility exceeds",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.skill.Validate()
			if tt.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.errMsg)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestDiscover(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()

	// Create valid skill 1.
	skill1Dir := filepath.Join(tmpDir, "skill-one")
	require.NoError(t, os.MkdirAll(skill1Dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte(`---
name: skill-one
description: First test skill.
---
# Skill One
`), 0o644))

	// Create valid skill 2 in nested directory.
	skill2Dir := filepath.Join(tmpDir, "nested", "skill-two")
	require.NoError(t, os.MkdirAll(skill2Dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte(`---
name: skill-two
description: Second test skill.
---
# Skill Two
`), 0o644))

	// Create invalid skill (won't be included).
	invalidDir := filepath.Join(tmpDir, "invalid-dir")
	require.NoError(t, os.MkdirAll(invalidDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(invalidDir, "SKILL.md"), []byte(`---
name: wrong-name
description: Name doesn't match directory.
---
`), 0o644))

	skills, states := DiscoverWithStates([]string{tmpDir})

	var normalCount int
	var errorCount int
	var hasInvalidDir bool
	for _, state := range states {
		if state.State == StateNormal {
			normalCount++
		}
		if state.State == StateError {
			errorCount++
			if strings.Contains(state.Path, "invalid-dir") {
				hasInvalidDir = true
			}
		}
	}
	require.Equal(t, 2, normalCount)
	require.Equal(t, 1, errorCount)
	require.True(t, hasInvalidDir)
	require.Len(t, skills, 2)
	require.Equal(t, []string{"skill-two", "skill-one"}, []string{skills[0].Name, skills[1].Name})

	names := make(map[string]bool)
	for _, s := range skills {
		names[s.Name] = true
	}
	require.True(t, names["skill-one"])
	require.True(t, names["skill-two"])
}

func TestDiscoverEmptyDir(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()

	skills, states := DiscoverWithStates([]string{tmpDir})
	require.Empty(t, states)
	require.Empty(t, skills)
}

func TestDiscoverMissingPath(t *testing.T) {
	t.Parallel()

	skills, states := DiscoverWithStates([]string{filepath.Join(t.TempDir(), "missing")})
	require.Empty(t, states)
	require.Empty(t, skills)
}

func TestToPromptXML(t *testing.T) {
	t.Parallel()

	skills := []*Skill{
		{Name: "pdf-processing", Description: "Extracts text from PDFs.", SkillFilePath: "/skills/pdf-processing/SKILL.md"},
		{Name: "data-analysis", Description: "Analyzes datasets & charts.", SkillFilePath: "/skills/data-analysis/SKILL.md"},
	}

	xml := ToPromptXML(skills)

	require.Contains(t, xml, "<available_skills>")
	require.Contains(t, xml, "<name>pdf-processing</name>")
	require.Contains(t, xml, "<description>Extracts text from PDFs.</description>")
	require.Contains(t, xml, "&amp;") // XML escaping
}

func TestToPromptXMLDisableModelInvocation(t *testing.T) {
	t.Parallel()

	skills := []*Skill{
		{Name: "visible-skill", Description: "This one appears.", SkillFilePath: "/skills/visible/SKILL.md"},
		{Name: "hidden-skill", Description: "This one is hidden.", SkillFilePath: "/skills/hidden/SKILL.md", DisableModelInvocation: true},
	}

	xml := ToPromptXML(skills)

	require.Contains(t, xml, "<name>visible-skill</name>")
	require.NotContains(t, xml, "<name>hidden-skill</name>")
}

func TestToPromptXMLEmpty(t *testing.T) {
	t.Parallel()
	require.Empty(t, ToPromptXML(nil))
	require.Empty(t, ToPromptXML([]*Skill{}))
}

func TestEscape(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "escape xml special chars",
			in:   `<tag attr="x&y">'z'</tag>`,
			want: `&lt;tag attr=&quot;x&amp;y&quot;&gt;&apos;z&apos;&lt;/tag&gt;`,
		},
		{
			name: "plain text unchanged",
			in:   "hello world",
			want: "hello world",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, escape(tt.in))
		})
	}
}

func TestToPromptXMLBuiltinType(t *testing.T) {
	t.Parallel()

	skills := []*Skill{
		{Name: "builtin-skill", Description: "A builtin.", SkillFilePath: "angela://skills/builtin-skill/SKILL.md", Builtin: true},
		{Name: "user-skill", Description: "A user skill.", SkillFilePath: "/home/user/.config/angela/skills/user-skill/SKILL.md"},
	}
	xml := ToPromptXML(skills)
	require.Contains(t, xml, "<type>builtin</type>")
	require.Equal(t, 1, strings.Count(xml, "<type>builtin</type>"))
}

func TestParseContent(t *testing.T) {
	t.Parallel()

	content := []byte(`---
name: my-skill
description: A test skill.
---

# My Skill

Instructions here.
`)
	skill, err := ParseContent(content)
	require.NoError(t, err)
	require.Equal(t, "my-skill", skill.Name)
	require.Equal(t, "A test skill.", skill.Description)
	require.Equal(t, "# My Skill\n\nInstructions here.", skill.Instructions)
	require.Empty(t, skill.Path)
	require.Empty(t, skill.SkillFilePath)
}

func TestParseContent_NoFrontmatter(t *testing.T) {
	t.Parallel()

	_, err := ParseContent([]byte("# Just Markdown"))
	require.Error(t, err)
}

func TestDiscoverBuiltin(t *testing.T) {
	t.Parallel()

	discovered := DiscoverBuiltin()
	require.NotEmpty(t, discovered)

	var found bool
	for _, s := range discovered {
		if s.Name == "angela-config" {
			found = true
			require.True(t, strings.HasPrefix(s.SkillFilePath, BuiltinPrefix))
			require.True(t, strings.HasPrefix(s.Path, BuiltinPrefix))
			require.Equal(t, "angela://skills/angela-config/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-config", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, found, "angela-config builtin skill not found")

	var foundJQ bool
	for _, s := range discovered {
		if s.Name == "jq" {
			foundJQ = true
			require.Equal(t, "angela://skills/jq/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/jq", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundJQ, "jq builtin skill not found")

	var foundHooks bool
	for _, s := range discovered {
		if s.Name == "angela-hooks" {
			foundHooks = true
			require.Equal(t, "angela://skills/angela-hooks/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-hooks", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundHooks, "angela-hooks builtin skill not found")

	var foundSetup bool
	for _, s := range discovered {
		if s.Name == "angela-setup" {
			foundSetup = true
			require.Equal(t, "angela://skills/angela-setup/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-setup", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundSetup, "angela-setup builtin skill not found")

	var foundMigrate bool
	for _, s := range discovered {
		if s.Name == "angela-migrate" {
			foundMigrate = true
			require.Equal(t, "angela://skills/angela-migrate/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-migrate", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundMigrate, "angela-migrate builtin skill not found")

	var foundAgents bool
	for _, s := range discovered {
		if s.Name == "angela-agents" {
			foundAgents = true
			require.Equal(t, "angela://skills/angela-agents/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-agents", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundAgents, "angela-agents builtin skill not found")

	var foundLSP bool
	for _, s := range discovered {
		if s.Name == "angela-lsp" {
			foundLSP = true
			require.Equal(t, "angela://skills/angela-lsp/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-lsp", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundLSP, "angela-lsp builtin skill not found")

	var foundMCP bool
	for _, s := range discovered {
		if s.Name == "angela-mcp" {
			foundMCP = true
			require.Equal(t, "angela://skills/angela-mcp/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-mcp", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundMCP, "angela-mcp builtin skill not found")

	var foundPermissions bool
	for _, s := range discovered {
		if s.Name == "angela-permissions" {
			foundPermissions = true
			require.Equal(t, "angela://skills/angela-permissions/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-permissions", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundPermissions, "angela-permissions builtin skill not found")

	var foundSandbox bool
	for _, s := range discovered {
		if s.Name == "angela-sandbox" {
			foundSandbox = true
			require.Equal(t, "angela://skills/angela-sandbox/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-sandbox", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundSandbox, "angela-sandbox builtin skill not found")

	var foundSessions bool
	for _, s := range discovered {
		if s.Name == "angela-sessions" {
			foundSessions = true
			require.Equal(t, "angela://skills/angela-sessions/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-sessions", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundSessions, "angela-sessions builtin skill not found")

	var foundShell bool
	for _, s := range discovered {
		if s.Name == "angela-shell" {
			foundShell = true
			require.Equal(t, "angela://skills/angela-shell/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-shell", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundShell, "angela-shell builtin skill not found")

	var foundSkills bool
	for _, s := range discovered {
		if s.Name == "angela-skills" {
			foundSkills = true
			require.Equal(t, "angela://skills/angela-skills/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/angela-skills", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
		}
	}
	require.True(t, foundSkills, "angela-skills builtin skill not found")

	var foundWriteTests bool
	for _, s := range discovered {
		if s.Name == "builtin-write-unit-tests" {
			foundWriteTests = true
			require.Equal(t, "angela://skills/builtin-write-unit-tests/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/builtin-write-unit-tests", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
			require.True(t, s.UserInvocable, "write-unit-tests must stay reachable as a /command")
			require.True(t, s.DisableModelInvocation, "the model must not load write-unit-tests on its own")
		}
	}
	require.True(t, foundWriteTests, "builtin-write-unit-tests builtin skill not found")

	var foundWalkthrough bool
	for _, s := range discovered {
		if s.Name == "builtin-code-walkthrough" {
			foundWalkthrough = true
			require.Equal(t, "angela://skills/builtin-code-walkthrough/SKILL.md", s.SkillFilePath)
			require.Equal(t, "angela://skills/builtin-code-walkthrough", s.Path)
			require.NotEmpty(t, s.Description)
			require.NotEmpty(t, s.Instructions)
			require.True(t, s.Builtin)
			require.True(t, s.UserInvocable, "the walkthrough must stay reachable as a /command")
			require.True(t, s.DisableModelInvocation, "the model must not load the walkthrough on its own")
		}
	}
	require.True(t, foundWalkthrough, "builtin-code-walkthrough builtin skill not found")

	// angela-config's field reference lives alongside its SKILL.md as
	// separate files the agent loads on demand (see angela-config's
	// "Reference index"). DiscoverBuiltinWithStates's fs.WalkDir only
	// treats files named SkillFileName as skills, so these must be
	// embedded and readable without being discovered as skills of their
	// own — confirmed below by re-checking the "angela-config" count.
	referenceTopics := []string{
		"discovery", "providers", "slots", "agents",
		"mcp", "lsp", "hooks", "permissions", "options",
	}
	for _, topic := range referenceTopics {
		path := "builtin/angela-config/reference/" + topic + ".md"
		info, err := fs.Stat(BuiltinFS(), path)
		require.NoError(t, err, "reference file %s not embedded", path)
		require.False(t, info.IsDir())
	}

	var angelaConfigCount int
	for _, s := range discovered {
		if s.Name == "angela-config" {
			angelaConfigCount++
		}
	}
	require.Equal(t, 1, angelaConfigCount, "reference/*.md files must not be discovered as their own skills")
}

func TestWalkthroughSkill(t *testing.T) {
	t.Parallel()

	_, err := fs.Stat(BuiltinFS(), "builtin/builtin-code-walkthrough/template.html")
	require.Error(t, err, "the walkthrough is markdown with SVG images, not an HTML page")

	data, err := fs.ReadFile(BuiltinFS(), "builtin/builtin-code-walkthrough/SKILL.md")
	require.NoError(t, err)
	// NOTE: A Windows checkout may rewrite the embedded file with CRLF endings.
	skill := strings.ReplaceAll(string(data), "\r\n", "\n")

	require.Contains(t, skill, "reverse of co-design", "the walkthrough must be framed as co-design run backward")
	for _, section := range []string{"Background", "Design", "Trade-offs", "Risks and preconditions", "Follow-up work"} {
		require.Contains(t, skill, section, "the outline must keep co-design's section %q", section)
	}
	require.NotContains(t, skill, "<!DOCTYPE", "the skill must not carry an HTML page")

	block := regexp.MustCompile("(?s)```svg\n(.*?)```").FindStringSubmatch(skill)
	require.Len(t, block, 2, "SKILL.md must carry the SVG skeleton the agent starts every image from")
	svg := block[1]

	// NOTE: The xmlns attribute is the one URL an SVG needs; it is never fetched.
	checked := strings.ReplaceAll(svg, `xmlns="http://www.w3.org/2000/svg"`, "")
	for _, banned := range []string{"<script", "<foreignObject", "<image", "http://", "https://"} {
		require.NotContains(t, checked, banned, "the SVG skeleton must stay self-contained")
	}

	// NOTE: The skeleton holds «» placeholders, which are valid XML text.
	dec := xml.NewDecoder(strings.NewReader(svg))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			break
		}
		require.NoError(t, err, "the SVG skeleton must be well-formed XML")
	}
}

func TestDeduplicate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    []*Skill
		wantLen  int
		wantName string
		wantPath string
	}{
		{
			name:    "no duplicates",
			input:   []*Skill{{Name: "a", Path: "/a"}, {Name: "b", Path: "/b"}},
			wantLen: 2,
		},
		{
			name:     "user overrides builtin",
			input:    []*Skill{{Name: "angela-config", Path: "angela://skills/angela-config"}, {Name: "angela-config", Path: "/user/angela-config"}},
			wantLen:  1,
			wantName: "angela-config",
			wantPath: "/user/angela-config",
		},
		{
			name:    "empty",
			input:   nil,
			wantLen: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := Deduplicate(tt.input)
			require.Len(t, result, tt.wantLen)
			if tt.wantName != "" {
				require.Equal(t, tt.wantName, result[0].Name)
				require.Equal(t, tt.wantPath, result[0].Path)
			}
		})
	}
}

func TestFilter(t *testing.T) {
	t.Parallel()

	all := []*Skill{
		{Name: "a"},
		{Name: "b"},
		{Name: "c"},
	}

	tests := []struct {
		name     string
		disabled []string
		wantLen  int
	}{
		{"no filter", nil, 3},
		{"filter one", []string{"b"}, 2},
		{"filter all", []string{"a", "b", "c"}, 0},
		{"filter nonexistent", []string{"d"}, 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := Filter(all, tt.disabled)
			require.Len(t, result, tt.wantLen)
		})
	}
}

func TestDiscover_Wrapper(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	skillDir := filepath.Join(tmpDir, "wrap-skill")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(skillDir, SkillFileName),
		[]byte("---\nname: wrap-skill\ndescription: Wrapper test.\n---\nBody.\n"),
		0o644,
	))

	discovered := Discover([]string{tmpDir})
	require.Len(t, discovered, 1)
	require.Equal(t, "wrap-skill", discovered[0].Name)
}

func TestSkill_FormatInvocation(t *testing.T) {
	t.Parallel()

	s := &Skill{
		Name:          "my-skill",
		Description:   "A & <skill>",
		SkillFilePath: "/skills/my-skill/SKILL.md",
		Instructions:  "Do the thing.",
	}
	out := s.FormatInvocation()
	require.Contains(t, out, "<loaded_skill>")
	require.Contains(t, out, "<name>my-skill</name>")
	require.Contains(t, out, "&amp;")
	require.Contains(t, out, "<location>/skills/my-skill/SKILL.md</location>")
	require.Contains(t, out, "<instructions>\nDo the thing.\n  </instructions>")
	require.Contains(t, out, "</loaded_skill>")
}

func TestSubscribeEvents_Workspace(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, nil, nil)
	t.Cleanup(mgr.Shutdown)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ch := mgr.SubscribeEvents(ctx)
	want := []*SkillState{{Name: "local", State: StateNormal}}
	go mgr.PublishStates(want)

	select {
	case ev := <-ch:
		require.Equal(t, "local", ev.Payload.States[0].Name)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for workspace event")
	}
}
