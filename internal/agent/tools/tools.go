package tools

import (
	"bytes"
	"context"
	"os/exec"
	"testing"
	"text/template"

	"charm.land/fantasy"
	"github.com/NaturalSelect/angela/internal/permission"
)

type (
	sessionIDContextKey string
	messageIDContextKey string
	supportsImagesKey   string
	modelNameKey        string
)

const (
	// SessionIDContextKey is the key for the session ID in the context.
	SessionIDContextKey sessionIDContextKey = "session_id"
	// MessageIDContextKey is the key for the message ID in the context.
	MessageIDContextKey messageIDContextKey = "message_id"
	// SupportsImagesContextKey is the key for the model's image support capability.
	SupportsImagesContextKey supportsImagesKey = "supports_images"
	// ModelNameContextKey is the key for the model name in the context.
	ModelNameContextKey modelNameKey = "model_name"
)

// getContextValue is a generic helper that retrieves a typed value from context.
// If the value is not found or has the wrong type, it returns the default value.
func getContextValue[T any](ctx context.Context, key any, defaultValue T) T {
	value := ctx.Value(key)
	if value == nil {
		return defaultValue
	}
	if typedValue, ok := value.(T); ok {
		return typedValue
	}
	return defaultValue
}

// GetSessionFromContext retrieves the session ID from the context.
func GetSessionFromContext(ctx context.Context) string {
	return getContextValue(ctx, SessionIDContextKey, "")
}

// GetMessageFromContext retrieves the message ID from the context.
func GetMessageFromContext(ctx context.Context) string {
	return getContextValue(ctx, MessageIDContextKey, "")
}

// GetSupportsImagesFromContext retrieves whether the model supports images from the context.
func GetSupportsImagesFromContext(ctx context.Context) bool {
	return getContextValue(ctx, SupportsImagesContextKey, false)
}

// GetModelNameFromContext retrieves the model name from the context.
func GetModelNameFromContext(ctx context.Context) string {
	return getContextValue(ctx, ModelNameContextKey, "")
}

// InvocationContext carries only the values a tool consumes. Model and
// attachment capabilities are frozen on the calling turn, not resolved
// from the worker's current provider configuration.
type InvocationContext struct {
	SessionID         string   `json:"session_id"`
	MessageID         string   `json:"message_id"`
	ModelName         string   `json:"model_name"`
	SupportsImages    bool     `json:"supports_images"`
	Extensions        []string `json:"extensions,omitempty"`
	MaxRecordingBytes int64    `json:"max_recording_bytes,omitempty"`
}

func CaptureInvocationContext(ctx context.Context) InvocationContext {
	attachments := getContextValue(ctx, readAttachmentsKey{}, readAttachments{})
	return InvocationContext{
		SessionID: GetSessionFromContext(ctx), MessageID: GetMessageFromContext(ctx),
		ModelName: GetModelNameFromContext(ctx), SupportsImages: GetSupportsImagesFromContext(ctx),
		Extensions: attachments.extensions, MaxRecordingBytes: attachments.maxRecordingBytes,
	}
}

func (in InvocationContext) WithValues(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, SessionIDContextKey, in.SessionID)
	ctx = context.WithValue(ctx, MessageIDContextKey, in.MessageID)
	ctx = context.WithValue(ctx, ModelNameContextKey, in.ModelName)
	ctx = context.WithValue(ctx, SupportsImagesContextKey, in.SupportsImages)
	return context.WithValue(ctx, readAttachmentsKey{}, readAttachments{
		extensions: in.Extensions, maxRecordingBytes: in.MaxRecordingBytes,
	})
}

// NewPermissionDeniedResponse returns a tool response indicating the user
// denied permission. A bare denial (no reason) sets StopTurn so the agent
// loop does not retry; a denial with a reason instead carries the reason
// back so the model can see why and try a different approach in the same
// turn.
func NewPermissionDeniedResponse(reason string) fantasy.ToolResponse {
	text := "User denied permission"
	if reason != "" {
		text += ": " + reason
	}
	resp := fantasy.NewTextErrorResponse(text)
	resp.StopTurn = reason == ""
	return resp
}

// DecisionResponse turns a refusal into what the model sees. A user
// denial with no reason ends the turn, since there is nothing for the
// model to route around. A denial with a reason and the configuration
// saying no are both obstacles the model can route around, so they carry
// the reason back and let the turn continue.
func DecisionResponse(decision permission.Decision) fantasy.ToolResponse {
	switch decision.Outcome {
	case permission.OutcomePolicyDeny:
		return fantasy.NewTextErrorResponse("Permission denied by configuration: " + decision.Reason +
			". Do not retry this call; use a different approach or ask the user.")
	case permission.OutcomeCancelled:
		resp := fantasy.NewTextErrorResponse("Permission request cancelled: " + decision.Reason)
		resp.StopTurn = true
		return resp
	case permission.OutcomeUserDeny:
		return NewPermissionDeniedResponse(decision.Reason)
	default:
		return NewPermissionDeniedResponse("")
	}
}

// ghAvailable indicates whether the `gh` CLI is available on PATH.
var ghAvailable = func() bool {
	if testing.Testing() {
		return false
	}
	_, err := exec.LookPath("gh")
	return err == nil
}()

// toolDescriptionData is the common data structure for tool description templates.
type toolDescriptionData struct {
	GhAvailable bool
}

// renderToolDescription renders a tool description template with the given data.
func renderToolDescription(tmpl *template.Template) string {
	data := toolDescriptionData{
		GhAvailable: ghAvailable,
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		panic("failed to execute tool description template: " + err.Error())
	}
	return out.String()
}

// renderTemplate renders a Go template with the given data.
func renderTemplate(tmpl *template.Template, data any) string {
	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		panic("failed to execute tool description template: " + err.Error())
	}
	return out.String()
}
