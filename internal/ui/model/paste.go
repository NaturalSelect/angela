package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/NaturalSelect/angela/internal/clipboard"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// checkBangModeAfterPaste engages bang mode when pasted text starts with
// optional whitespace followed by "!". It strips the prefix and adjusts
// the cursor, mirroring the keypress bang-mode entry logic.
func (m *UI) checkBangModeAfterPaste() {
	if m.bangMode {
		return
	}
	val := m.textarea.Value()
	trimmed := strings.TrimLeftFunc(val, unicode.IsSpace)
	if !strings.HasPrefix(trimmed, "!") {
		return
	}
	m.bangMode = true
	m.bangWasEmpty = true
	stripped := trimmed[1:]
	m.textarea.SetValue(stripped)
	col := m.textarea.Column()
	m.textarea.SetCursorColumn(max(0, col-(len(val)-len(stripped))))
	m.setEditorPrompt(m.permissionModeCached())
}

// handlePasteMsg handles a paste message.
func (m *UI) handlePasteMsg(msg tea.PasteMsg) tea.Cmd {
	// Normalize \r\n before the textarea sanitizer sees it.
	msg.Content = strings.ReplaceAll(msg.Content, "\r\n", "\n")

	if m.dialog.HasDialogs() {
		return m.handleDialogMsg(msg)
	}

	if m.focus != uiFocusEditor {
		return nil
	}

	// Terminals typically intercept the paste gesture themselves and send
	// the result as this bracketed paste, rather than forwarding the raw
	// PasteImage key chord. An image-only clipboard has no text form, so
	// it arrives here as empty content; fall back to reading the image
	// directly instead of silently doing nothing.
	if m.control.applying == nil && strings.TrimSpace(msg.Content) == "" && m.currentModelSupportsImages() {
		return m.pasteImageFromClipboard
	}

	// NOTE: ParsePastedFiles stats paths, so defer it only for local files.
	if m.control.applying == nil && !m.bangMode {
		text := strings.Trim(strings.TrimSpace(msg.Content), "\x00\"")
		if !strings.HasPrefix(text, "!") && isAttachmentPath(text) {
			return m.queueAttachment(attachmentLoad{paste: msg})
		}
	}
	return m.pasteText(msg)
}

func (m *UI) pasteText(msg tea.PasteMsg) tea.Cmd {
	if hasPasteExceededThreshold(msg) {
		name := fmt.Sprintf("paste_%d.txt", m.pasteIdx())
		return func() tea.Msg {
			content := []byte(msg.Content)
			if int64(len(content)) > common.MaxAttachmentSize {
				return util.ReportWarn("Paste is too big (>5mb)")()
			}
			mime := mimeOf(content)
			// NOTE: A pasted example can start with a file signature.
			if message.IsSniffedPDFOrRecording(mime) {
				mime = "text/plain"
			}
			return message.Attachment{
				FileName: name,
				FilePath: name,
				MimeType: mime,
				Content:  content,
			}
		}
	}

	prevHeight := m.textarea.Height()
	before := m.currentEditorText()
	cmd := m.updateTextareaWithPrevHeight(msg, prevHeight)
	if !before.hasLiteralBang() {
		m.checkBangModeAfterPaste()
	}
	m.updateHistoryDraft(before.text)
	return cmd
}

func hasPasteExceededThreshold(msg tea.PasteMsg) bool {
	var (
		lineCount = 0
		colCount  = 0
	)
	for line := range strings.SplitSeq(msg.Content, "\n") {
		lineCount++
		colCount = max(colCount, len(line))

		if lineCount > pasteLinesThreshold || colCount > pasteColsThreshold {
			return true
		}
	}
	return false
}

func isAttachmentPath(path string) bool {
	return message.IsPDFOrRecordingPath(path) || slices.Contains(common.AllowedImageTypes, strings.ToLower(filepath.Ext(path)))
}

// NOTE: Mixed prose and paths must stay together as text.
func pastedAttachmentPaths(text string) []string {
	paths := fsext.ParsePastedFiles(text)
	for _, path := range paths {
		if !isAttachmentPath(path) {
			return nil
		}
		if _, err := os.Stat(path); err != nil {
			return nil
		}
	}
	return paths
}

