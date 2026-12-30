package model

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/google"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// requireInfoMsg fails unless msg is an info message of the given type.
// A tea.Cmd here is the bug: Bubble Tea never runs a command that comes
// back as a message, so the status bar would stay empty.
func requireInfoMsg(t *testing.T, msg tea.Msg, typ util.InfoType) util.InfoMsg {
	t.Helper()
	info, ok := msg.(util.InfoMsg)
	require.Truef(t, ok, "expected util.InfoMsg, got %T", msg)
	require.Equal(t, typ, info.Type)
	return info
}

func TestImagePickerReportsFailures(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "folder.png"), 0o755))
	bigFile := filepath.Join(dir, "big.png")
	require.NoError(t, os.WriteFile(bigFile, make([]byte, common.MaxAttachmentSize+1), 0o644))

	tests := []struct {
		name string
		path string
		typ  util.InfoType
		msg  string
	}{
		{"missing file", filepath.Join(dir, "missing.png"), util.InfoTypeError, "missing.png"},
		{"directory", filepath.Join(dir, "folder.png"), util.InfoTypeWarn, "Cannot attach a directory"},
		{"file over the limit", bigFile, util.InfoTypeWarn, "File is too big"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			m, _ := newRecordingUI(t, 10<<20)
			m.agentActive.CatwalkCfg.SupportsImages = true
			m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.FilePickerID})
			cmd := m.handleDialogMsg(dialog.ActionFilePickerSelected{Path: tt.path})
			_, report := m.Update(cmd())
			require.Empty(t, m.attachments.List())
			info := requireInfoMsg(t, report(), tt.typ)
			require.Contains(t, info.Msg, tt.msg)
		})
	}
}

func TestImagePickerAttachesReadableFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "pic.png")
	require.NoError(t, os.WriteFile(path, []byte("data"), 0o644))

	m, _ := newRecordingUI(t, 1)
	m.agentActive.CatwalkCfg.SupportsImages = true
	m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.FilePickerID})
	cmd := m.handleDialogMsg(dialog.ActionFilePickerSelected{Path: path})
	require.Empty(t, m.attachments.List())
	m.Update(cmd())
	require.Len(t, m.attachments.List(), 1)
	att := m.attachments.List()[0]
	require.Equal(t, path, att.FilePath)
	require.Equal(t, "pic.png", att.FileName)
	require.Contains(t, att.MimeType, "text/plain")
	require.Equal(t, []byte("data"), att.Content)
}

func TestHandlePasteMsg_OversizedPasteReportsWarning(t *testing.T) {
	t.Parallel()

	m, _ := newMockBusyUI(t)
	warmCaches(m, false)

	content := strings.Repeat("x", int(common.MaxAttachmentSize)+1)
	cmd := m.handlePasteMsg(tea.PasteMsg{Content: content})
	require.NotNil(t, cmd)

	info := requireInfoMsg(t, cmd(), util.InfoTypeWarn)
	require.Contains(t, info.Msg, "Paste is too big")
}

func newRecordingUI(t *testing.T, limit int64) (*UI, *MockWorkspace) {
	t.Helper()
	m, ws := newKeyRoutingUI(t)
	warmCaches(m, false)
	m.textarea.Focus()
	m.com.Config().Options.MaxRecordingBytes = &limit
	model := config.ProviderModel{Model: catwalk.Model{ID: "recorder"}, Attachments: config.AttachmentTypes{"audio", "video"}}
	m.agentActive.CatwalkCfg = model
	m.agentActive.AttachmentFormats = agent.AttachmentFormatsFor(google.Name, config.ProviderConfig{}, model)
	return m, ws
}

func TestPDFAttachments(t *testing.T) {
	t.Parallel()
	m, _ := newRecordingUI(t, 1)
	model := config.ProviderModel{Model: catwalk.Model{ID: "pdf-only"}, Attachments: config.AttachmentTypes{"pdf"}}
	m.agentActive.CatwalkCfg = model
	m.agentActive.AttachmentFormats = agent.AttachmentFormatsFor(google.Name, config.ProviderConfig{}, model)
	require.Equal(t, []string{".pdf"}, m.attachmentExtensions())
	path := filepath.Join(t.TempDir(), "report.PDF")
	data := []byte("%PDF-1.7\n%%EOF")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	paste := tea.PasteMsg{Content: path}
	m.Update(m.handlePasteMsg(paste)())
	require.Equal(t, []message.Attachment{{FileName: "report.PDF", FilePath: path, MimeType: message.MIMEPDF, Content: data}}, m.attachments.List())

	m.agentActive.AttachmentFormats = agent.AttachmentFormats{}
	m.agentActive.CatwalkCfg.SupportsImages = true
	report := m.handleKeyPressMsg(keyMsg("enter"))
	require.Contains(t, requireInfoMsg(t, report(), util.InfoTypeError).Msg, "report.PDF")
	require.Len(t, m.attachments.List(), 1)
	m.attachments.Reset()
	_, report = m.Update(m.handlePasteMsg(paste)())
	require.Contains(t, requireInfoMsg(t, report(), util.InfoTypeWarn).Msg, ".pdf")
	require.Empty(t, m.attachments.List())
}

