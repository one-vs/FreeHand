package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ResponsesProvider speaks the OpenAI Responses API (also the ChatGPT sign-in
// route). The transcript is the request's "input" item list.
type ResponsesProvider struct {
	Client *http.Client // nil: DefaultClient (also for the WebSocket upgrade)
	// Steerable: someone types into this session, so a call may go over the
	// WebSocket mode where Steer reaches the running response (see useWS).
	Steerable bool

	mu     sync.Mutex
	wsOff  bool    // the WebSocket mode failed: HTTP SSE from now on
	active *wsCall // the WebSocket call in flight
}

// NewResponses returns the Responses provider (HTTP SSE; WebSocket when Steerable).
func NewResponses() *ResponsesProvider { return &ResponsesProvider{} }

// Format implements Provider.
func (p *ResponsesProvider) Format() string { return Responses }

// unsentID are item types that go out without their "id": with store=false nothing
// refers to them, and an upstream that pools connections rejects an id minted on
// another connection.
var unsentID = map[string]bool{"message": true, "reasoning": true, "function_call": true}

// SendableItems is what of the transcript goes out: reasoning items without
// encrypted_content are left out (they cannot be verified with store=false), and
// message, reasoning and function_call items lose their "id".
func SendableItems(items []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		r := gjson.ParseBytes(it)
		t := r.Get("type").String()
		if r.IsObject() && t == "reasoning" && !truthy(r.Get("encrypted_content")) {
			continue
		}
		if r.IsObject() && unsentID[t] && r.Get("id").Exists() {
			if b, err := sjson.DeleteBytes(bytes.Clone(it), "id"); err == nil {
				it = b
			}
		}
		out = append(out, it)
	}
	return out
}

// Body builds the request body. plan: the call goes over a ChatGPT sign-in
// (streaming forced, max_output_tokens left out). The same body, without "stream"
// and "background" and with "type":"response.create", is a WebSocket request.
func (p *ResponsesProvider) Body(req *Request, plan bool) []byte {
	s := settings{req.Config}
	var o object
	o.set("model", jsonString(Deployment(s.str("model"), s.get("accounts"))))
	o.set("instructions", jsonString(req.Prompt))
	o.set("input", rawArray(SendableItems(req.Items)))
	o.set("tools", rawArray(req.Tools))
	o.set("parallel_tool_calls", jsonBool(s.boolDefault("parallel_tool_calls", true)))
	effort := s.str("reasoning_effort")
	if !truthy(s.get("reasoning_effort")) {
		effort = "medium"
	}
	var reasoning object
	reasoning.set("effort", jsonString(effort))
	if sum := s.get("reasoning_summary"); truthy(sum) {
		reasoning.set("summary", json.RawMessage(sum.Raw))
	}
	o.set("reasoning", reasoning.bytes())
	o.set("store", json.RawMessage("false"))
	o.set("include", json.RawMessage(`["reasoning.encrypted_content"]`))
	o.set("stream", jsonBool(s.boolDefault("stream", true) || plan))
	if t := s.get("service_tier"); t.Exists() && t.Type != gjson.Null {
		o.set("service_tier", json.RawMessage(t.Raw))
	}
	if s.boolDefault("prompt_cache_key", true) {
		o.set("prompt_cache_key", jsonString(req.SessionID))
	}
	if m := s.get("max_output_tokens"); truthy(m) && !plan {
		o.set("max_output_tokens", jsonInt(m.Int()))
	}
	return o.bytes()
}

// Headers are the request headers: JSON, the bearer token, and the session_id
// affinity header (when prompt_cache_key is on) that keeps calls on one cache.
func (p *ResponsesProvider) Headers(req *Request, token string) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if (settings{req.Config}).boolDefault("prompt_cache_key", true) {
		h["session_id"] = []string{uuidString(req.SessionID)}
	}
	return h
}

// URL is api_base + "/responses".
func (p *ResponsesProvider) URL(req *Request) string {
	return strings.TrimRight(settings{req.Config}.apiBase(), "/") + "/responses"
}

