package agent

import (
	"fmt"
	"path/filepath"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
)

type RecordingFormats struct {
	modelID      string
	audio, video bool
	m4a          string
}

func geminiRecordings(id string) bool {
	switch id {
	case "gemini-2.5-flash", "gemini-2.5-pro", "gemini-3-flash-preview", "gemini-3-pro-preview",
		"gemini-3.1-pro-preview", "gemini-3.1-pro-preview-customtools", "gemini-3.5-flash", "gemini-3.6-flash":
		return true
	}
	return false
}

// NOTE: Fantasy skips unsupported parts, even when a gateway model accepts them.
func RecordingFormatsFor(adapter string, provider config.ProviderConfig, model config.ProviderModel) RecordingFormats {
	defaults := adapter == google.Name && geminiRecordings(model.ID)
	audio, video := defaults, defaults
	if model.SupportsAudio != nil {
		audio = *model.SupportsAudio
	}
	if model.SupportsVideo != nil {
		video = *model.SupportsVideo
	}
	formats := RecordingFormats{modelID: model.ID}
	switch adapter {
	case google.Name:
		formats.video = video
		formats.audio = audio
		if audio {
			formats.m4a = "audio/m4a"
		}
	case openai.Name, openaicompat.Name:
		formats.audio = audio
		if audio && responsesAPIEnabled(provider, model) {
			formats.m4a = message.MIMEM4A
		}
	case azure.Name:
		formats.audio = audio
		// NOTE: Azure uses Fantasy's default selector, not use_responses.
		if audio && openai.IsResponsesModel(model.ID) {
			formats.m4a = message.MIMEM4A
		}
	case openrouter.Name, vercel.Name:
		formats.audio = audio
	}
	return formats
}

func (f RecordingFormats) wireMIME(mime string) string {
	switch mime {
	case message.MIMEWAV, message.MIMEMP3:
		if f.audio {
			return mime
		}
	case message.MIMEM4A:
		return f.m4a
	case message.MIMEMP4, message.MIMEWebM:
		if f.video {
			return mime
		}
	}
	return ""
}

func (f RecordingFormats) Extensions() []string {
	var extensions []string
	for _, mime := range []string{message.MIMEWAV, message.MIMEMP3, message.MIMEM4A, message.MIMEMP4, message.MIMEWebM} {
		if f.wireMIME(mime) != "" {
			extensions = append(extensions, message.RecordingExtension(mime))
		}
	}
	return extensions
}

func (r *resolvedAgent) validateRecordings(attachments []message.Attachment) error {
	return r.Model.RecordingFormats.Validate(attachments, r.MaxRecordingBytes)
}

func (f RecordingFormats) Validate(attachments []message.Attachment, limit int64) error {
	for _, file := range attachments {
		if file.IsRecording() && f.wireMIME(file.MimeType) == "" {
			return fmt.Errorf("model %q does not support %q (%s); remove the recording or switch models", f.modelID, file.FileName, file.MimeType)
		}
	}
	_, err := message.RemainingRecordingBytes(limit, attachments)
	return err
}

// NOTE: Keep canonical parts for the next step and for replay on another model.
func (f RecordingFormats) projectUserRecordings(messages []fantasy.Message) []fantasy.Message {
	var projected []fantasy.Message
	for i, msg := range messages {
		if msg.Role != fantasy.MessageRoleUser {
			continue
		}
		for j, part := range msg.Content {
			file, ok := fantasy.AsMessagePart[fantasy.FilePart](part)
			if !ok || !message.IsRecordingMIME(file.MediaType) {
				continue
			}
			if projected == nil {
				projected = cloneFantasyMessages(messages)
			}
			parts := projected[i].Content
			file.Filename = filepath.Base(file.Filename)
			file.MediaType = f.wireMIME(file.MediaType)
			if file.MediaType == "" {
				parts[j] = fantasy.TextPart{Text: "[recording omitted: " + file.Filename + "]"}
			} else {
				parts[j] = file
			}
		}
	}
	if projected == nil {
		return messages
	}
	return projected
}
