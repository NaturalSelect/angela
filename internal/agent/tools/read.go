package tools

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/filepathext"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

//go:embed read.md.tpl
var readDescriptionTmpl []byte

var readDescriptionTpl = template.Must(
	template.New("readDescription").
		Parse(string(readDescriptionTmpl)),
)

type readDescriptionData struct {
	DefaultReadLimit int
	MaxReadSizeKB    int
}

func readDescription() string {
	return renderTemplate(readDescriptionTpl, readDescriptionData{
		DefaultReadLimit: DefaultReadLimit,
		MaxReadSizeKB:    MaxReadSize / 1024,
	})
}

type ReadParams struct {
	FilePath string `json:"file_path" description:"The path to the file to read"`
	Offset   int    `json:"offset,omitempty" description:"The line number to start reading from (0-based)"`
	Limit    int    `json:"limit,omitempty" description:"The number of lines to read (defaults to 200)"`
}

type ReadPermissionsParams struct {
	FilePath string `json:"file_path"`
	Offset   int    `json:"offset"`
	Limit    int    `json:"limit"`
}

type ReadResourceType string

const (
	ReadResourceUnset ReadResourceType = ""
	ReadResourceSkill ReadResourceType = "skill"
)

type ReadResponseMetadata struct {
	FilePath            string           `json:"file_path"`
	Content             string           `json:"content"`
	ResourceType        ReadResourceType `json:"resource_type,omitempty"`
	ResourceName        string           `json:"resource_name,omitempty"`
	ResourceDescription string           `json:"resource_description,omitempty"`
}

const (
	MaxReadSize      = 200 * 1024 // 200KB
	DefaultReadLimit = 200
	skillReadLimit   = 1_000_000
	MaxLineLength    = 2000
)

type contentTooLargeError struct {
	Size int
	Max  int
}

func (e contentTooLargeError) Error() string {
	return fmt.Sprintf("content section is too large (%d bytes). Maximum size is %d bytes", e.Size, e.Max)
}