// Call implements Provider.
func (p *ResponsesProvider) Call(ctx context.Context, req *Request, sink func(Event)) (*Response, error) {
	s := settings{req.Config}
	r := &retrier{req: req, s: s}
	lastWS := false
	r.fallback = func(detail string) bool {
		if !lastWS || p.httpOnly() {
			return false
		}
		p.fallbackHTTP(sink, detail)
		return true
	}
	return r.run(ctx, func(ctx context.Context, creds Credentials, st *attemptState) (*Response, error) {
		t0 := time.Now()
		body := p.Body(req, creds.Kind == "chatgpt")
		if req.Hooks.OnSend != nil {
			req.Hooks.OnSend(body, "input")
		}
		lastWS = false
		if p.useWS(s) {
			lastWS = true
			resp, err := p.callWS(ctx, req, creds.Token, body, sink, st)
			var fb *wsFallback
			if !errors.As(err, &fb) {
				if resp != nil {
					resp.Transport = "websocket"
					resp.Latency = time.Since(t0)
				}
				return resp, err
			}
			lastWS = false
			p.fallbackHTTP(sink, fb.detail)
		}
		x := &exchange{
			client: p.Client, url: p.URL(req), header: p.Headers(req, creds.Token), body: body,
			stream: gjson.GetBytes(body, "stream").Bool(), idle: s.idleTimeout(), userAgent: req.UserAgent,
			readStream: func(sr *SSEReader) (*Response, error) {
				acc := &ResponsesStream{Sink: sink}
				for {
					ev, data, err := sr.Next()
					if err != nil {
						if errors.Is(err, io.EOF) {
							return nil, streamInterrupted("the stream ended before response.completed")
						}
						return nil, err
					}
					resp, done, ferr := acc.Feed(ev, []byte(data))
					if ferr != nil {
						return nil, ferr
					}
					if done {
						return resp, nil
					}
				}
			},
			fromJSON: func(data []byte) (*Response, error) {
				obj, err := checkJSONReply(data, func(d json.RawMessage) bool {
					r := gjson.ParseBytes(d)
					st := r.Get("status").String()
					out := r.Get("output")
					return (st == "completed" || st == "incomplete") && (!out.Exists() || out.IsArray())
				})
				if err != nil {
					return nil, err
				}
				return responsesFinal(obj, nil), nil
			},
		}
		resp, err := x.post(ctx, st)
		if resp != nil {
			resp.Transport = "http"
			resp.Latency = time.Since(t0)
		}
		return resp, err
	})
}

// ResponsesStream assembles streamed Responses events (SSE events or WebSocket
// frames) into the response a non-streamed call returns. Output items come from
// response.output_item.done (complete, encrypted reasoning included), ordered by
// output_index; response.completed / response.incomplete supply status and usage.
type ResponsesStream struct {
	Sink  func(Event) // sees every event, in order
	items []indexedItem
}

type indexedItem struct {
	index int
	item  json.RawMessage
}

// Feed takes one event. done is true with the final response; a failure event is a
// *StreamFailure; "[DONE]" before the final event is an interrupted stream.
func (a *ResponsesStream) Feed(event string, data []byte) (*Response, bool, error) {
	if string(bytes.TrimSpace(data)) == "[DONE]" {
		return nil, false, streamInterrupted("the stream ended before response.completed")
	}
	if !gjson.ValidBytes(data) {
		return nil, false, nil
	}
	d := gjson.ParseBytes(data)
	if !d.IsObject() {
		return nil, false, nil
	}
	kind := d.Get("type").String()
	if kind == "" {
		kind = event
	}
	if a.Sink != nil {
		a.Sink(Event{Kind: kind, Data: json.RawMessage(bytes.Clone(data))})
	}
	switch kind {
	case "response.output_item.done":
		if it := d.Get("item"); it.IsObject() {
			idx := len(a.items)
			if oi := d.Get("output_index"); oi.Exists() && oi.Type != gjson.Null {
				idx = int(oi.Int())
			}
			a.items = append(a.items, indexedItem{idx, json.RawMessage(it.Raw)})
		}
	case "response.completed", "response.incomplete":
		var out []json.RawMessage
		if len(a.items) > 0 {
			sort.SliceStable(a.items, func(i, j int) bool { return a.items[i].index < a.items[j].index })
			for _, it := range a.items {
				out = append(out, it.item)
			}
		}
		final := d.Get("response")
		raw := json.RawMessage("{}")
		if final.IsObject() {
			raw = json.RawMessage(final.Raw)
		}
		return responsesFinal(raw, out), true, nil
	case "response.failed":
		e := d.Get("response.error")
		errRaw := "{}"
		if e.IsObject() {
			errRaw = e.Raw
		}
		return nil, false, newStreamFailure(gjson.Get(errRaw, "code").String(), `{"error": `+errRaw+`}`)
	case "error":
		code := d.Get("code").String()
		if !truthy(d.Get("code")) {
			code = d.Get("error.code").String()
		}
		return nil, false, newStreamFailure(code, string(data))
	}
	return nil, false, nil
}

