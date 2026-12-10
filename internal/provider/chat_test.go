package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/provider/golden"
	"github.com/tidwall/gjson"
)

// testdata/chat_effort.json: expected reasoning fields per (api_base, model, effort).
func TestChatEffortTable(t *testing.T) {
	raw, err := os.ReadFile("testdata/chat_effort.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := gjson.ParseBytes(raw).Array()
	if len(cases) < 1000 {
		t.Fatalf("%d cases", len(cases))
	}
	for _, c := range cases {
		host, _, slug := chatTarget(c.Get("api_base").String(), c.Get("model").String())
		var o object
		for _, f := range chatEffort(c.Get("effort"), host, slug) {
			o.set(f.k, f.v)
		}
		if ok, d := golden.EqualOrdered(o.bytes(), []byte(c.Get("want").Raw)); !ok {
			t.Errorf("%s %s %s: %s (got %s)", c.Get("api_base"), c.Get("model"), c.Get("effort").Raw, d, o.bytes())
		}
	}
}

// testdata/chat_bodies.json: expected request bodies for one transcript under
// several services (reasoning fill, Mistral ids and "Done.", OpenRouter cache
// breakpoints, request_extra, image repair, empty assistant messages, accounts).
func TestChatBodies(t *testing.T) {
	raw, err := os.ReadFile("testdata/chat_bodies.json")
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range gjson.ParseBytes(raw).Array() {
		doc, err := config.ParseDoc([]byte(c.Get("cfg").Raw))
		if err != nil {
			t.Fatal(err)
		}
		var items []json.RawMessage
		for _, it := range c.Get("items").Array() {
			items = append(items, json.RawMessage(it.Raw))
		}
		req := &Request{Items: items, Prompt: "SYS", Config: doc,
			Tools: []json.RawMessage{json.RawMessage(`{"type": "function", "name": "bash", "description": "d", "parameters": {"type": "object"}}`)}}
		got := NewChat().Body(req)
		if ok, d := golden.EqualOrdered(got, []byte(c.Get("want").Raw)); !ok {
			t.Errorf("case %d (%s): %s\n got  %s\n want %s", i, c.Get("cfg").Raw, d, golden.Pretty(got), golden.Pretty([]byte(c.Get("want").Raw)))
		}
	}
}

func chatRequest(t *testing.T, apiBase string, cfg map[string]any) *Request {
	t.Helper()
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg["api_base"] = apiBase
	if _, ok := cfg["model"]; !ok {
		cfg["model"] = "m"
	}
	raw, _ := json.Marshal(cfg)
	doc, err := config.ParseDoc(raw)
	if err != nil {
		t.Fatal(err)
	}
	return &Request{Items: []json.RawMessage{json.RawMessage(`{"role": "user", "content": "hi"}`)}, Config: doc, SessionID: testSession,
		Hooks: Hooks{Delay: func(int) time.Duration { return 0 }}}
}

func TestChatStreamAssembly(t *testing.T) {
	chunks := []string{
		`{"model": "m1", "choices": [{"index": 0, "delta": {"reasoning": "th"}}]}`,
		`{"choices": [{"index": 0, "delta": {"reasoning": "ink", "reasoning_details": [{"type": "reasoning.text", "index": 0, "text": "a"}]}}]}`,
		`{"choices": [{"index": 0, "delta": {"reasoning_details": [{"type": "reasoning.text", "index": 0, "text": "b", "signature": "s"}]}}]}`,
		`{"choices": [{"index": 0, "delta": {"tool_calls": [{"index": 1, "function": {"name": "ba", "arguments": "{\"a\""}, "extra_content": {"google": {"thought_signature": "x"}}}]}}]}`,
		`{"choices": [{"index": 0, "delta": {"tool_calls": [{"index": 1, "id": "c9", "function": {"name": "sh", "arguments": ": 1}"}, "extra_content": {"other": 1}}]}}]}`,
		`{"choices": [{"index": 0, "delta": {"tool_calls": [{"index": 0, "function": {"name": "bash", "arguments": ""}}]}}]}`,
		`{"choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 9, "completion_tokens": 3, "prompt_cache_hit_tokens": 4, "cost": 0.5}}`,
		`[DONE]`,
	}
	var events []string
	srv := newHarness(t, func(w http.ResponseWriter, r *http.Request) { sse(w, chunks...) })
	p := NewChat()
	resp, err := p.Call(context.Background(), chatRequest(t, srv.srv.URL, nil), func(e Event) { events = append(events, e.Kind) })
	if err != nil {
		t.Fatal(err)
	}
	want := `{"role": "assistant", "content": "", "tool_calls": [{"id": "call_0", "type": "function", "function": {"name": "bash", "arguments": ""}}, {"id": "c9", "type": "function", "function": {"name": "bash", "arguments": "{\"a\": 1}"}, "extra_content": {"google": {"thought_signature": "x"}, "other": 1}}], "reasoning_content": "think", "reasoning_details": [{"type": "reasoning.text", "index": 0, "text": "ab", "signature": "s"}]}`
	if ok, d := golden.EqualOrdered(resp.Output, []byte(want)); !ok {
		t.Fatalf("%s\n%s", d, resp.Output)
	}
	if resp.Model != "m1" || resp.Usage.InputTokens != 9 || resp.Usage.CachedTokens != 4 || *resp.Usage.CostUSD != 0.5 {
		t.Fatalf("%+v", resp)
	}
	if strings.Join(events, ",") != "response.reasoning_summary_part.added,response.reasoning_summary_text.delta,response.reasoning_summary_text.delta,"+
		"response.reasoning_summary_part.done,response.output_item.done,response.completed" {
		t.Fatalf("events %v", events)
	}
	items, calls, _ := p.Digest(resp, false)
	if len(calls) != 2 || calls[0].Arguments != "{}" || calls[1].CallID != "c9" || strings.Contains(string(items[0]), "reasoning") {
		t.Fatalf("calls %+v items %s", calls, items[0])
	}
}

func TestChatStreamEndsEarly(t *testing.T) {
	h := newHarness(t,
		func(w http.ResponseWriter, r *http.Request) {
			sse(w, `{"choices": [{"index": 0, "delta": {"content": "a"}}]}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			sse(w, `{"choices": [{"index": 0, "delta": {"content": "ok"}, "finish_reason": "length"}]}`, `[DONE]`)
		})
	req := chatRequest(t, h.srv.URL, nil)
	req.Hooks.OnRetry = func(RetryInfo) bool { return true }
	resp, err := NewChat().Call(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != "incomplete" || string(resp.Incomplete) != `{"reason": "length"}` || h.sc.count() != 2 {
		t.Fatalf("%+v", resp)
	}
}

func TestChatStreamError(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"error": {"message": "This model's maximum context length is 10 tokens", "code": 400}}`)
	})
	_, err := NewChat().Call(context.Background(), chatRequest(t, h.srv.URL, nil), nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 200 || !me.ContextFull() || h.sc.count() != 1 {
		t.Fatalf("err %v", err)
	}
}

func TestChatStreamOptionsFallback(t *testing.T) {
	var bodies []string
	h := newHarness(t)
	h.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if strings.Contains(string(b), "stream_options") {
			statusReply(400, `{"error": {"message": "Unrecognized request argument supplied: stream_options"}}`)(w, r)
			return
		}
		sse(w, `{"choices": [{"index": 0, "delta": {"content": "ok"}, "finish_reason": "stop"}]}`, `[DONE]`)
	})
	p := NewChat()
	req := chatRequest(t, h.srv.URL, nil)
	if _, err := p.Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 3 {
		t.Fatalf("%d requests: %v", len(bodies), bodies)
	}
}