func TestRecordingPickerAndHelp(t *testing.T) {
	t.Parallel()
	m, _ := newRecordingUI(t, 100)
	recordings := []string{".wav", ".mp3", ".m4a", ".ogg", ".weba", ".mp4", ".webm"}
	require.ElementsMatch(t, recordings, m.attachmentExtensions())
	var shortcuts []string
	for _, binding := range m.FullHelp()[1] {
		shortcuts = append(shortcuts, binding.Help().Key)
	}
	require.Contains(t, shortcuts, "ctrl+f")
	require.NotContains(t, shortcuts, "ctrl+v")
	m.handleKeyPressMsg(ctrlKey('f'))
	require.True(t, m.dialog.ContainsDialog(dialog.FilePickerID))
	m.agentActive.CatwalkCfg.SupportsImages = true
	require.ElementsMatch(t, append(recordings, common.AllowedImageTypes...), m.attachmentExtensions())
	m.agentActiveSession = "other"
	require.Empty(t, m.attachmentExtensions())
}

func TestRecordingPasteOrderedAndAtomic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	audio := filepath.Join(dir, "voice note.MP3")
	picture := filepath.Join(dir, "image.PNG")
	video := filepath.Join(dir, "clip.mp4")
	require.NoError(t, os.WriteFile(audio, []byte("ID3abc"), 0o644))
	require.NoError(t, os.WriteFile(picture, []byte("\x89PNG\r\n\x1a\n"), 0o644))
	require.NoError(t, os.WriteFile(video, []byte("\x00\x00\x00\x0cftypmp42"), 0o644))
	paste := tea.PasteMsg{Content: strings.Join([]string{audio, picture, video}, "\r\n")}
	prior := message.Attachment{FileName: "prior.mp3", MimeType: "audio/mpeg", Content: []byte("ID3")}

	m, _ := newRecordingUI(t, 20)
	m.agentActive.CatwalkCfg.SupportsImages = true
	m.attachments.Update(prior)
	m.textarea.SetValue("draft")
	cmd := m.handlePasteMsg(paste)
	require.NotNil(t, cmd)
	warning := requireInfoMsg(t, m.handleKeyPressMsg(keyMsg("enter"))(), util.InfoTypeWarn)
	require.Contains(t, warning.Msg, "loading")
	_, errCmd := m.Update(cmd())
	require.Contains(t, requireInfoMsg(t, errCmd(), util.InfoTypeError).Msg, "clip.mp4")
	require.Equal(t, "draft", m.textarea.Value())
	require.Equal(t, []message.Attachment{prior}, m.attachments.List())

	m.com.Config().Options.MaxRecordingBytes = new(int64(21))
	result := m.handlePasteMsg(paste)()
	require.Len(t, m.attachments.List(), 1, "the worker must not change the draft")
	m.Update(result)
	files := m.attachments.List()
	require.Len(t, files, 4)
	require.Equal(t, prior, files[0])
	require.Equal(t, audio, files[1].FilePath)
	require.True(t, files[1].IsAudio())
	require.True(t, files[2].IsImage())
	require.True(t, files[3].IsVideo())
	require.Equal(t, "draft", m.textarea.Value())
}

func TestRecordingPasteKeepsTextSeparate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "clip.mp3")
	require.NoError(t, os.WriteFile(path, []byte("ID3"), 0o644))
	for _, tc := range []struct {
		name string
		text string
	}{
		{"plain", "just text"},
		{"mixed", "transcribe " + path},
		{"shell", path},
		{"remote", path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, _ := newRecordingUI(t, 10)
			m.bangMode = tc.name == "shell"
			if tc.name == "remote" {
				m.control.applying = &remote.Controls{}
			}
			cmd := m.handlePasteMsg(tea.PasteMsg{Content: tc.text})
			if tc.name == "mixed" {
				m.Update(cmd())
			}
			require.Empty(t, m.attachmentLoads)
			require.Empty(t, m.attachments.List())
			require.Equal(t, tc.text, m.textarea.Value())
		})
	}
}