// responsesFinal normalizes a final Responses object; items, when given, replace
// its output.
func responsesFinal(obj json.RawMessage, items []json.RawMessage) *Response {
	raw := bytes.Clone(obj)
	if items != nil {
		if b, err := sjson.SetRawBytes(raw, "output", rawArray(items)); err == nil {
			raw = b
		}
	}
	r := gjson.ParseBytes(raw)
	out := json.RawMessage("[]")
	if o := r.Get("output"); o.IsArray() {
		out = json.RawMessage(o.Raw)
	}
	resp := &Response{Output: out, Raw: raw, Status: r.Get("status").String(), Model: r.Get("model").String(),
		Usage: usageOf(r.Get("usage"))}
	if inc := r.Get("incomplete_details"); inc.Exists() && inc.Type != gjson.Null {
		resp.Incomplete = json.RawMessage(inc.Raw)
	}
	if ref := r.Get("refusal"); ref.Exists() && ref.Type != gjson.Null {
		resp.Refusal = json.RawMessage(ref.Raw)
	} else {
		for _, it := range gjson.Parse(string(out)).Array() {
			if it.Get("type").String() != "message" {
				continue
			}
			for _, part := range it.Get("content").Array() {
				if part.Get("type").String() == "refusal" {
					resp.Refusal = json.RawMessage(`{"type": "refusal"}`)
				}
			}
		}
	}
	return resp
}

// usageOf reads a Responses-shaped usage object.
func usageOf(u gjson.Result) Usage {
	out := Usage{
		InputTokens:      u.Get("input_tokens").Int(),
		CachedTokens:     u.Get("input_tokens_details.cached_tokens").Int(),
		CacheWriteTokens: u.Get("input_tokens_details.cache_write_tokens").Int(),
		OutputTokens:     u.Get("output_tokens").Int(),
		ReasoningTokens:  u.Get("output_tokens_details.reasoning_tokens").Int(),
	}
	if c := u.Get("cost_usd"); c.Type == gjson.Number {
		v := c.Float()
		out.CostUSD = &v
	}
	return out
}

// pick builds an object of the listed keys of r that exist, in the listed order.
func pick(r gjson.Result, keys ...string) json.RawMessage {
	var o object
	for _, k := range keys {
		if v := r.Get(gjsonKey(k)); v.Exists() {
			o.set(k, json.RawMessage(v.Raw))
		}
	}
	return o.bytes()
}

// Digest implements Provider.
func (p *ResponsesProvider) Digest(resp *Response, keepReasoning bool) ([]json.RawMessage, []ToolCall, string) {
	var (
		kept  []json.RawMessage
		calls []ToolCall
		text  strings.Builder
	)
	for _, it := range gjson.ParseBytes(resp.Output).Array() {
		switch t := it.Get("type").String(); {
		case t == "reasoning":
			if keepReasoning && truthy(it.Get("encrypted_content")) {
				kept = append(kept, pick(it, "type", "id", "summary", "encrypted_content", "content"))
			}
		case t == "message" && it.Get("role").String() == "user": // steered in mid-turn
			kept = append(kept, json.RawMessage(it.Raw))
		case t == "message":
			var o object
			o.set("type", json.RawMessage(`"message"`))
			role := json.RawMessage(`"assistant"`)
			if r := it.Get("role"); r.Exists() {
				role = json.RawMessage(r.Raw)
			}
			o.set("role", role)
			id := json.RawMessage("null")
			if v := it.Get("id"); v.Exists() {
				id = json.RawMessage(v.Raw)
			}
			o.set("id", id)
			content := json.RawMessage("[]")
			if c := it.Get("content"); c.Exists() {
				content = json.RawMessage(c.Raw)
			}
			o.set("content", content)
			kept = append(kept, o.bytes())
			text.WriteString(partsText(it.Get("content")))
		case t == "function_call":
			kept = append(kept, pick(it, "type", "id", "call_id", "name", "arguments"))
			args := it.Get("arguments").String()
			if !truthy(it.Get("arguments")) {
				args = "{}"
			}
			calls = append(calls, ToolCall{CallID: it.Get("call_id").String(), Name: it.Get("name").String(), Arguments: args})
		default:
			kept = append(kept, json.RawMessage(it.Raw))
		}
	}
	return kept, calls, text.String()
}

// partsText joins the text of "text" / "output_text" parts, or returns a string
// content as is.
func partsText(c gjson.Result) string {
	if c.Type == gjson.String {
		return c.String()
	}
	var b strings.Builder
	for _, p := range c.Array() {
		if t := p.Get("type").String(); p.IsObject() && (t == "text" || t == "output_text") {
			b.WriteString(p.Get("text").String())
		}
	}
	return b.String()
}