func TestChatNonStreamAndHeaders(t *testing.T) {
	var hdr http.Header
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header.Clone()
		statusReply(200, `{"model": "x", "choices": [{"message": {"content": null, "reasoning": "r", "tool_calls": [{"id": "a", "type": "function", "function": {"name": "bash", "arguments": "{}"}}]}, "finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 2}}`)(w, r)
	}, statusReply(200, `{"choices": [{"message": {"content": "x"}}]}`), statusReply(200, `{"choices": [{"message": {"content": "x"}}]}`))
	req := chatRequest(t, h.srv.URL, map[string]any{"stream": false})
	resp, err := NewChat().Call(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"role": "assistant", "content": "", "tool_calls": [{"id": "a", "type": "function", "function": {"name": "bash", "arguments": "{}"}}], "reasoning_content": "r"}`
	if string(resp.Output) != want || hdr.Get("Content-Type") != "application/json" || hdr.Get("x-session-id") != "" {
		t.Fatalf("%s %v", resp.Output, hdr)
	}
	// a reply without finish_reason is unfinished: retried, then given up
	req.Hooks.OnRetry = func(RetryInfo) bool { return true }
	req.Config.Set("stream_max_retries", 1)
	_, err = NewChat().Call(context.Background(), req, nil)
	var me *ModelError
	if !errors.As(err, &me) || h.sc.count() != 3 {
		t.Fatalf("err %v, requests %d", err, h.sc.count())
	}
	or := chatRequest(t, "https://openrouter.ai/api/v1", nil)
	if got := NewChat().Headers(or, "k"); got.Get("x-session-id") != "01234567-89ab-cdef-0123-456789abcdef" || got.Get("Authorization") != "Bearer k" {
		t.Fatalf("%v", got)
	}
	noBase := chatRequest(t, "", nil)
	_, err = NewChat().Call(context.Background(), noBase, nil)
	if !errors.As(err, &me) || me.Status != 400 || !strings.Contains(ErrorDetail(me.Body), "needs api_base") {
		t.Fatalf("err %v", err)
	}
}
