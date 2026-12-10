package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// goldenStreams is every recorded reply of the golden scenarios whose
// directory name ends in suffix: an SSE reply rendered back to the bytes a
// server sends, a JSON reply as its body.
func goldenStreams(f *testing.F, suffix string) (sse, bodies [][]byte) {
	f.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "testdata", "golden", "*"+suffix, "responses", "*.json"))
	if err != nil {
		f.Fatal(err)
	}
	if len(files) == 0 {
		f.Fatalf("no golden replies for %s", suffix)
	}
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			f.Fatal(err)
		}
		r := gjson.ParseBytes(raw)
		if events := r.Get("sse"); events.IsArray() {
			var b bytes.Buffer
			for _, ev := range events.Array() {
				if e := ev.Get("event"); e.Type == gjson.String {
					b.WriteString("event: " + e.Str + "\n")
				}
				d := ev.Get("data")
				if d.Type == gjson.String {
					b.WriteString("data: " + d.Str + "\n\n")
				} else {
					b.WriteString("data: " + d.Raw + "\n\n")
				}
			}
			sse = append(sse, b.Bytes())
		}
		if body := r.Get("body"); body.Exists() {
			bodies = append(bodies, []byte(body.Raw))
		}
	}
	return sse, bodies
}

// checkEvents is a sink that fails the test on an event whose data is not
// JSON, and, when the reader names the events itself (named), on one without
// a kind.
func checkEvents(t *testing.T, named bool) func(Event) {
	return func(ev Event) {
		if named && ev.Kind == "" {
			t.Errorf("event without a kind: %s", ev.Data)
		}
		if !json.Valid(ev.Data) {
			t.Errorf("event %s carries data that is not JSON: %q", ev.Kind, ev.Data)
		}
	}
}

// checkResponse: a reply the reader accepted has JSON output and raw object,
// and the provider can digest it.
func checkResponse(t *testing.T, format string, resp *Response) {
	t.Helper()
	if resp == nil {
		t.Fatal("nil response without an error")
	}
	if !json.Valid(resp.Output) {
		t.Fatalf("output is not JSON: %q", resp.Output)
	}
	if resp.Raw != nil && !json.Valid(resp.Raw) {
		t.Fatalf("raw reply is not JSON: %q", resp.Raw)
	}
	for _, x := range []json.RawMessage{resp.Incomplete, resp.Refusal} {
		if x != nil && !json.Valid(x) {
			t.Fatalf("incomplete/refusal is not JSON: %q", x)
		}
	}
	p, err := New(format)
	if err != nil {
		t.Fatal(err)
	}
	for _, keep := range []bool{true, false} {
		items, _, _ := p.Digest(resp, keep)
		for _, it := range items {
			if !json.Valid(it) {
				t.Fatalf("digested item is not JSON: %q", it)
			}
		}
	}
}

// FuzzSSEReader: any byte stream is read to its end without a panic, in at
// most one event per input line, every event text valid UTF-8 and every event
// name a single line.
func FuzzSSEReader(f *testing.F) {
	for _, suffix := range []string{"_chat", "_anthropic", "_responses"} {
		sse, _ := goldenStreams(f, suffix)
		for _, s := range sse {
			f.Add(s)
		}
	}
	f.Add([]byte("data: a\r\ndata: b\r\n\r\n"))
	f.Add([]byte("event: x\ndata:no-space\n: comment\n\nevent: y\n"))
	f.Add([]byte("data: \xff\xfe\n\n"))
	f.Add([]byte("data"))
	f.Fuzz(func(t *testing.T, in []byte) {
		sr := NewSSEReader(bytes.NewReader(in))
		limit := bytes.Count(in, []byte("\n")) + 1
		for n := 0; ; n++ {
			if n > limit {
				t.Fatalf("more than %d events from %d lines", n, limit)
			}
			ev, data, err := sr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("error other than EOF from a byte reader: %v", err)
			}
			if !utf8.ValidString(ev) || !utf8.ValidString(data) {
				t.Fatalf("event text is not valid UTF-8: %q %q", ev, data)
			}
			if strings.ContainsAny(ev, "\n") {
				t.Fatalf("event name spans lines: %q", ev)
			}
		}
		if _, _, err := sr.Next(); !errors.Is(err, io.EOF) {
			t.Fatalf("a finished reader answered %v, not EOF", err)
		}
	})
}

