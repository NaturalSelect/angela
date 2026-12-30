package message

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadRecording(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, header, mime string }{
		{"Voice.WaV", "RIFF....WAVE", "audio/wav"},
		{"intro.mp3", "ID3\x04", "audio/mpeg"},
		{"frame.MP3", "\xff\xfb\x90\x64", "audio/mpeg"},
		{"memo.m4a", "\x00\x00\x00\x14ftypM4A ", "audio/mp4"},
		{"voice.OgG", "OggS\x00", "audio/ogg"},
		{"voice.WeBa", "\x1a\x45\xdf\xa3", "audio/webm"},
		{"clip.mp4", "\x00\x00\x00\x14ftypisom", "video/mp4"},
		{"clip.WebM", "\x1a\x45\xdf\xa3", "video/webm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), tc.name)
			data := []byte(tc.header + "payload")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			require.True(t, IsPDFOrRecordingPath(path))
			file, err := ReadAttachment(t.Context(), path, int64(len(data)))
			require.NoError(t, err)
			require.Equal(t, Attachment{FileName: tc.name, FilePath: path, Content: data, MimeType: tc.mime}, file)
			require.True(t, file.IsRecording())
			require.Equal(t, strings.ToLower(filepath.Ext(tc.name)), RecordingExtension(file.MimeType))
			_, err = ReadAttachment(t.Context(), path, int64(len(data)-1))
			require.ErrorContains(t, err, "limit")
			require.NoError(t, os.WriteFile(path, []byte("not media"), 0o600))
			_, err = ReadAttachment(t.Context(), path, 100)
			require.ErrorContains(t, err, "header")
		})
	}
}

func TestReadPDFAttachment(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "report.PdF")
	data := []byte("%PDF-1.7\n\xff\x00\n%%EOF")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	audio := filepath.Join(dir, "note.mp3")
	require.NoError(t, os.WriteFile(audio, []byte("ID3"), 0o600))
	files, err := ReadAttachments(t.Context(), []string{audio, path, audio}, 6)
	require.NoError(t, err)
	require.Len(t, files, 3)
	require.Equal(t, Attachment{FileName: "report.PdF", FilePath: path, MimeType: "application/pdf", Content: data}, files[1])
	left, err := RemainingRecordingBytes(6, files)
	require.NoError(t, err)
	require.Zero(t, left)

	require.NoError(t, os.WriteFile(path, []byte("not a PDF"), 0o600))
	files, err = ReadAttachments(t.Context(), []string{audio, path}, 3)
	require.ErrorContains(t, err, "invalid PDF header")
	require.Nil(t, files)
	require.NoError(t, os.Truncate(path, MaxPDFSize+1))
	_, err = ReadPDF(t.Context(), path)
	require.ErrorContains(t, err, "PDF limit")
}

func TestRecordingBatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.wav"), filepath.Join(dir, "second.mp3")
	paths := []string{first, second}
	require.NoError(t, os.WriteFile(first, []byte("RIFF....WAVE"), 0o600))
	require.NoError(t, os.WriteFile(second, []byte("ID3a"), 0o600))
	files, err := ReadAttachments(t.Context(), paths, math.MaxInt64)
	require.NoError(t, err)
	require.Equal(t, first, files[0].FilePath)
	require.Equal(t, second, files[1].FilePath)
	files = append(files, Attachment{MimeType: "image/jpeg", Content: []byte("img")}, Attachment{MimeType: "text/plain", Content: []byte("txt")})
	left, err := RemainingRecordingBytes(16, files)
	require.NoError(t, err)
	require.Zero(t, left)
	_, err = RemainingRecordingBytes(15, files)
	require.ErrorContains(t, err, "second.mp3")
	files, err = ReadAttachments(t.Context(), paths, 15)
	require.ErrorContains(t, err, "second.mp3")
	require.Nil(t, files)
}

func TestReadRecordingErrors(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "empty.wav")
	_, err := ReadAttachment(t.Context(), path, 12)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	_, err = ReadAttachment(t.Context(), path, 12)
	require.ErrorContains(t, err, "empty")
	_, err = ReadAttachment(t.Context(), path+".txt", 12)
	require.ErrorContains(t, err, "unsupported")
	require.NoError(t, os.Mkdir(path+".mp4", 0o700))
	_, err = ReadAttachment(t.Context(), path+".mp4", 12)
	require.ErrorContains(t, err, "regular file")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = ReadAttachment(ctx, path, 12)
	require.ErrorIs(t, err, context.Canceled)
}

func TestAttachment_IsText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mimeType string
		want     bool
	}{
		{name: "text plain", mimeType: "text/plain", want: true},
		{name: "text markdown", mimeType: "text/markdown", want: true},
		{name: "image png", mimeType: "image/png", want: false},
		{name: "empty", mimeType: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := Attachment{MimeType: tt.mimeType}
			require.Equal(t, tt.want, a.IsText())
		})
	}
}

func TestAttachment_IsImage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mimeType string
		want     bool
	}{
		{name: "image png", mimeType: "image/png", want: true},
		{name: "image jpeg", mimeType: "image/jpeg", want: true},
		{name: "text plain", mimeType: "text/plain", want: false},
		{name: "empty", mimeType: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := Attachment{MimeType: tt.mimeType}
			require.Equal(t, tt.want, a.IsImage())
		})
	}
}

func TestAttachment_IsMarkdown(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mimeType string
		want     bool
	}{
		{name: "text markdown", mimeType: "text/markdown", want: true},
		{name: "text plain", mimeType: "text/plain", want: false},
		{name: "image png", mimeType: "image/png", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := Attachment{MimeType: tt.mimeType}
			require.Equal(t, tt.want, a.IsMarkdown())
		})
	}
}
