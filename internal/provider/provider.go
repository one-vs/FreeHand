// Package provider sends a transcript to a model API and turns the reply back into
// transcript items. Each provider keeps the transcript in its API's native format:
// items stay raw JSON (read with gjson, patched with sjson) from the transcript file
// to the wire and back, so fields this program does not know are never lost.
//
// One Call is one model call including every retry: HTTP 5xx and network failures
// before the reply starts are retried up to request_max_retries times; a stream that
// breaks, a failure reported inside the stream and a 429/5xx with server advice are
// retried up to stream_max_retries times; a lost network is waited out. A reply that
// stops arriving for stream_idle_timeout_ms is a broken stream. Cancelling the
// context aborts the call at once, wherever it is (connect, headers, body, backoff).
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
)

// API formats (the "provider" value of config.json).
const (
	Responses = "openai-responses"
	Chat      = "openai-chat"
	Anthropic = "anthropic"
)

// ErrUnsupported is returned by Steer when the call in flight cannot be steered.
var ErrUnsupported = errors.New("provider: not supported")

// Provider is one API format.
type Provider interface {
	// Format is the API format name (Responses, Chat, Anthropic).
	Format() string
	// Call makes one model call, retries included, streaming events to sink (which
	// may be nil). On failure the error is a *ModelError, or ctx.Err() when the
	// context was cancelled, or an error returned by Hooks.Credentials marked with
	// ErrNeedLogin.
	Call(ctx context.Context, req *Request, sink func(Event)) (*Response, error)
	// Digest turns a response into the items to append to the transcript, the tool
	// calls to run and the reply text. keepReasoning false drops reasoning
	// (config keep_reasoning_items).
	Digest(resp *Response, keepReasoning bool) (items []json.RawMessage, calls []ToolCall, reply string)
	// Steer adds text to the response being generated. ErrUnsupported unless a
	// steerable call is in flight.
	Steer(ctx context.Context, text string) error
}

// New returns the provider for an API format; "" means Responses.
func New(format string) (Provider, error) {
	switch format {
	case "", Responses:
		return NewResponses(), nil
	case Chat:
		return NewChat(), nil
	case Anthropic:
		return NewAnthropic(), nil
	}
	return nil, errors.New("provider: unknown provider " + format)
}

// Request is what one model call sends.
type Request struct {
	Items     []json.RawMessage // the transcript, native format
	Prompt    string            // system prompt / instructions
	Tools     []json.RawMessage // function tools: {"type":"function","name","description","parameters"}
	Config    *config.Doc       // the session's config (model, api_base, reasoning_effort, retries, ...)
	SessionID string            // 32 hex digits; prompt_cache_key and session affinity headers
	UserAgent string            // default "freehand"
	// LoraAdapter names the LoRA adapter a local engine applies (openai-chat
	// only, sent as "lora_adapter"); empty falls back to the config key
	// lora_adapter, and an empty result omits the field.
	LoraAdapter string
	// EditedPending: the transcript was edited by the model since the API last
	// accepted it, so a rejection of its history inside the stream ends the call
	// (the caller restores last_good) instead of being retried.
	EditedPending bool
	Hooks         Hooks
}

// Credentials authorize one call. Kind: "api_key", "chatgpt", "google", "none".
type Credentials struct {
	Token string
	Kind  string
}

// ErrNeedLogin marks a Credentials error that no retry can fix.
var ErrNeedLogin = errors.New("provider: sign-in needed")

// Hooks let the caller observe and steer the retry loop. Every field is optional.
type Hooks struct {
	// Credentials is asked before every attempt; force asks for a refreshed token
	// (after an HTTP 401 on a "chatgpt" or "google" sign-in). An error wrapping
	// ErrNeedLogin ends the call; other errors are retried as a stream failure.
	Credentials func(ctx context.Context, force bool) (Credentials, error)
	// OnSend sees each request body exactly as it goes out; key names its item list
	// ("input", "messages").
	OnSend func(body []byte, key string)
	// OnRetry is told before each backoff wait. Returning false gives up.
	OnRetry func(RetryInfo) bool
	// OnAttemptFailed sees every failed attempt (for call traces).
	OnAttemptFailed func(err error)
	// Sleep waits d or until ctx is done (default: a timer).
	Sleep func(ctx context.Context, d time.Duration) error
	// Delay is the backoff before retry attempt n (0-based) when the server gave no
	// advice. Default 0.2 s * 2^n * U(0.9, 1.1).
	Delay func(n int) time.Duration
}

// RetryInfo describes one backoff wait.
type RetryInfo struct {
	Reason     string
	Status     int // 0 when there was no HTTP status
	Wait       time.Duration
	Attempt    int    // 1-based
	Detail     string // the service's message, at most 2000 bytes
	Layer      string // "request", "stream", "connection"
	MaxRetries int    // -1 for unbounded (connection)
}

// Throttle reports whether the wait was caused by rate limiting or a failing
// service (HTTP 429 or 5xx).
func (r RetryInfo) Throttle() bool { return r.Status == 429 || r.Status >= 500 }

// Event is one stream event, Responses-style kind ("response.output_text.delta",
// ...) and its JSON payload.
type Event struct {
	Kind string
	Data json.RawMessage
}

// ToolCall is one function call the model asked for.
type ToolCall struct {
	CallID    string
	Name      string
	Arguments string
}

// Usage is the token accounting of one response, Responses-shaped: InputTokens
// includes cached and cache-written tokens.
type Usage struct {
	InputTokens      int64
	CachedTokens     int64
	CacheWriteTokens int64
	OutputTokens     int64
	ReasoningTokens  int64
	CostUSD          *float64 // reported by the service (e.g. OpenRouter); nil when not
}

// Response is a normalized model response.
type Response struct {
	// Output is the native output: a JSON array of output items (Responses) or one
	// assistant message object (Chat).
	Output json.RawMessage
	Usage  Usage
	// Status is "completed" or "incomplete".
	Status string
	// Incomplete is incomplete_details (raw JSON) or nil.
	Incomplete json.RawMessage
	// Refusal is the refusal details ({"type":"refusal"}, maybe with a category)
	// when a safety classifier or content filter stopped the reply; nil otherwise.
	Refusal json.RawMessage
	Model   string
	// Steered lists texts steered into this response (WebSocket mode only).
	Steered []string
	// Raw is the final response object as the service sent it (Responses), output
	// replaced by Output.
	Raw json.RawMessage
	// Transport: "http" or "websocket".
	Transport string
	Latency   time.Duration
}