type attachmentLoad struct {
	sessionID string
	path      string
	paste     tea.PasteMsg
}

type attachmentsLoadedMsg struct {
	load  *attachmentLoad
	files []message.Attachment
	info  util.InfoMsg
}

func unsupportedAttachment(active *workspace.ActiveAgent, path string) string {
	model := "The current model"
	if active != nil && active.CatwalkCfg.ID != "" {
		model = fmt.Sprintf("Model %q", active.CatwalkCfg.ID)
	}
	return fmt.Sprintf("%s does not support %s attachments. Switch models to attach %q.", model, strings.ToLower(filepath.Ext(path)), filepath.Base(path))
}

func (m *UI) validateAttachments(files []message.Attachment) error {
	if !slices.ContainsFunc(files, message.Attachment.IsPDFOrRecording) {
		return nil
	}
	active := m.activeAgent()
	if active == nil {
		return errors.New("wait for the current model to load before attaching PDFs or recordings")
	}
	return active.AttachmentFormats.Validate(files, m.com.Config().RecordingByteLimit())
}

func (m *UI) queueAttachment(load attachmentLoad) tea.Cmd {
	if m.control.applying != nil || (m.bangMode && message.IsPDFOrRecordingPath(load.path)) {
		return nil
	}
	load.sessionID = m.currentSessionID()
	// NOTE: Read in order so each selection uses the remaining draft budget.
	m.attachmentLoads = append(m.attachmentLoads, &load)
	if len(m.attachmentLoads) > 1 {
		return nil
	}
	return m.loadNextAttachment()
}

func (m *UI) loadNextAttachment() tea.Cmd {
	if len(m.attachmentLoads) == 0 {
		return nil
	}
	load := m.attachmentLoads[0]
	remaining, budgetErr := message.RemainingRecordingBytes(m.com.Config().RecordingByteLimit(), m.attachments.List())
	allowed := m.attachmentExtensions()
	active := m.activeAgent()
	return func() tea.Msg {
		paths := []string{load.path}
		if load.path == "" {
			paths = pastedAttachmentPaths(load.paste.Content)
		}
		var files []message.Attachment
		left := remaining
		for _, path := range paths {
			ext := strings.ToLower(filepath.Ext(path))
			if !slices.Contains(allowed, ext) {
				warning := unsupportedAttachment(active, path)
				return attachmentsLoadedMsg{load: load, info: util.NewWarnMsg(warning)}
			}
			if message.IsPDFOrRecordingPath(path) {
				if budgetErr != nil {
					return attachmentsLoadedMsg{load: load, info: util.NewErrorMsg(budgetErr)}
				}
				file, err := message.ReadAttachment(context.Background(), path, left)
				if err != nil {
					return attachmentsLoadedMsg{load: load, info: util.NewErrorMsg(err)}
				}
				if file.IsRecording() {
					left -= int64(len(file.Content))
				}
				files = append(files, file)
			} else {
				file, info := readImageAttachment(path)
				if !info.IsEmpty() {
					return attachmentsLoadedMsg{load: load, info: info}
				}
				files = append(files, file)
			}
		}
		return attachmentsLoadedMsg{load: load, files: files}
	}
}

func (m *UI) applyAttachmentLoad(msg attachmentsLoadedMsg) tea.Cmd {
	// NOTE: A new draft can belong to the same session as an old reply.
	if len(m.attachmentLoads) == 0 || m.attachmentLoads[0] != msg.load {
		return nil
	}
	if msg.load.sessionID != m.currentSessionID() {
		m.attachmentLoads = nil
		return nil
	}
	m.attachmentLoads[0] = nil
	m.attachmentLoads = m.attachmentLoads[1:]
	var cmd tea.Cmd
	switch {
	case !msg.info.IsEmpty():
		cmd = util.CmdHandler(msg.info)
	case len(msg.files) == 0:
		cmd = m.pasteText(msg.load.paste)
	default:
		// NOTE: The model or draft may have changed during the read.
		files := slices.Concat(m.attachments.List(), msg.files)
		if err := m.validateAttachments(files); err != nil {
			cmd = util.ReportError(err)
		} else {
			m.attachments.SetList(files)
		}
	}
	return tea.Batch(cmd, m.loadNextAttachment())
}

