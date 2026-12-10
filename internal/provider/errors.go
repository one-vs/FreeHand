package provider

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// HTTPError is an API answer with an error status (one attempt).
type HTTPError struct {
	Status     int
	Body       string
	RetryAfter *time.Duration // server advice (Retry-After header)
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// StreamFailure is a failure reported inside a stream after HTTP 200
// (response.failed, an error event, or an error body).
type StreamFailure struct {
	Code       string
	Body       string
	RetryAfter *time.Duration
}

func (e *StreamFailure) Error() string {
	code := e.Code
	if code == "" {
		code = "error"
	}
	return code + ": " + clip(e.Body, 2000)
}

func newStreamFailure(code, body string) *StreamFailure {
	f := &StreamFailure{Code: code, Body: body}
	r := gjson.Parse(body)
	e := r.Get("error")
	if !e.Exists() || e.Type == gjson.Null {
		e = r
	}
	if ms := e.Get("retry_after_ms"); ms.Exists() {
		if v, err := parseSeconds(ms.Raw); err == nil {
			d := min(secondsToDuration(v/1000), RetryAfterMax)
			f.RetryAfter = &d
		}
	}
	return f
}

// ErrStreamInterrupted: the stream ended (or the connection broke) before the
// response was complete.
var ErrStreamInterrupted = errors.New("the stream ended before the response was complete")

type interrupted struct{ msg string }

func (e *interrupted) Error() string { return e.msg }
func (e *interrupted) Unwrap() error { return ErrStreamInterrupted }

func streamInterrupted(msg string) error { return &interrupted{msg} }

// ErrIdleTimeout: nothing arrived for stream_idle_timeout_ms.
var ErrIdleTimeout = errors.New("the service did not answer in time")

// errUnreadable: an HTTP 200 JSON body that does not parse.
type unreadableError struct{ err error }

func (e *unreadableError) Error() string {
	return "the API returned a response that could not be parsed (" + e.err.Error() + ")"
}

// ModelError is a model call that failed for good. Status 0: no answer at all (the
// connection, not the service); 200: the stream reported a failure.
type ModelError struct {
	Status     int
	Body       string
	Code       string        // error.code / error.type of the body
	RetriedFor time.Duration // total backoff spent before giving up

	kind error // sentinel reported through errors.Is
}

// ErrKVExhausted: a local engine answered 507, its KV cache is full; it was
// retried with backoff (kv_retry_max) before being reported.
var ErrKVExhausted = errors.New("the engine's KV cache is exhausted")

// ErrNoAdapter: the engine answered 404 to a request that named a LoRA adapter.
var ErrNoAdapter = errors.New("the engine does not know the requested LoRA adapter")

// Unwrap exposes the sentinel kind (ErrKVExhausted, ErrNoAdapter), if any.
func (e *ModelError) Unwrap() error { return e.kind }

func newModelError(status int, body string) *ModelError {
	return &ModelError{Status: status, Body: body, Code: ErrorCode(body)}
}

func (e *ModelError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("HTTP %d: %s", e.Status, clip(e.Body, 2000))
	}
	return clip(e.Body, 2000)
}

var unpaired = regexp.MustCompile("(?i)`tool_use` ids were found without `tool_result` blocks|No tool output found for function call|" +
	"must be followed by tool messages responding to each|number of function response parts|" +
	"not the same number of function calls and responses")

var (
	schemaPath = regexp.MustCompile(`(?i)\b(?:messages|input)(?:\[\d+\]|\.\d+)\.content\b`)
	schemaKind = regexp.MustCompile(`(?i)\b(?:missing field|invalid type|unknown variant|unknown field)\b`)
)

// RejectsTranscriptEdit reports whether the API refused the transcript's history
// (so an edit by the model is to blame and last_good should be restored).
func (e *ModelError) RejectsTranscriptEdit() bool {
	switch e.Status {
	case 400:
		return true
	case 422:
		m := ErrorDetail(e.Body)
		return schemaPath.MatchString(m) && schemaKind.MatchString(m)
	}
	if e.Status != 200 || (e.Code != "validation_error" && e.Code != "invalid_request_error") {
		return false
	}
	m := ErrorDetail(e.Body)
	return strings.Contains(strings.ToLower(m), "no tool call found for function call output") || unpaired.MatchString(m)
}

var contextFull = regexp.MustCompile(`(?is)context (length|window)|maximum context|prompt is too long|input token count.*exceeds|` +
	`exceeded the model's context size`)

// ContextFull reports whether the error says the transcript no longer fits the
// model's context window (status context_full).
func (e *ModelError) ContextFull() bool {
	return e.Code == "context_length_exceeded" || contextFull.MatchString(e.Body)
}

var (
	rateLimited = regexp.MustCompile(`(?i)rate limit|too many requests|throttl`)
	overflowRe  = regexp.MustCompile(`(?is)context[_ ](?:length|window).*(?:exceed|limit)|exceeds.*context (?:window|length)|` +
		`maximum context|prompt (?:is )?too long|input token count.*exceeds|` +
		`maximum prompt length|exceeded model token limit|context window exceeds|` +
		`reduce the length of the messages|exceeds the available context size|` +
		`exceeded the model's context size`)
)

