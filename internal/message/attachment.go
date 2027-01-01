package message

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

type Attachment struct {
	FilePath string
	FileName string
	MimeType string
	Content  []byte
}

func (a Attachment) IsText() bool      { return strings.HasPrefix(a.MimeType, "text/") }
func (a Attachment) IsImage() bool     { return strings.HasPrefix(a.MimeType, "image/") }
func (a Attachment) IsMarkdown() bool  { return a.MimeType == "text/markdown" }
func (a Attachment) IsAudio() bool     { return strings.HasPrefix(a.MimeType, "audio/") }
func (a Attachment) IsVideo() bool     { return strings.HasPrefix(a.MimeType, "video/") }
func (a Attachment) IsRecording() bool { return a.IsAudio() || a.IsVideo() }
func (a Attachment) IsPDF() bool       { return a.MimeType == MIMEPDF }

func (a Attachment) IsPDFOrRecording() bool { return a.IsPDF() || a.IsRecording() }

func IsPDFOrRecordingMIME(mime string) bool { return Attachment{MimeType: mime}.IsPDFOrRecording() }

func IsSniffedPDFOrRecording(contentType string) bool {
	return contentType == oggContainer || IsPDFOrRecordingMIME(contentType)
}

const (
	MIMEPDF      = "application/pdf"
	PDFExtension = ".pdf"
	MaxPDFSize   = 5 * 1024 * 1024

	MIMEWAV       = "audio/wav"
	MIMEMP3       = "audio/mpeg"
	MIMEM4A       = "audio/mp4"
	MIMEOgg       = "audio/ogg"
	MIMEWebMAudio = "audio/webm"
	MIMEMP4       = "video/mp4"
	MIMEWebM      = "video/webm"

	oggContainer = "application/ogg"
)

var recordingExtensions = map[string]string{
	MIMEWAV: ".wav", MIMEMP3: ".mp3", MIMEM4A: ".m4a",
	MIMEOgg: ".ogg", MIMEWebMAudio: ".weba",
	MIMEMP4: ".mp4", MIMEWebM: ".webm",
}

func RecordingExtension(mime string) string { return recordingExtensions[mime] }

func recordingMIME(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	for mime, suffix := range recordingExtensions {
		if ext == suffix {
			return mime
		}
	}
	return ""
}

func IsPDFPath(path string) bool { return strings.EqualFold(filepath.Ext(path), PDFExtension) }

func IsPDFOrRecordingPath(path string) bool { return IsPDFPath(path) || recordingMIME(path) != "" }

func matchesRecordingHeader(data []byte, mime string) bool {
	switch mime {
	case MIMEWAV:
		return http.DetectContentType(data) == "audio/wave"
	case MIMEMP3:
		// NOTE: An MP3 without ID3 starts directly with a Layer III frame.
		if bytes.HasPrefix(data, []byte("ID3")) {
			return true
		}
		if len(data) < 4 || data[0] != 0xff || data[1]>>5 != 7 {
			return false
		}
		version, layer := (data[1]>>3)&3, (data[1]>>1)&3
		bitrate, sampleRate := data[2]>>4, (data[2]>>2)&3
		return layer == 1 && version != 1 && bitrate != 15 && sampleRate != 3
	case MIMEM4A, MIMEMP4:
		// NOTE: Both share a container. The extension selects the track type.
		return len(data) >= 12 && string(data[4:8]) == "ftyp"
	case MIMEOgg:
		return http.DetectContentType(data) == oggContainer
	case MIMEWebMAudio, MIMEWebM:
		return http.DetectContentType(data) == MIMEWebM
	}
	return false
}

func RemainingRecordingBytes(limit int64, attachments []Attachment) (int64, error) {
	remaining := limit
	for _, file := range attachments {
		if !file.IsRecording() {
			continue
		}
		if int64(len(file.Content)) > remaining {
			return 0, fmt.Errorf("adding %q exceeds the recording limit of %d bytes per prompt", file.FileName, limit)
		}
		remaining -= int64(len(file.Content))
	}
	return remaining, nil
}

func ReadAttachments(ctx context.Context, paths []string, recordingLimit int64) ([]Attachment, error) {
	return ReadAttachmentsWith(ctx, paths, recordingLimit, ReadAttachment)
}

func ReadAttachmentsWith(ctx context.Context, paths []string, recordingLimit int64, read func(context.Context, string, int64) (Attachment, error)) ([]Attachment, error) {
	var files []Attachment
	remaining := recordingLimit
	for _, path := range paths {
		file, err := read(ctx, path, remaining)
		if err != nil {
			return nil, err
		}
		if file.IsRecording() {
			remaining -= int64(len(file.Content))
		}
		files = append(files, file)
	}
	return files, nil
}

func ReadAttachment(ctx context.Context, path string, remainingRecordingBytes int64) (Attachment, error) {
	if IsPDFPath(path) {
		return ReadPDF(ctx, path)
	}
	mime := recordingMIME(path)
	if mime == "" {
		return Attachment{}, fmt.Errorf("unsupported attachment %q: choose a .pdf, .wav, .mp3, .m4a, .ogg, .weba, .mp4 or .webm file", path)
	}
	file, err := readAttachmentFile(ctx, path, mime, remainingRecordingBytes)
	if err != nil {
		return Attachment{}, err
	}
	if len(file.Content) == 0 {
		return Attachment{}, fmt.Errorf("recording %q is empty", path)
	}
	if !matchesRecordingHeader(file.Content, mime) {
		return Attachment{}, fmt.Errorf("recording %q has an invalid %s header", path, mime)
	}
	return file, nil
}

func ReadPDF(ctx context.Context, path string) (Attachment, error) {
	file, err := readAttachmentFile(ctx, path, MIMEPDF, MaxPDFSize)
	if err != nil {
		return Attachment{}, err
	}
	if http.DetectContentType(file.Content) != MIMEPDF {
		return Attachment{}, fmt.Errorf("file %q has an invalid PDF header", path)
	}
	return file, nil
}

func readAttachmentFile(ctx context.Context, path, mime string, limit int64) (Attachment, error) {
	if err := ctx.Err(); err != nil {
		return Attachment{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return Attachment{}, err
	}
	if !info.Mode().IsRegular() {
		return Attachment{}, fmt.Errorf("%q is not a regular file", path)
	}
	tooLarge := func() error {
		if mime == MIMEPDF {
			return fmt.Errorf("%q exceeds the PDF limit of %d bytes per file", path, limit)
		}
		return fmt.Errorf("%q exceeds the recording limit: %d bytes remaining", path, limit)
	}
	if info.Size() > limit {
		return Attachment{}, tooLarge()
	}
	file, err := os.Open(path)
	if err != nil {
		return Attachment{}, err
	}
	defer file.Close()

	// NOTE: Read one extra byte to catch growth after Stat without overflowing.
	data, err := io.ReadAll(io.LimitReader(file, min(limit, math.MaxInt64-1)+1))
	if err != nil {
		return Attachment{}, err
	}
	if err := ctx.Err(); err != nil {
		return Attachment{}, err
	}
	if int64(len(data)) > limit {
		return Attachment{}, tooLarge()
	}
	return Attachment{FilePath: path, FileName: filepath.Base(path), MimeType: mime, Content: data}, nil
}
