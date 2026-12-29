package agent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/stringext"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// convertToToolResult converts a fantasy tool result to a message tool result.
func (a *sessionAgent) convertToToolResult(result fantasy.ToolResultContent) message.ToolResult {
	baseResult := message.ToolResult{
		ToolCallID: result.ToolCallID,
		Name:       result.ToolName,
		Metadata:   result.ClientMetadata,
	}

	switch result.Result.GetType() {
	case fantasy.ToolResultContentTypeText:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Result); ok {
			baseResult.Content = r.Text
		}
	case fantasy.ToolResultContentTypeError:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result.Result); ok {
			baseResult.Content = r.Error.Error()
			baseResult.IsError = true
		}
	case fantasy.ToolResultContentTypeMedia:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result.Result); ok {
			if !stringext.IsValidBase64(r.Data) {
				slog.Warn(
					"Tool returned media with invalid base64 data, discarding image",
					"tool", result.ToolName,
					"tool_call_id", result.ToolCallID,
				)
				baseResult.Content = "Tool returned image data with invalid encoding"
				baseResult.IsError = true
			} else {
				content := r.Text
				if content == "" {
					content = message.MediaLoadedContent(r.MediaType)
				}
				baseResult.Content = content
				baseResult.Data = r.Data
				baseResult.MIMEType = r.MediaType
			}
		}
	}

	return baseResult
}

// NOTE: The caption keeps the image id; the stored result keeps its image for the terminal preview.
func dropImageToolMedia(messages []fantasy.Message) []fantasy.Message {
	imageToolCalls := make(map[string]bool)
	dropped := make([]fantasy.Message, len(messages))
	for i, msg := range messages {
		dropped[i] = msg
		switch msg.Role {
		case fantasy.MessageRoleAssistant:
			for _, part := range msg.Content {
				call, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part)
				if ok && (call.ToolName == toolnames.ImageGenerate || call.ToolName == toolnames.ImageEdit) {
					imageToolCalls[call.ToolCallID] = true
				}
			}
		case fantasy.MessageRoleTool:
			dropped[i].Content = captionImageToolResults(msg.Content, imageToolCalls)
		}
	}
	return dropped
}

func captionImageToolResults(parts []fantasy.MessagePart, imageToolCalls map[string]bool) []fantasy.MessagePart {
	captioned := slices.Clone(parts)
	for i, part := range parts {
		result, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
		if !ok || !imageToolCalls[result.ToolCallID] {
			continue
		}
		media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result.Output)
		if !ok {
			continue
		}
		result.Output = fantasy.ToolResultOutputContentText{Text: media.Text}
		captioned[i] = result
	}
	return captioned
}

// workaroundProviderMediaLimitations converts media content in tool results to
// user messages for providers that don't natively support images in tool results.
//
// Problem: OpenAI, Google, OpenRouter, and other OpenAI-compatible providers
// don't support sending images/media in tool result messages - they only accept
// text in tool results. However, they DO support images in user messages.
//
// If we send media in tool results to these providers, the API returns an error.
//
// Solution: For these providers, we:
//  1. Replace the media in the tool result with a text placeholder
//  2. Inject a user message with the images as file attachments after the
//     last tool message of the consecutive run, so every tool result of one
//     assistant turn stays adjacent (Anthropic-style APIs reject a user
//     block between tool results, and OpenAI-style APIs require them to be
//     contiguous)
//  3. This maintains the tool execution flow while working around API limitations
//
// Anthropic and Bedrock support images in tool results, but Fantasy
// only encodes PDFs as documents in user messages.
//
// Example transformation:
//
//	BEFORE: [tool result: image data]
//	AFTER:  [tool result: "Image loaded - see attached"], [user: image attachment]
func (a *sessionAgent) workaroundProviderMediaLimitations(messages []fantasy.Message, model Model) []fantasy.Message {
	nativeToolImages := model.ModelCfg.Provider == string(catwalk.InferenceProviderAnthropic) ||
		model.ModelCfg.Provider == string(catwalk.InferenceProviderBedrock) ||
		model.ModelCfg.Provider == string(catwalk.InferenceProviderBedrockEurope)

	convertedMessages := make([]fantasy.Message, 0, len(messages))

	var pendingMedia []fantasy.FilePart
	flushPendingMedia := func() {
		if len(pendingMedia) == 0 {
			return
		}
		convertedMessages = append(convertedMessages, fantasy.NewUserMessage(
			"Here is the media content from the tool result:",
			pendingMedia...,
		))
		pendingMedia = nil
	}

	for _, msg := range messages {
		if msg.Role != fantasy.MessageRoleTool {
			flushPendingMedia()
			convertedMessages = append(convertedMessages, msg)
			continue
		}

		msg.Content = slices.Clone(msg.Content)
		for i, part := range msg.Content {
			toolResult, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
			if !ok {
				continue
			}
			media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](toolResult.Output)
			if !ok || (nativeToolImages && media.MediaType != message.MIMEPDF) {
				continue
			}

			kind := "Image/media content"
			supported := model.CatwalkCfg.SupportsImages
			filename := fmt.Sprintf("tool-result-%s", toolResult.ToolCallID)
			if media.MediaType == message.MIMEPDF {
				kind = "PDF"
				supported = model.AttachmentFormats.SupportsPDF
				filename += message.PDFExtension
			}
			text := "[" + kind + " not supported by this model]"
			if supported {
				decoded, err := base64.StdEncoding.DecodeString(media.Data)
				if err != nil {
					slog.Warn("Failed to decode media data", "error", err)
					continue
				}

				pendingMedia = append(pendingMedia, fantasy.FilePart{
					Data:      decoded,
					MediaType: media.MediaType,
					Filename:  filename,
				})
				text = "[" + kind + " loaded - see attached file]"
			}
			if media.Text != "" {
				text += "\n" + media.Text
			}
			toolResult.Output = fantasy.ToolResultOutputContentText{Text: text}
			msg.Content[i] = toolResult
		}

		convertedMessages = append(convertedMessages, msg)
	}
	flushPendingMedia()

	return convertedMessages
}

// sanitizeToolInput validates tool call JSON from the provider.
// Malformed input is replaced with an empty object to prevent
// stuck conversations from truncated or malformed model output.
// The second return value indicates whether sanitization occurred.
func sanitizeToolInput(toolName, toolCallID, input string) (string, bool) {
	if !json.Valid([]byte(input)) {
		slog.Warn(
			"Malformed tool call JSON from provider, replacing with empty object",
			"tool", toolName,
			"id", toolCallID,
			"input_len", len(input),
		)
		return "{}", true
	}
	return input, false
}