func NewReadTool(
	lspManager *lsp.Manager,
	filetracker filetracker.Service,
	skillTracker *skills.Tracker,
	workingDir string,
	cfg config.ToolRead,
	skillsPaths ...string,
) fantasy.AgentTool {
	var builtins builtinReader
	maxImageSize := int64(cfg.GetMaxImageSize())
	newRead := NewParallelTool[ReadParams]
	if lspManager != nil {
		// NOTE: Starting servers and opening documents change shared LSP state.
		newRead = NewTool[ReadParams]
	}
	return newRead(
		toolnames.Read,
		readDescription(),
		func(ctx context.Context, params ReadParams, call fantasy.ToolCall) Result {
			if params.FilePath == "" {
				return Fail("file_path is required")
			}

			resident := residentSkillRead(ctx, params, skillTracker)
			if strings.HasPrefix(params.FilePath, skills.BuiltinPrefix) {
				return builtins.read(params, skillTracker, resident)
			}

			// Handle relative paths
			filePath := filepathext.SmartJoin(workingDir, params.FilePath)

			absFilePath, err := filepath.Abs(filePath)
			if err != nil {
				return FailErr("error resolving file path", err)
			}
			isSkillFile := isInSkillsPath(absFilePath, skillsPaths)

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return Fail("session ID is required for accessing files outside working directory")
			}

			// Check if file exists
			fileInfo, err := os.Stat(filePath)
			if err != nil {
				if os.IsNotExist(err) {
					// Try to offer suggestions for similarly named files
					dir := filepath.Dir(filePath)
					base := filepath.Base(filePath)

					dirEntries, dirErr := os.ReadDir(dir)
					if dirErr == nil {
						var suggestions []string
						for _, entry := range dirEntries {
							if strings.Contains(strings.ToLower(entry.Name()), strings.ToLower(base)) ||
								strings.Contains(strings.ToLower(base), strings.ToLower(entry.Name())) {
								suggestions = append(suggestions, filepath.Join(dir, entry.Name()))
								if len(suggestions) >= 3 {
									break
								}
							}
						}

						if len(suggestions) > 0 {
							return Failf("File not found: %s\n\nDid you mean one of these?\n%s",
								filePath, strings.Join(suggestions, "\n"))
						}
					}

					return Failf("File not found: %s", filePath)
				}
				return FailErr("error accessing file", err)
			}

			// Check if it's a directory
			if fileInfo.IsDir() {
				return Failf("Path is a directory, not a file: %s", filePath)
			}

			// Set default limit if not provided (no limit for SKILL.md files)
			if params.Limit <= 0 {
				if isSkillFile {
					params.Limit = skillReadLimit
				} else {
					params.Limit = DefaultReadLimit
				}
			}

			isSupportedImage, mimeType := getImageMimeType(filePath)
			if isSupportedImage {
				if fileInfo.Size() > maxImageSize {
					return Failf("Image file is too large (%d bytes). Maximum size is %d bytes",
						fileInfo.Size(), maxImageSize)
				}
				if !GetSupportsImagesFromContext(ctx) {
					modelName := GetModelNameFromContext(ctx)
					return Failf("This model (%s) does not support image data.", modelName)
				}

				imageData, readErr := os.ReadFile(filePath)
				if readErr != nil {
					return FailErr("error reading image file", readErr)
				}

				// Some tools save files with a mismatched extension
				// (e.g. pinchtab writes JPEG bytes to a .png file).
				// Providers like Anthropic strictly validate the
				// media type against the base64 magic bytes and 400
				// on mismatch, so prefer the sniffed type whenever
				// it identifies a supported image format.
				mimeType = sniffImageMimeType(imageData, mimeType)

				return Image(imageData, mimeType)
			}

			// Read the file content
			maxContentSize := MaxReadSize
			if isSkillFile {
				maxContentSize = 0
			}
			read, err := readTextFile(filePath, params.Offset, params.Limit, maxContentSize)
			if err != nil {
				var tooLarge contentTooLargeError
				if errors.As(err, &tooLarge) {
					return Failf("Content section is too large (%d bytes). Maximum size is %d bytes",
						tooLarge.Size, tooLarge.Max)
				}
				return FailErr("error reading file", err)
			}
			if !utf8.ValidString(read.content) {
				return Fail("File content is not valid UTF-8")
			}

			openInLSPs(ctx, lspManager, filePath)
			waitForLSPDiagnostics(ctx, lspManager, filePath, 300*time.Millisecond)
			output := "<file>\n"
			output += addLineNumbers(read.content, params.Offset+1)
			output += readNotices(read, params.Offset)
			output += "\n</file>\n"
			output += getDiagnostics(filePath, lspManager)
			filetracker.RecordRead(ctx, sessionID, filePath)

			// Disk skills can change without a reload (including same-size edits).
			// Verify the fresh output before skipping parsing and metadata work.
			if isSkillFile {
				if reused, ok := resident.reuse(output, skillTracker); ok {
					return reused
				}
			}
			meta := ReadResponseMetadata{
				FilePath: filePath,
				Content:  read.content,
			}
			if isSkillFile {
				if skill, err := skills.Parse(filePath); err == nil {
					meta.ResourceType = ReadResourceSkill
					meta.ResourceName = skill.Name
					meta.ResourceDescription = skill.Description
					skillTracker.MarkLoaded(skill.Name)
				}
			}

			return Ok(output).WithMetadata(meta)
		},
	)
}

// readNotices describes what the content alone cannot show: an empty file,
// an offset past the end, lines cut short, or more content waiting. Without
// these the model reads an empty envelope and cannot tell whether the file
// was empty, the offset overran, or the read failed.
func readNotices(read fileRead, offset int) string {
	var notices []string
	switch {
	case read.offsetPastEOF:
		notices = append(notices, fmt.Sprintf(
			"(Offset %d is past the end of this file, which has %d lines)",
			offset, read.totalLines,
		))
	case read.content == "":
		notices = append(notices, "(File exists but its contents are empty)")
	}
	if read.truncatedLines > 0 {
		notices = append(notices, fmt.Sprintf(
			"(%d line(s) longer than %d characters were truncated, each marked with a trailing \"...\")",
			read.truncatedLines, MaxLineLength,
		))
	}
	if read.hasMore {
		notices = append(notices, fmt.Sprintf(
			"(File has more lines. Use 'offset' parameter to read beyond line %d)",
			offset+len(strings.Split(read.content, "\n")),
		))
	}
	if len(notices) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(notices, "\n")
}

