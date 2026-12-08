package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// wsHandshakeTimeout bounds the WebSocket connect and upgrade.
const wsHandshakeTimeout = 15 * time.Second

// wsReadLimit is the largest server message accepted (a final response carries
// every output item).
const wsReadLimit = 256 << 20

// FallbackMessage is the message of the "transport_fallback" event.
const FallbackMessage = "Falling back from WebSockets to HTTPS transport."

var steerableModel = regexp.MustCompile(`^gpt-(?:[6-9]|\d{2,})(?:[.\-]|$)`)

// useWS reports whether this call goes over the WebSocket mode, where Steer adds
// text to the running response. Only for a provider marked Steerable (someone
// types into the session), never after a fallback to HTTP, and per config
// mid_turn_steering: false/"off" never, true/"on" always, "auto" (default) for the
// GPT-6 family and later at api.openai.com.
func (p *ResponsesProvider) useWS(s settings) bool {
	if !p.Steerable || p.httpOnly() {
		return false
	}
	m := s.get("mid_turn_steering")
	switch {
	case m.Type == gjson.False, m.Type == gjson.String && m.Str == "off":
		return false
	case m.Type == gjson.True, m.Type == gjson.String && m.Str == "on":
		return true
	}
	slug := strings.ToLower(s.str("model"))
	if i := strings.LastIndex(slug, "/"); i >= 0 {
		slug = slug[i+1:]
	}
	return s.host() == "api.openai.com" && steerableModel.MatchString(slug)
}

func (p *ResponsesProvider) httpOnly() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.wsOff
}

// fallbackHTTP switches this provider to HTTP SSE for good and tells the sink
// with a "transport_fallback" event ({"message","detail"}).
func (p *ResponsesProvider) fallbackHTTP(sink func(Event), detail string) {
	p.mu.Lock()
	p.wsOff = true
	p.mu.Unlock()
	if sink != nil {
		var o object
		o.set("message", jsonString(FallbackMessage))
		o.set("detail", jsonString(clip(detail, 2000)))
		sink(Event{Kind: "transport_fallback", Data: o.bytes()})
	}
}

// Steer implements Provider. While a WebSocket call is in flight, text goes out as
// response.steer (queued until the response has an id); the service ends the
// response at its current item and continues in a new one that has the text. A
// nil error means the text was taken; it was used only if it appears in the
// final Response.Steered (a response ending in a tool call is not continued).
// ErrUnsupported: no steerable call is in flight, or the text could not be sent.
func (p *ResponsesProvider) Steer(ctx context.Context, text string) error {
	p.mu.Lock()
	c := p.active
	p.mu.Unlock()
	if c == nil {
		return ErrUnsupported
	}
	return c.steer(ctx, text)
}

// wsFallback is a WebSocket failure that HTTP SSE may get past (the upgrade was
// refused, or the connection could not be made).
type wsFallback struct{ detail string }

func (e *wsFallback) Error() string { return e.detail }

// wsCall is one WebSocket model call: a chain of responses joined by steers.
type wsCall struct {
	conn     *websocket.Conn
	mu       sync.Mutex
	current  string // id of the response under way; "" before response.created
	pending  []string
	accepted []string
	early    []string
	open     bool
}

func (c *wsCall) steer(ctx context.Context, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.open {
		return ErrUnsupported
	}
	if c.current == "" {
		c.early = append(c.early, text)
		return nil
	}
	return c.sendSteer(ctx, text)
}

// sendSteer sends one response.steer; c.mu is held.
func (c *wsCall) sendSteer(ctx context.Context, text string) error {
	var o object
	o.set("type", jsonString("response.steer"))
	o.set("previous_response_id", jsonString(c.current))
	o.set("input", jsonString(text))
	wctx, cancel := context.WithTimeout(ctx, wsHandshakeTimeout)
	defer cancel()
	if err := c.conn.Write(wctx, websocket.MessageText, o.bytes()); err != nil {
		return fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	c.pending = append(c.pending, text)
	return nil
}

// wsURL is the WebSocket form of an http(s) URL.
func wsURL(u string) string {
	if strings.HasPrefix(u, "http") {
		return "ws" + u[len("http"):]
	}
	return u
}

// WSRequest is the response.create message for a Responses body: the body without
// "stream" and "background", plus "type":"response.create".
func WSRequest(body []byte) []byte {
	out := bytes.Clone(body)
	for _, k := range []string{"stream", "background"} {
		if b, err := sjson.DeleteBytes(out, k); err == nil {
			out = b
		}
	}
	if b, err := sjson.SetBytes(out, "type", "response.create"); err == nil {
		out = b
	}
	return out
}

// callWS makes one call over the WebSocket mode. Errors: *wsFallback (switch to
// HTTP), *HTTPError (an upgrade refused with 401, 429 or 5xx), *StreamFailure, an
// ErrStreamInterrupted error (the socket broke or went quiet), or ctx.Err().
func (p *ResponsesProvider) callWS(ctx context.Context, req *Request, token string, body []byte, sink func(Event), st *attemptState) (*Response, error) {
	s := settings{req.Config}
	header := p.Headers(req, token)
	ua := req.UserAgent
	if ua == "" {
		ua = "freehand"
	}
	header.Set("User-Agent", ua)
	client := p.Client
	if client == nil {
		client = DefaultClient
	}
	idle := s.idleTimeout()
	dctx, dcancel := context.WithTimeout(ctx, min(idle, wsHandshakeTimeout))
	conn, hresp, err := websocket.Dial(dctx, wsURL(p.URL(req)), &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: header, CompressionMode: websocket.CompressionDisabled})
	dcancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if hresp != nil && hresp.StatusCode != http.StatusSwitchingProtocols && hresp.StatusCode != 0 {
			var data []byte
			if hresp.Body != nil {
				data, _ = io.ReadAll(hresp.Body)
			}
			code := hresp.StatusCode
			if code == 401 || code == 429 || code >= 500 {
				return nil, &HTTPError{Status: code, Body: decodeUTF8(data), RetryAfter: retryAfter(hresp.Header, time.Now())}
			}
			return nil, &wsFallback{fmt.Sprintf("WebSocket mode refused (HTTP %d).", code)}
		}
		return nil, &wsFallback{fmt.Sprintf("WebSocket connection failed (%s).", innerError(err))}
	}
	conn.SetReadLimit(wsReadLimit)
	st.started = true
	c := &wsCall{conn: conn, open: true}
	p.mu.Lock()
	p.active = c // before the request: a steer sent at once is not lost
	p.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.open = false
		c.mu.Unlock()
		p.mu.Lock()
		if p.active == c {
			p.active = nil
		}
		p.mu.Unlock()
		conn.Close(websocket.StatusNormalClosure, "")
	}()
	if err := conn.Write(ctx, websocket.MessageText, WSRequest(body)); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, streamInterrupted("the WebSocket closed before the response finished (" + err.Error() + ")")
	}
	return c.read(ctx, idle, sink)
}

