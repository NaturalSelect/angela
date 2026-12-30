package agent

import (
	"fmt"
	"path/filepath"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/azure"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/message"
)

type AttachmentFormats struct {
	SupportsPDF     bool
	modelID         string
	audio, video    bool
	m4a             string
	oggAndWebMAudio bool
}

func multimodalGemini(id string) bool {
	switch id {
	case "gemini-2.5-flash", "gemini-2.5-pro", "gemini-3-flash-preview", "gemini-3-pro-preview",
		"gemini-3.1-pro-preview", "gemini-3.1-pro-preview-customtools", "gemini-3.5-flash", "gemini-3.6-flash":
		return true
	}
	return false
}

func supportsPDF(adapter string, model config.ProviderModel) bool {
	var enabled bool
	switch adapter {
	case google.Name:
		enabled = multimodalGemini(model.ID)
	case anthropic.Name:
		enabled = model.SupportsImages && strings.HasPrefix(model.ID, "claude-")
	case openai.Name:
		enabled = model.SupportsImages && (strings.HasPrefix(model.ID, "gpt-4o") ||
			strings.HasPrefix(model.ID, "gpt-4.1") || strings.HasPrefix(model.ID, "gpt-5"))
	case openaicompat.Name, azure.Name, openrouter.Name, vercel.Name, bedrock.Name:
		// NOTE: Gateway and deployment names do not identify a model reliably.
	default:
		return false
	}
	return model.Attachments.PDFSupport(enabled)
}

// NOTE: Fantasy skips unsupported parts, even when a gateway model accepts them.
func AttachmentFormatsFor(adapter string, provider config.ProviderConfig, model config.ProviderModel) AttachmentFormats {
	defaults := adapter == google.Name && multimodalGemini(model.ID)
	audio, video := model.Attachments.RecordingSupport(defaults)
	formats := AttachmentFormats{modelID: model.ID, SupportsPDF: supportsPDF(adapter, model)}
	switch adapter {
	case google.Name:
		formats.video = video
		formats.audio = audio
		if audio {
			formats.m4a = "audio/m4a"
			formats.oggAndWebMAudio = true
		}
	case openai.Name, openaicompat.Name:
		formats.audio = audio
		if audio && responsesAPIEnabled(provider, model) {
			formats.m4a = message.MIMEM4A
			formats.oggAndWebMAudio = true
		}
	case azure.Name:
		formats.audio = audio
		// NOTE: Azure uses Fantasy's default selector, not use_responses.
		if audio && openai.IsResponsesModel(model.ID) {
			formats.m4a = message.MIMEM4A
			formats.oggAndWebMAudio = true
		}
	case openrouter.Name, vercel.Name:
		formats.audio = audio
	}
	return formats
}

func (f AttachmentFormats) wireMIME(mime string) string {
	switch mime {
	case message.MIMEPDF:
		if f.SupportsPDF {
			return mime
		}
	case message.MIMEWAV, message.MIMEMP3:
		if f.audio {
			return mime
		}
	case message.MIMEM4A:
		return f.m4a
	case message.MIMEOgg, message.MIMEWebMAudio:
		if f.oggAndWebMAudio {
			return mime
		}
	case message.MIMEMP4, message.MIMEWebM:
		if f.video {
			return mime
		}
	}
	return ""
}

func (f AttachmentFormats) Extensions() []string {
	var extensions []string
	if f.SupportsPDF {
		extensions = append(extensions, message.PDFExtension)
	}
	for _, mime := range []string{
		message.MIMEWAV, message.MIMEMP3, message.MIMEM4A, message.MIMEOgg, message.MIMEWebMAudio,
		message.MIMEMP4, message.MIMEWebM,
	} {
		if f.wireMIME(mime) != "" {
			extensions = append(extensions, message.RecordingExtension(mime))
		}
	}
	return extensions
}

func (r *resolvedAgent) validateAttachments(attachments []message.Attachment) error {
	return r.Model.AttachmentFormats.Validate(attachments, r.MaxRecordingBytes)
}

func (f AttachmentFormats) Validate(attachments []message.Attachment, limit int64) error {
	for _, file := range attachments {
		if file.IsPDFOrRecording() && f.wireMIME(file.MimeType) == "" {
			return fmt.Errorf("model %q does not support %q (%s); remove the attachment or switch models", f.modelID, file.FileName, file.MimeType)
		}
	}
	_, err := message.RemainingRecordingBytes(limit, attachments)
	return err
}

// NOTE: Keep canonical parts for the next step and for replay on another model.
func (f AttachmentFormats) projectUserFiles(messages []fantasy.Message) []fantasy.Message {
	var projected []fantasy.Message
	for i, msg := range messages {
		if msg.Role != fantasy.MessageRoleUser {
			continue
		}
		for j, part := range msg.Content {
			file, ok := fantasy.AsMessagePart[fantasy.FilePart](part)
			if !ok || !message.IsPDFOrRecordingMIME(file.MediaType) {
				continue
			}
			if projected == nil {
				projected = cloneFantasyMessages(messages)
			}
			parts := projected[i].Content
			file.Filename = filepath.Base(file.Filename)
			if mime := f.wireMIME(file.MediaType); mime != "" {
				file.MediaType = mime
				parts[j] = file
				continue
			}
			kind := "recording"
			if file.MediaType == message.MIMEPDF {
				kind = "PDF"
			}
			parts[j] = fantasy.TextPart{Text: "[" + kind + " omitted: " + file.Filename + "]"}
		}
	}
	if projected == nil {
		return messages
	}
	return projected
}
