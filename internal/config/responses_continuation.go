package config

// ResponsesContinuation picks how follow-up calls of the OpenAI Responses API
// send only their new input instead of the whole history.
type ResponsesContinuation string

const (
	// ResponsesContinuationHTTP keeps responses on the server and continues
	// them over HTTP.
	ResponsesContinuationHTTP ResponsesContinuation = "http"
	// ResponsesContinuationWebSocket continues on a WebSocket connection.
	ResponsesContinuationWebSocket ResponsesContinuation = "websocket"
	// ResponsesContinuationOff sends the full history, and lets a model turn
	// off what its provider turned on.
	ResponsesContinuationOff ResponsesContinuation = "off"
)