// read takes frames until the chain of responses is over.
func (c *wsCall) read(ctx context.Context, idle time.Duration, sink func(Event)) (*Response, error) {
	var (
		output   []json.RawMessage
		consumed []string
		usage    Usage
		last     *Response
		acc      = &ResponsesStream{Sink: sink}
	)
	streaming := true
	for {
		rctx, cancel := context.WithTimeout(ctx, idle)
		typ, data, err := c.conn.Read(rctx)
		expired := rctx.Err() != nil && ctx.Err() == nil
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if expired {
				return nil, streamInterrupted("the service did not answer in time")
			}
			return nil, streamInterrupted("the WebSocket closed before the response finished (" + err.Error() + ")")
		}
		if typ != websocket.MessageText {
			continue
		}
		d := gjson.ParseBytes(data)
		if !gjson.ValidBytes(data) || !d.IsObject() {
			continue
		}
		kind := d.Get("type").String()
		ended := false
		switch kind {
		case "response.steer.accepted":
			c.mu.Lock()
			if len(c.pending) > 0 {
				c.accepted = append(c.accepted, c.pending[0])
				c.pending = c.pending[1:]
			}
			c.mu.Unlock()
		case "response.steer.failed":
			c.mu.Lock()
			if len(c.pending) > 0 {
				c.pending = c.pending[1:]
			}
			c.mu.Unlock()
		default:
			if kind == "response.created" {
				c.mu.Lock()
				if c.current != "" { // a continuation: it carries what was steered in
					for _, t := range c.accepted {
						output = append(output, userText(t))
					}
					consumed = append(consumed, c.accepted...)
					c.accepted = nil
				}
				c.current = d.Get("response.id").String()
				early := c.early
				c.early = nil
				for _, t := range early {
					_ = c.sendSteer(ctx, t) // not sent: the caller keeps it (absent from Steered)
				}
				c.mu.Unlock()
				acc, streaming = &ResponsesStream{Sink: sink}, true
			}
			resp, done, ferr := acc.Feed(kind, data)
			if ferr != nil {
				return nil, ferr
			}
			if done {
				for _, it := range gjson.ParseBytes(resp.Output).Array() {
					output = append(output, json.RawMessage(it.Raw))
				}
				addUsage(&usage, resp.Usage)
				last, streaming, ended = resp, false, true
			}
		}
		if !streaming && (ended || strings.HasPrefix(kind, "response.steer.")) {
			c.mu.Lock()
			stop := hasFunctionCall(last.Output) || (len(c.pending) == 0 && len(c.accepted) == 0)
			if stop {
				c.current, c.open = "", false // what is left stays with the caller
			}
			c.mu.Unlock()
			if stop {
				break
			}
		}
	}
	out := responsesFinal(last.Raw, output)
	out.Usage = usage
	out.Steered = consumed
	return out, nil
}

// userText is a user message item holding text.
func userText(text string) json.RawMessage {
	var part object
	part.set("type", jsonString("input_text"))
	part.set("text", jsonString(text))
	var o object
	o.set("type", jsonString("message"))
	o.set("role", jsonString("user"))
	o.set("content", rawArray([]json.RawMessage{part.bytes()}))
	return o.bytes()
}

func hasFunctionCall(output json.RawMessage) bool {
	for _, it := range gjson.ParseBytes(output).Array() {
		if it.Get("type").String() == "function_call" {
			return true
		}
	}
	return false
}

// addUsage adds the usage of one response of a chain to the total.
func addUsage(t *Usage, u Usage) {
	t.InputTokens += u.InputTokens
	t.CachedTokens += u.CachedTokens
	t.CacheWriteTokens += u.CacheWriteTokens
	t.OutputTokens += u.OutputTokens
	t.ReasoningTokens += u.ReasoningTokens
	if u.CostUSD != nil {
		v := *u.CostUSD
		if t.CostUSD != nil {
			v += *t.CostUSD
		}
		t.CostUSD = &v
	}
}