// A complete Read starts at line one and contains no truncation notices
// or trailing diagnostics. Keep this check beside the line formatter.
func completeSkillRead(text string) bool {
	return strings.HasPrefix(text, "<file>\n     1|") && strings.HasSuffix(text, "\n</file>\n") && !strings.Contains(text, "\n\n(")
}

func addLineNumbers(content string, startLine int) string {
	if content == "" {
		return ""
	}

	lines := strings.Split(content, "\n")

	var result []string
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")

		lineNum := i + startLine
		numStr := fmt.Sprintf("%d", lineNum)

		if len(numStr) >= 6 {
			result = append(result, fmt.Sprintf("%s|%s", numStr, line))
		} else {
			paddedNum := fmt.Sprintf("%6s", numStr)
			result = append(result, fmt.Sprintf("%s|%s", paddedNum, line))
		}
	}

	return strings.Join(result, "\n")
}

// fileRead carries what a read observed beyond the text itself, so the tool
// can explain why the content looks the way it does. Without these the model
// cannot tell an empty file from a failed read, or a truncated line from a
// line that genuinely ends there.
type fileRead struct {
	content string
	hasMore bool
	// offsetPastEOF reports that the requested offset sits beyond the last
	// line; totalLines then holds the file's actual length.
	offsetPastEOF bool
	totalLines    int
	// truncatedLines counts lines cut short at MaxLineLength.
	truncatedLines int
}

func readTextFile(filePath string, offset, limit, maxContentSize int) (fileRead, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return fileRead{}, err
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	skipped := 0
	for skipped < offset {
		lineText, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				// A final line without a trailing newline still counts.
				if lineText != "" {
					skipped++
				}
				return fileRead{offsetPastEOF: true, totalLines: skipped}, nil
			}
			return fileRead{}, err
		}
		skipped++
	}

	read := fileRead{}
	lines := make([]string, 0, min(limit, DefaultReadLimit))
	contentSize := 0

	for len(lines) < limit {
		lineText, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return fileRead{}, err
		}
		lineText = strings.TrimSuffix(lineText, "\n")
		lineText = strings.TrimSuffix(lineText, "\r")
		if len(lineText) > MaxLineLength {
			// Truncate at a rune boundary to avoid splitting
			// multi-byte characters.
			lineText = strings.ToValidUTF8(lineText[:MaxLineLength], "") + "..."
			read.truncatedLines++
		}
		projectedSize := contentSize + len(lineText)
		if len(lines) > 0 {
			projectedSize++
		}
		if maxContentSize > 0 && projectedSize > maxContentSize {
			return fileRead{}, contentTooLargeError{Size: projectedSize, Max: maxContentSize}
		}
		contentSize = projectedSize
		lines = append(lines, lineText)
		if err == io.EOF {
			break
		}
	}

	// Peek one more line only when we filled the limit.
	if len(lines) == limit {
		lineText, peekErr := reader.ReadString('\n')
		read.hasMore = len(lineText) > 0 || peekErr == nil
	}

	read.content = strings.Join(lines, "\n")
	return read, nil
}

func getImageMimeType(filePath string) (bool, string) {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".jpg", ".jpeg":
		return true, "image/jpeg"
	case ".png":
		return true, "image/png"
	case ".gif":
		return true, "image/gif"
	case ".webp":
		return true, "image/webp"
	default:
		return false, ""
	}
}