func TestRecordingSelectionSharesBudgetWithCompletion(t *testing.T) {
	t.Parallel()
	m, _ := newRecordingUI(t, 5)
	m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.FilePickerID})
	path := filepath.Join(t.TempDir(), "note.Mp3")
	first := m.handleDialogMsg(dialog.ActionFilePickerSelected{Path: path})
	require.False(t, m.dialog.HasDialogs())
	// NOTE: The file need not exist until the command runs.
	require.NoError(t, os.WriteFile(path, []byte("ID3"), 0o644))
	m.textarea.SetValue("#note")
	m.insertFileCompletion(path)
	require.Contains(t, m.textarea.Value(), path)
	require.Empty(t, m.sessionFileReads)
	_, second := m.Update(first())
	require.Len(t, m.attachments.List(), 1)
	_, report := m.Update(second())
	require.Contains(t, requireInfoMsg(t, report(), util.InfoTypeError).Msg, "remaining")
	require.Len(t, m.attachments.List(), 1)
	require.Empty(t, m.attachmentLoads)
}

func TestRecordingPasteRejectsUnsupportedFormat(t *testing.T) {
	t.Parallel()
	m, _ := newRecordingUI(t, 100)
	model := config.ProviderModel{Model: catwalk.Model{ID: "audio-only"}, Attachments: config.AttachmentTypes{"audio"}}
	m.agentActive.CatwalkCfg = model
	m.agentActive.AttachmentFormats = agent.AttachmentFormatsFor(google.Name, config.ProviderConfig{}, model)
	dir := t.TempDir()
	data := []byte("\x1a\x45\xdf\xa3")
	audio := filepath.Join(dir, "clip.WeBa")
	require.NoError(t, os.WriteFile(audio, data, 0o600))
	m.Update(m.handlePasteMsg(tea.PasteMsg{Content: audio})())
	require.Len(t, m.attachments.List(), 1)
	require.Equal(t, "audio/webm", m.attachments.List()[0].MimeType)
	m.attachments.Reset()

	path := filepath.Join(dir, "clip.WeBm")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	_, report := m.Update(m.handlePasteMsg(tea.PasteMsg{Content: path})())
	info := requireInfoMsg(t, report(), util.InfoTypeWarn)
	require.Contains(t, info.Msg, "audio-only")
	require.Contains(t, info.Msg, ".webm")
	require.Contains(t, info.Msg, "clip.WeBm")
	m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.FilePickerID})
	warn := m.handleDialogMsg(dialog.ActionFilePickerDisabled{Path: path})
	require.Equal(t, info, requireInfoMsg(t, warn(), util.InfoTypeWarn))
	require.True(t, m.dialog.ContainsDialog(dialog.FilePickerID))
	require.Empty(t, m.attachmentLoads)
	require.Empty(t, m.attachments.List())
	require.Empty(t, m.textarea.Value())
}

func TestRecordingLoadWhileDialogOpen(t *testing.T) {
	t.Parallel()
	m, _ := newRecordingUI(t, 3)
	path := filepath.Join(t.TempDir(), "note.mp3")
	require.NoError(t, os.WriteFile(path, []byte("ID3"), 0o644))
	load := m.handlePasteMsg(tea.PasteMsg{Content: path})
	m.dialog = dialog.NewOverlay(idOnlyDialog{id: dialog.FilePickerID})
	m.Update(load())
	require.Empty(t, m.attachmentLoads)
	require.True(t, m.dialog.ContainsDialog(dialog.FilePickerID))
	require.Len(t, m.attachments.List(), 1)
	require.Equal(t, "note.mp3", m.attachments.List()[0].FileName)
}

func TestRecordingCannotBeAttachedAsImage(t *testing.T) {
	t.Parallel()
	m, _ := newRecordingUI(t, 10)
	m.agentActive.CatwalkCfg.SupportsImages = true
	path := filepath.Join(t.TempDir(), "note.png")
	for _, data := range []string{"ID3audio", "OggS\x00audio"} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		_, report := m.Update(m.handlePasteMsg(tea.PasteMsg{Content: path})())
		require.Contains(t, requireInfoMsg(t, report(), util.InfoTypeWarn).Msg, "note.png")
		require.Empty(t, m.attachments.List())
	}
}

func TestRecordingHeaderInPastedText(t *testing.T) {
	t.Parallel()
	m, _ := newRecordingUI(t, 3)
	for _, header := range []string{"ID3", "OggS\x00"} {
		text := header + strings.Repeat("x", pasteColsThreshold)
		file := m.handlePasteMsg(tea.PasteMsg{Content: text})().(message.Attachment)
		require.True(t, file.IsText())
		require.Equal(t, text, string(file.Content))
	}
}