// Overflow reports whether a failure means the request is too large for the model
// (retrying cannot help; compaction can).
func Overflow(status int, code, body string) bool {
	if rateLimited.MatchString(body) {
		return false
	}
	return status == 413 || code == "context_length_exceeded" || overflowRe.MatchString(body)
}

var imageErr = regexp.MustCompile(`(?is)input_image image_url normalization error|\binvalid_image(?:_[a-z]+)?\b|` +
	`\binvalid image\b|\bimage data\b.*\b(?:invalid|valid image|decode)\b`)

// ImageInputError reports whether a failure body rejects an attached image.
func ImageInputError(body string) bool { return imageErr.MatchString(body) }

// UsageLimitCode is the ChatGPT plan's usage-limit error code.
const UsageLimitCode = "subscription_sharing_usage_limit_exceeded"

// nonRetryable are error codes no retry can fix.
var nonRetryable = map[string]bool{
	"subscription_sharing_usage_limit_exceeded": true, "subscription_sharing_user_not_eligible": true,
	"subscription_sharing_unsupported_capability": true, "subscription_sharing_route_not_supported": true,
	"subscription_sharing_invalid_user": true, "chatpass_v2_scope_not_authorized": true,
	"chatpass_v2_invalid_authorization_context": true, "insufficient_quota": true,
	"quota_exceeded": true, "usage_limit_reached": true, "billing_hard_limit_reached": true, "invalid_api_key": true,
	"authentication_error": true, "permission_error": true, "invalid_request_error": true, "context_length_exceeded": true,
	"model_not_found": true, "content_policy_violation": true,
}

// NonRetryable reports whether an error code means retrying cannot help.
func NonRetryable(code string) bool { return nonRetryable[code] }

// ErrorCode is error.code (else error.type) of a JSON error body, a string error,
// or the top-level code.
func ErrorCode(body string) string {
	if !gjson.Valid(body) {
		return ""
	}
	r := gjson.Parse(body)
	if !r.IsObject() {
		return ""
	}
	e := r.Get("error")
	if e.IsObject() {
		if c := e.Get("code"); truthy(c) {
			return c.String()
		}
		if t := e.Get("type"); truthy(t) {
			return t.String()
		}
		return ""
	}
	if e.Type == gjson.String {
		return e.String()
	}
	if c := r.Get("code"); c.Type == gjson.String {
		return c.String()
	}
	return ""
}

var (
	titleRe = regexp.MustCompile(`(?is)<title>(.*?)</title>`)
	tagRe   = regexp.MustCompile(`<[^>]+>`)
	spaceRe = regexp.MustCompile(`\s+`)
)

// ErrorDetail is the human message inside a service's error body.
func ErrorDetail(body string) string {
	text := strings.TrimSpace(body)
	if gjson.Valid(text) {
		data := gjson.Parse(text)
		if data.IsArray() {
			if a := data.Array(); len(a) > 0 {
				data = a[0]
			}
		}
		if data.IsObject() {
			inner := data.Get("error")
			if !inner.Exists() {
				inner = data
			}
			if inner.Type == gjson.String && strings.TrimSpace(inner.String()) != "" {
				return innermost(inner.String())
			}
			if inner.IsObject() {
				for _, k := range []string{"message", "detail", "error_description"} {
					if v := inner.Get(k); v.Type == gjson.String && strings.TrimSpace(v.String()) != "" {
						return innermost(v.String())
					}
				}
			}
			if v := data.Get("detail"); v.Type == gjson.String && strings.TrimSpace(v.String()) != "" {
				return innermost(v.String())
			}
		}
	}
	if m := titleRe.FindStringSubmatch(text); m != nil && strings.TrimSpace(m[1]) != "" {
		return clipRunes(strings.TrimSpace(m[1]), 200)
	}
	text = strings.TrimSpace(spaceRe.ReplaceAllString(tagRe.ReplaceAllString(text, " "), " "))
	if text == "" {
		return "no details"
	}
	return clipRunes(text, 400)
}

func innermost(message string) string {
	if start := strings.Index(message, "{"); start >= 0 {
		r, ok := rawDecode(message[start:])
		if ok && (r.IsObject() || r.IsArray()) {
			deeper := ErrorDetail(r.Raw)
			if deeper != "no details" && !strings.HasPrefix(deeper, "{") {
				return deeper
			}
		}
	}
	return clipRunes(strings.TrimSpace(spaceRe.ReplaceAllString(message, " ")), 400)
}

// rawDecode parses the first JSON value at the start of s.
func rawDecode(s string) (gjson.Result, bool) {
	r := gjson.Parse(s)
	if r.Raw == "" || !gjson.Valid(r.Raw) {
		return r, false
	}
	return r, true
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