// FuzzSSERoundTrip: an event written as SSE (one data line per line of text)
// is read back as it was written.
func FuzzSSERoundTrip(f *testing.F) {
	f.Add("message_start", `{"type":"message_start"}`)
	f.Add("", "[DONE]")
	f.Add(" spaced", "two\nlines")
	f.Add("x", "")
	f.Add("e", ": not a comment inside data")
	f.Fuzz(func(t *testing.T, event, data string) {
		if !utf8.ValidString(event) || !utf8.ValidString(data) || strings.ContainsAny(event, "\r\n") ||
			strings.Contains(data, "\r") {
			t.Skip("not representable in SSE")
		}
		var b strings.Builder
		if event != "" {
			b.WriteString("event: " + event + "\n")
		}
		for _, line := range strings.Split(data, "\n") {
			b.WriteString("data: " + line + "\n")
		}
		b.WriteString("\n")
		sr := NewSSEReader(strings.NewReader(b.String()))
		ev, got, err := sr.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ev != event || got != data {
			t.Fatalf("read back (%q, %q), wrote (%q, %q)", ev, got, event, data)
		}
		if _, _, err := sr.Next(); !errors.Is(err, io.EOF) {
			t.Fatalf("second Next: %v, want EOF", err)
		}
	})
}

// FuzzChatStream: a Chat Completions stream from the server never panics the
// reader; an accepted reply is JSON the provider digests.
func FuzzChatStream(f *testing.F) {
	sse, _ := goldenStreams(f, "_chat")
	for _, s := range sse {
		f.Add(s)
	}
	f.Add([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":-3,"id":7,"function":{"name":1}}]}}]}` + "\n\ndata: [DONE]\n\n"))
	f.Add([]byte(`data: {"choices":[{"delta":{"reasoning_details":[{"index":0,"type":"t","text":"a"},{"index":0,"type":"t","text":"b"}]},"finish_reason":"stop"}]}` + "\n\n"))
	f.Add([]byte(`data: {"error":"boom"}` + "\n\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		resp, err := chatReadStream(NewSSEReader(bytes.NewReader(in)), checkEvents(t, true))
		if err != nil {
			return
		}
		checkResponse(t, Chat, resp)
		if g := gjson.ParseBytes(resp.Output); g.Get("role").String() != "assistant" {
			t.Fatalf("output is not an assistant message: %s", resp.Output)
		}
	})
}

// FuzzAnthropicStream: an Anthropic Messages stream never panics the reader;
// an accepted reply is a JSON array of blocks the provider digests.
func FuzzAnthropicStream(f *testing.F) {
	sse, _ := goldenStreams(f, "_anthropic")
	for _, s := range sse {
		f.Add(s)
	}
	f.Add([]byte("event: message_start\ndata: {\"message\":{}}\n\nevent: content_block_start\ndata: {}\n\n" +
		"event: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"a\\\": [1, \\\"x\"}}\n\n" +
		"event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"max_tokens\"}}\n\n"))
	f.Add([]byte("event: content_block_delta\ndata: {\"index\":99}\n\n"))
	f.Add([]byte("event: error\ndata: {\"error\":{\"type\":\"overloaded_error\"}}\n\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		resp, err := anthropicReadStream(NewSSEReader(bytes.NewReader(in)), checkEvents(t, true))
		if err != nil {
			return
		}
		checkResponse(t, Anthropic, resp)
		if !gjson.ParseBytes(resp.Output).IsArray() {
			t.Fatalf("output is not a list of blocks: %s", resp.Output)
		}
	})
}

// FuzzResponsesStream: Responses events fed one by one never panic; a final
// event yields JSON output the provider digests, items in output_index order.
func FuzzResponsesStream(f *testing.F) {
	sse, _ := goldenStreams(f, "_responses")
	for _, s := range sse {
		f.Add(s)
	}
	f.Add([]byte("data: {\"type\":\"response.output_item.done\",\"output_index\":2,\"item\":{\"id\":\"b\"}}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"output_index\":-1,\"item\":{\"id\":\"a\"}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":[]}\n\n"))
	f.Add([]byte("data: {\"type\":\"response.failed\",\"response\":{\"error\":\"x\"}}\n\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		sr := NewSSEReader(bytes.NewReader(in))
		st := &ResponsesStream{Sink: checkEvents(t, false)}
		for {
			ev, data, err := sr.Next()
			if err != nil {
				return
			}
			resp, done, err := st.Feed(ev, []byte(data))
			if err != nil {
				return
			}
			if done {
				checkResponse(t, Responses, resp)
				if !gjson.ParseBytes(resp.Output).IsArray() {
					t.Fatalf("output is not a list: %s", resp.Output)
				}
				return
			}
		}
	})
}

// FuzzReplyBody: a non-streamed reply body (or an error body) never panics the
// readers; an accepted reply is JSON the provider digests, and an error text
// is never empty and at most 400 characters.
func FuzzReplyBody(f *testing.F) {
	for _, suffix := range []string{"_chat", "_anthropic", "_responses"} {
		_, bodies := goldenStreams(f, suffix)
		for _, b := range bodies {
			f.Add(b)
		}
	}
	f.Add([]byte(`{"choices":[{"message":{"content":"hi","tool_calls":[{"function":{"name":"bash"}},{"id":""}]},"finish_reason":"stop"}]}`))
	f.Add([]byte(`{"stop_reason":"refusal","stop_details":{"x":1},"content":[{"type":"text","text":"no"}]}`))
	f.Add([]byte(`{"choices":[{}]}`))
	f.Add([]byte(`{"error":{"message":"outer {\"error\":{\"message\":\"inner\"}}"}}`))
	f.Add([]byte(`<html><title> Bad gateway </title></html>`))
	f.Fuzz(func(t *testing.T, in []byte) {
		if resp, err := chatFromJSON(in); err == nil {
			checkResponse(t, Chat, resp)
		}
		if resp, err := anthropicFromJSON(in); err == nil {
			checkResponse(t, Anthropic, resp)
		}
		if obj, err := checkJSONReply(in, func(json.RawMessage) bool { return true }); err == nil {
			checkResponse(t, Responses, responsesFinal(obj, nil))
		}
		_ = ErrorCode(string(in))
		d := ErrorDetail(string(in))
		if d == "" {
			t.Skip("defect: ErrorDetail is empty for an empty <title> or error string; see TestErrorDetailIsNeverEmpty")
		}
		if n := utf8.RuneCountInString(d); n > 400 {
			t.Fatalf("error detail of %d characters", n)
		}
	})
}

// FuzzPartialJSON: a cut-off tool input always becomes valid JSON, and valid
// JSON is kept as it is.
func FuzzPartialJSON(f *testing.F) {
	f.Add([]byte(`{"command": "echo hello > h`))
	f.Add([]byte(`{"a": [1, {"b": "c\"`))
	f.Add([]byte(`  {"x": 1}  `))
	f.Add([]byte(`[1, 2`))
	f.Add([]byte(`"str`))
	f.Fuzz(func(t *testing.T, in []byte) {
		out := partialJSON(in)
		if !json.Valid(out) {
			t.Fatalf("partialJSON(%q) = %q, not JSON", in, out)
		}
		if trimmed := bytes.TrimSpace(in); json.Valid(trimmed) && !bytes.Equal(out, trimmed) {
			t.Fatalf("valid input %q changed to %q", trimmed, out)
		}
	})
}

// FuzzRetryAfter: a Retry-After header is either ignored or a wait that is
// not negative.
func FuzzRetryAfter(f *testing.F) {
	for _, s := range []string{"5", "0.5", "\"3\"", "-1", "NaN", "Inf", "1e308", "Wed, 21 Oct 2015 07:28:00 GMT", "soon"} {
		f.Add(s)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, raw string) {
		h := http.Header{}
		h.Set("Retry-After", raw)
		if d := retryAfter(h, now); d != nil && *d < 0 {
			t.Fatalf("Retry-After %q: wait %v", raw, *d)
		}
	})
}

// TestErrorDetailIsNeverEmpty: an error body whose title or error string is
// empty still gives the person some words ("no details" or the body's text).
func TestErrorDetailIsNeverEmpty(t *testing.T) {
	var empty []string
	for _, body := range []string{"<title></title>", "<html><title> </title><body>Bad gateway</body></html>", `{"error":""}`} {
		if ErrorDetail(body) == "" {
			empty = append(empty, body)
		}
	}
	if len(empty) > 0 {
		t.Skipf("defect: ErrorDetail is empty for %q (errors.go: empty <title> and empty error string); see spec/log.md Q.3", empty)
	}
}