func TestRecordingLoadIsDraftScoped(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "first.mp3")
	require.NoError(t, os.WriteFile(path, []byte("ID3"), 0o644))
	m, _ := newRecordingUI(t, 3)
	paste := tea.PasteMsg{Content: path}
	old := m.handlePasteMsg(paste)
	m.applyDraft(editorDraft{editorText: editorText{text: "replacement"}})
	fresh := m.handlePasteMsg(paste)
	m.Update(old())
	require.Empty(t, m.attachments.List())
	require.Len(t, m.attachmentLoads, 1)
	m.Update(fresh())
	require.Len(t, m.attachments.List(), 1)
	require.Equal(t, "replacement", m.textarea.Value())
	m.attachments.Reset()
	old = m.handlePasteMsg(paste)
	m.newSession()
	m.Update(old())
	require.Empty(t, m.attachmentLoads)
	require.Empty(t, m.attachments.List())
}

func TestRecordingRevalidatesOnLoadAndSend(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "note.mp3")
	require.NoError(t, os.WriteFile(path, []byte("ID3"), 0o644))
	m, _ := newRecordingUI(t, 3)
	load := m.handlePasteMsg(tea.PasteMsg{Content: path})
	allowed := m.agentActive.AttachmentFormats
	m.agentActive.AttachmentFormats = agent.AttachmentFormatsFor(google.Name, config.ProviderConfig{}, config.ProviderModel{Model: catwalk.Model{ID: "text-only"}})
	_, report := m.Update(load())
	require.Contains(t, requireInfoMsg(t, report(), util.InfoTypeError).Msg, "text-only")
	require.Empty(t, m.attachments.List())

	file := message.Attachment{FileName: "note.mp3", MimeType: "audio/mpeg", Content: []byte("ID3")}
	m.applyDraft(editorDraft{editorText: editorText{text: "prompt"}, attachments: []message.Attachment{file}})
	report = m.handleKeyPressMsg(keyMsg("enter"))
	require.Contains(t, requireInfoMsg(t, report(), util.InfoTypeError).Msg, "text-only")
	m.agentActive.AttachmentFormats = allowed
	m.prependPrompts([]message.QueuedPrompt{{Attachments: []message.Attachment{file}}})
	report = m.handleKeyPressMsg(keyMsg("enter"))
	require.Contains(t, requireInfoMsg(t, report(), util.InfoTypeError).Msg, "limit")
	require.Equal(t, "prompt", m.textarea.Value())
	require.Equal(t, []message.Attachment{file, file}, m.attachments.List())
}

func TestRecordingOnlySendRestoresOnLateRejection(t *testing.T) {
	t.Parallel()
	m, ws := newRecordingUI(t, 3)
	file := message.Attachment{FileName: "note.mp3", MimeType: "audio/mpeg", Content: []byte("ID3")}
	m.attachments.Update(file)
	prompt := message.QueuedPrompt{Attachments: []message.Attachment{file}}
	ws.EXPECT().AgentReadyErr().Return(nil)
	ws.EXPECT().AgentRun(gomock.Any(), "s1", prompt).Return(errors.New("model changed"))
	ws.EXPECT().ListUserMessages(gomock.Any(), "s1").Return(nil, nil)
	cmd := m.handleKeyPressMsg(keyMsg("enter"))
	require.Empty(t, m.attachments.List())
	m.textarea.SetValue("next draft")
	for _, msg := range runCmds(m, cmd) {
		if failed, ok := msg.(promptFailedMsg); ok {
			m.Update(failed)
		}
	}
	require.Equal(t, "next draft", m.textarea.Value())
	require.Equal(t, prompt.Attachments, m.attachments.List())
}

func TestEditorFinished(t *testing.T) {
	t.Parallel()

	t.Run("editor error is reported", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "msg.md")
		require.NoError(t, os.WriteFile(path, []byte("draft"), 0o644))

		msg := editorFinished(path, errors.New("editor exited with status 1"))

		info := requireInfoMsg(t, msg, util.InfoTypeError)
		require.Contains(t, info.Msg, "editor exited with status 1")
		require.NoFileExists(t, path)
	})

	t.Run("unreadable file is reported", func(t *testing.T) {
		t.Parallel()

		msg := editorFinished(filepath.Join(t.TempDir(), "gone.md"), nil)

		requireInfoMsg(t, msg, util.InfoTypeError)
	})

	t.Run("empty message is reported", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "msg.md")
		require.NoError(t, os.WriteFile(path, nil, 0o644))

		msg := editorFinished(path, nil)

		info := requireInfoMsg(t, msg, util.InfoTypeWarn)
		require.Equal(t, "Message is empty", info.Msg)
	})

	t.Run("content is returned trimmed", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "msg.md")
		require.NoError(t, os.WriteFile(path, []byte("  hello\n"), 0o644))

		msg := editorFinished(path, nil)

		got, ok := msg.(openEditorMsg)
		require.True(t, ok, "expected openEditorMsg, got %T", msg)
		require.Equal(t, "hello", got.Text)
		require.NoFileExists(t, path)
	})
}