func readImageAttachment(path string) (message.Attachment, util.InfoMsg) {
	fileInfo, err := os.Stat(path)
	if err != nil {
		return message.Attachment{}, util.NewErrorMsg(err)
	}
	if fileInfo.IsDir() {
		return message.Attachment{}, util.NewWarnMsg("Cannot attach a directory")
	}
	if fileInfo.Size() > common.MaxAttachmentSize {
		return message.Attachment{}, util.NewWarnMsg("File is too big (>5mb)")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return message.Attachment{}, util.NewErrorMsg(err)
	}
	return textOrImageAttachment(path, content)
}

func textOrImageAttachment(path string, content []byte) (message.Attachment, util.InfoMsg) {
	mime := mimeOf(content)
	// NOTE: Files with a mismatched extension must not bypass size limits.
	if message.IsSniffedPDFOrRecording(mime) {
		return message.Attachment{}, util.NewWarnMsg(fmt.Sprintf("%q contains %s data. Choose a file with a matching extension.", filepath.Base(path), mime))
	}
	return message.Attachment{
		FilePath: path,
		FileName: filepath.Base(path),
		MimeType: mime,
		Content:  content,
	}, util.InfoMsg{}
}

// pasteImageFromClipboard reads image data from the system clipboard and
// creates an attachment. If no image data is found, it falls back to
// interpreting clipboard text as a file path.
func (m *UI) pasteImageFromClipboard() tea.Msg {
	imageData, err := clipboard.Read(clipboard.FormatImage)
	if int64(len(imageData)) > common.MaxAttachmentSize {
		return util.InfoMsg{
			Type: util.InfoTypeError,
			Msg:  "File too large, max 5MB",
		}
	}
	if err == nil {
		return m.pastedImage(imageData)
	}

	textData, textErr := clipboard.Read(clipboard.FormatText)
	if textErr != nil || len(textData) == 0 {
		return nil // Clipboard is empty or does not contain an image
	}

	path := strings.TrimSpace(string(textData))
	path = strings.ReplaceAll(path, "\\ ", " ")
	if _, statErr := os.Stat(path); statErr != nil {
		return nil // Clipboard does not contain an image or valid file path
	}

	if !slices.Contains(common.AllowedImageTypes, strings.ToLower(filepath.Ext(path))) {
		return util.NewInfoMsg("File type is not a supported image format")
	}

	file, info := readImageAttachment(path)
	if !info.IsEmpty() {
		return info
	}
	return file
}

func (m *UI) pastedImage(content []byte) message.Attachment {
	name := fmt.Sprintf("paste_%d.png", m.pasteIdx())
	return message.Attachment{FilePath: name, FileName: name, MimeType: mimeOf(content), Content: content}
}

var pasteRE = regexp.MustCompile(`^paste_(\d+)\.\w+$`)

func (m *UI) pasteIdx() int {
	result := 0
	for _, at := range m.attachments.List() {
		found := pasteRE.FindStringSubmatch(at.FileName)
		if len(found) == 0 {
			continue
		}
		idx, err := strconv.Atoi(found[1])
		if err == nil {
			result = max(result, idx)
		}
	}
	return result + 1
}

// routePasteMsg handles tea.PasteMsg for Update. skipTail reports that
// Update must return right away instead of running its shared tail.
func (m *UI) routePasteMsg(msg tea.PasteMsg) (cmds []tea.Cmd, skipTail bool) {
	if p := m.control.applying; p != nil && p.PNG != nil {
		if !m.dialog.HasDialogs() && m.activeInline == nil && m.focus == uiFocusEditor && !m.bangMode && m.currentModelSupportsImages() {
			m.attachments.Update(m.pastedImage(p.PNG))
		}
		return nil, false
	}
	if !m.dialog.HasDialogs() && m.activeInline != nil && m.focus == uiFocusEditor {
		if p, ok := m.activeInline.(dialog.PasteableEditor); ok {
			if cmd := p.HandlePaste(msg); cmd != nil {
				cmds = append(cmds, cmd)
			}
			return cmds, true
		}
	}
	if cmd := m.handlePasteMsg(msg); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return cmds, false
}
