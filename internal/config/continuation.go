package config

// Continuation picks how follow-up calls send only their new input instead
// of the whole history.
type Continuation string

const (
	// ContinuationHTTP continues over HTTP: stored responses on the OpenAI
	// Responses API, message threads on Anthropic.
	ContinuationHTTP Continuation = "http"
	// ContinuationWebSocket continues on a WebSocket connection, which only
	// the Responses API offers.
	ContinuationWebSocket Continuation = "websocket"
	// ContinuationOff sends the full history, and lets a model turn off what
	// its provider turned on.
	ContinuationOff Continuation = "off"
)

// Valid reports whether c is unset or one of the named settings.
func (c Continuation) Valid() bool {
	switch c {
	case "", ContinuationHTTP, ContinuationWebSocket, ContinuationOff:
		return true
	}
	return false
}
