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

func IsRecordingMIME(mime string) bool { return Attachment{MimeType: mime}.IsRecording() }

const (
	MIMEWAV  = "audio/wav"
	MIMEMP3  = "audio/mpeg"
	MIMEM4A  = "audio/mp4"
	MIMEMP4  = "video/mp4"
	MIMEWebM = "video/webm"
)

var recordingExtensions = map[string]string{
	MIMEWAV: ".wav", MIMEMP3: ".mp3", MIMEM4A: ".m4a",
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

func IsRecordingPath(path string) bool { return recordingMIME(path) != "" }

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
	case MIMEWebM:
		return http.DetectContentType(data) == "video/webm"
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

func ReadRecordings(ctx context.Context, paths []string, limit int64) ([]Attachment, error) {
	var files []Attachment
	remaining := limit
	for _, path := range paths {
		file, err := ReadRecording(ctx, path, remaining)
		if err != nil {
			return nil, err
		}
		remaining -= int64(len(file.Content))
		files = append(files, file)
	}
	return files, nil
}

func ReadRecording(ctx context.Context, path string, remaining int64) (Attachment, error) {
	if err := ctx.Err(); err != nil {
		return Attachment{}, err
	}
	mime := recordingMIME(path)
	if mime == "" {
		return Attachment{}, fmt.Errorf("unsupported recording %q: choose a WAV, MP3, M4A, MP4 or WebM file", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return Attachment{}, err
	}
	if !info.Mode().IsRegular() {
		return Attachment{}, fmt.Errorf("%q is not a regular file", path)
	}
	tooLarge := func() error {
		return fmt.Errorf("%q exceeds the recording limit: %d bytes remaining for this prompt", path, remaining)
	}
	if info.Size() > remaining {
		return Attachment{}, tooLarge()
	}
	file, err := os.Open(path)
	if err != nil {
		return Attachment{}, err
	}
	defer file.Close()

	// NOTE: Read one extra byte to catch growth after Stat without overflowing.
	data, err := io.ReadAll(io.LimitReader(file, min(remaining, math.MaxInt64-1)+1))
	if err != nil {
		return Attachment{}, err
	}
	if err := ctx.Err(); err != nil {
		return Attachment{}, err
	}
	if int64(len(data)) > remaining {
		return Attachment{}, tooLarge()
	}
	if len(data) == 0 {
		return Attachment{}, fmt.Errorf("recording %q is empty", path)
	}
	if !matchesRecordingHeader(data, mime) {
		return Attachment{}, fmt.Errorf("recording %q has an invalid %s header", path, mime)
	}
	return Attachment{FilePath: path, FileName: filepath.Base(path), MimeType: mime, Content: data}, nil
}