// sniffImageMimeType returns the content-sniffed MIME type when it identifies
// a supported image format. Otherwise it returns the provided fallback, which
// is usually the extension-derived type. Providers that validate the image
// media type against the base64 magic bytes (e.g. Anthropic) reject mismatched
// requests with a 400, so trusting the filename alone is unsafe.
func sniffImageMimeType(data []byte, fallback string) string {
	sniffed := http.DetectContentType(data)
	// http.DetectContentType may return the MIME with a ";" parameter
	// (e.g. "image/svg+xml; charset=utf-8") although current image sniffers
	// return bare types; strip defensively.
	if i := strings.IndexByte(sniffed, ';'); i >= 0 {
		sniffed = strings.TrimSpace(sniffed[:i])
	}
	switch sniffed {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return sniffed
	}
	return fallback
}

// isInSkillsPath checks if filePath is within any of the configured skills
// directories. Returns true for files that can be read without permission
// prompts and without size limits.
//
// Note that symlinks are resolved to prevent path traversal attacks via
// symbolic links.
func isInSkillsPath(filePath string, skillsPaths []string) bool {
	if len(skillsPaths) == 0 {
		return false
	}

	absFilePath, err := filepath.Abs(filePath)
	if err != nil {
		return false
	}

	evalFilePath, err := filepath.EvalSymlinks(absFilePath)
	if err != nil {
		return false
	}

	for _, skillsPath := range skillsPaths {
		absSkillsPath, err := filepath.Abs(skillsPath)
		if err != nil {
			continue
		}

		evalSkillsPath, err := filepath.EvalSymlinks(absSkillsPath)
		if err != nil {
			continue
		}

		relPath, err := filepath.Rel(evalSkillsPath, evalFilePath)
		if err == nil && !strings.HasPrefix(relPath, "..") {
			return true
		}
	}

	return false
}

// builtinReader memoizes only immutable, full embedded renderings for this
// Read tool. A hit verifies the current binary's version, not residency.
type builtinReader struct{ rendered sync.Map }

func (b *builtinReader) read(params ReadParams, tracker *skills.Tracker, resident residentRead) Result {
	if resident.path == "" {
		return readBuiltinFile(params, tracker)
	}
	var result Result
	cached, hit := b.rendered.Load(resident.path)
	if !hit {
		result = readBuiltinFile(params, tracker)
		response := result.Response()
		if response.IsError || !completeSkillRead(response.Content) {
			return result
		}
		cached = response.Content
		b.rendered.Store(resident.path, cached)
	}
	if reused, ok := resident.reuse(cached.(string), tracker); ok {
		return reused
	}
	if hit {
		return readBuiltinFile(params, tracker)
	}
	return result
}

// readBuiltinFile reads a file from the embedded builtin skills filesystem.
func readBuiltinFile(params ReadParams, skillTracker *skills.Tracker) Result {
	embeddedPath := "builtin/" + strings.TrimPrefix(params.FilePath, skills.BuiltinPrefix)
	builtinFS := skills.BuiltinFS()

	data, err := fs.ReadFile(builtinFS, embeddedPath)
	if err != nil {
		return Failf("Builtin file not found: %s", params.FilePath)
	}

	content := string(data)
	if !utf8.ValidString(content) {
		return Fail("File content is not valid UTF-8")
	}

	limit := params.Limit
	if limit <= 0 {
		limit = skillReadLimit
	}

	lines := strings.Split(content, "\n")
	offset := min(params.Offset, len(lines))
	lines = lines[offset:]

	hasMore := len(lines) > limit
	if hasMore {
		lines = lines[:limit]
	}

	output := "<file>\n"
	output += addLineNumbers(strings.Join(lines, "\n"), offset+1)
	if hasMore {
		output += fmt.Sprintf("\n\n(File has more lines. Use 'offset' parameter to read beyond line %d)",
			offset+len(lines))
	}
	output += "\n</file>\n"

	meta := ReadResponseMetadata{
		FilePath: params.FilePath,
		Content:  strings.Join(lines, "\n"),
	}
	if skill, err := skills.ParseContent(data); err == nil {
		meta.ResourceType = ReadResourceSkill
		meta.ResourceName = skill.Name
		meta.ResourceDescription = skill.Description
		skillTracker.MarkLoaded(skill.Name)
	}

	return Ok(output).WithMetadata(meta)
}
