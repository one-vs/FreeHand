package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/tidwall/gjson"
)

// anthCall is one request the fake Messages endpoint received.
type anthCall struct {
	URL    string // path?query
	Header http.Header
	Body   []byte
}

// anthServer answers each request with the next handler and records it.
type anthServer struct {
	*httptest.Server
	mu       sync.Mutex
	handlers []http.HandlerFunc
	calls    []anthCall
}

func newAnthServer(t *testing.T, handlers ...http.HandlerFunc) *anthServer {
	s := &anthServer{handlers: handlers}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		i := len(s.calls)
		s.calls = append(s.calls, anthCall{URL: r.URL.RequestURI(), Header: r.Header.Clone(), Body: body})
		s.mu.Unlock()
		if i >= len(s.handlers) {
			http.Error(w, "script exhausted", http.StatusTeapot)
			return
		}
		s.handlers[i](w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *anthServer) received() []anthCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]anthCall(nil), s.calls...)
}

// anthSSE writes named events; each event is (name, data).
func anthSSE(events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for i := 0; i+1 < len(events); i += 2 {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", events[i], events[i+1])
			w.(http.Flusher).Flush()
		}
	}
}

func anthStatus(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const (
	anthStart = `{"type": "message_start", "message": {"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5", "content": [], "stop_reason": null, "usage": {"input_tokens": 10, "cache_creation_input_tokens": 5, "cache_read_input_tokens": 85, "output_tokens": 1}}}`
	anthText  = `{"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}`
	anthDelta = `{"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "hi"}}`
	anthStop0 = `{"type": "content_block_stop", "index": 0}`
	anthEnd   = `{"type": "message_delta", "delta": {"stop_reason": "end_turn", "stop_sequence": null}, "usage": {"output_tokens": 7}}`
	anthDone  = `{"type": "message_stop"}`
)

// anthOK is a complete one-text-block reply, with a ping in it.
var anthOK = anthSSE("message_start", anthStart, "ping", `{"type": "ping"}`, "content_block_start", anthText,
	"content_block_delta", anthDelta, "content_block_stop", anthStop0, "message_delta", anthEnd, "message_stop", anthDone)

type anthRetries struct {
	mu   sync.Mutex
	list []RetryInfo
}

func anthRequest(t *testing.T, cfg map[string]any, items ...string) (*Request, *anthRetries) {
	t.Helper()
	if _, ok := cfg["model"]; !ok {
		cfg["model"] = "claude-opus-5-5"
	}
	raw, _ := json.Marshal(cfg)
	doc, err := config.ParseDoc(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 {
		items = []string{`{"role": "user", "content": [{"type": "text", "text": "hi"}]}`}
	}
	var its []json.RawMessage
	for _, it := range items {
		its = append(its, json.RawMessage(it))
	}
	rec := &anthRetries{}
	return &Request{Items: its, Prompt: "sys", Config: doc, SessionID: testSession, UserAgent: "freehand/test",
		Tools: []json.RawMessage{json.RawMessage(`{"type": "function", "name": "bash", "description": "d", "parameters": {"type": "object"}}`)},
		Hooks: Hooks{
			Credentials: func(context.Context, bool) (Credentials, error) {
				return Credentials{Token: "sk-ant-test", Kind: "api_key"}, nil
			},
			OnRetry: func(r RetryInfo) bool {
				rec.mu.Lock()
				rec.list = append(rec.list, r)
				rec.mu.Unlock()
				return true
			},
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
			Delay: func(int) time.Duration { return time.Second },
		}}, rec
}

func (r *anthRetries) layers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, x := range r.list {
		out = append(out, fmt.Sprintf("%s:%d", x.Layer, x.Status))
	}
	return out
}

func TestAnthropicDirectRequest(t *testing.T) {
	srv := newAnthServer(t, anthOK)
	req, _ := anthRequest(t, map[string]any{"api_base": srv.URL + "/gw/"})
	var events []string
	resp, err := NewAnthropic().Call(context.Background(), req, func(e Event) { events = append(events, e.Kind) })
	if err != nil {
		t.Fatal(err)
	}
	c := srv.received()[0]
	if c.URL != "/gw/v1/messages?beta=true" {
		t.Errorf("url %q", c.URL)
	}
	want := map[string]string{"Accept": "application/json", "Content-Type": "application/json", "X-Api-Key": "sk-ant-test",
		"Anthropic-Version": "2023-06-01", "User-Agent": "freehand/test", "Authorization": "", "Anthropic-Beta": ""}
	for k, v := range want {
		if got := c.Header.Get(k); got != v {
			t.Errorf("header %s = %q, want %q", k, got, v)
		}
	}
	b := gjson.ParseBytes(c.Body)
	var keys []string
	b.ForEach(func(k, _ gjson.Result) bool { keys = append(keys, k.String()); return true })
	if strings.Join(keys, ",") != "max_tokens,messages,model,cache_control,output_config,system,thinking,tools,stream" {
		t.Errorf("body keys %v", keys)
	}
	if b.Get("max_tokens").Int() != 128000 || b.Get("output_config.effort").String() != "medium" ||
		b.Get("tools.0.input_schema.type").String() != "object" || !b.Get("tools.0.eager_input_streaming").Bool() {
		t.Errorf("body %s", c.Body)
	}
	u := resp.Usage
	if u.InputTokens != 100 || u.CachedTokens != 85 || u.CacheWriteTokens != 5 || u.OutputTokens != 7 || resp.Status != "completed" {
		t.Errorf("usage %+v status %s", u, resp.Status)
	}
	if strings.Join(events, " ") != "response.output_text.delta response.output_item.done response.completed" {
		t.Errorf("events %v", events)
	}
	items, calls, reply := NewAnthropic().Digest(resp, true)
	if len(items) != 1 || string(items[0]) != `{"role": "assistant", "content": [{"text": "hi", "type": "text"}]}` ||
		len(calls) != 0 || reply != "hi" {
		t.Errorf("digest %s %v %q", items, calls, reply)
	}
}

func TestAnthropicVertex(t *testing.T) {
	srv := newAnthServer(t, anthOK)
	req, _ := anthRequest(t, map[string]any{"api_base": srv.URL + "/v1/projects/proj-1/locations/global", "auth": "google"})
	var forced []bool
	req.Hooks.Credentials = func(_ context.Context, force bool) (Credentials, error) {
		forced = append(forced, force)
		return Credentials{Token: "ya29.google", Kind: "google"}, nil
	}
	if _, err := NewAnthropic().Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	c := srv.received()[0]
	if c.URL != "/v1/projects/proj-1/locations/global/publishers/anthropic/models/claude-opus-5-5:streamRawPredict" {
		t.Errorf("url %q", c.URL)
	}
	if c.Header.Get("Authorization") != "Bearer ya29.google" || c.Header.Get("X-Api-Key") != "" ||
		c.Header.Get("Anthropic-Version") != "" {
		t.Errorf("headers %v", c.Header)
	}
	b := gjson.ParseBytes(c.Body)
	var keys []string
	b.ForEach(func(k, _ gjson.Result) bool { keys = append(keys, k.String()); return true })
	if strings.Join(keys, ",") != "max_tokens,messages,cache_control,output_config,system,thinking,tools,stream,anthropic_version" ||
		b.Get("anthropic_version").String() != VertexVersion {
		t.Errorf("vertex body %s", c.Body)
	}

	// a 401 refreshes the Google token once
	srv2 := newAnthServer(t, anthStatus(401, `{"type": "error", "error": {"type": "authentication_error", "message": "expired"}}`), anthOK)
	req2, _ := anthRequest(t, map[string]any{"api_base": srv2.URL + "/v1/projects/p/locations/us-east5", "auth": "google"})
	forced = nil
	req2.Hooks.Credentials = req.Hooks.Credentials
	if _, err := NewAnthropic().Call(context.Background(), req2, nil); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(forced, []bool{false, true}) {
		t.Errorf("credential requests %v", forced)
	}

	// google sign-in with an address that is not a Vertex location: no request
	srv3 := newAnthServer(t)
	req3, _ := anthRequest(t, map[string]any{"api_base": srv3.URL, "auth": "google"})
	req3.Hooks.Credentials = req.Hooks.Credentials
	_, err := NewAnthropic().Call(context.Background(), req3, nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 400 || !strings.Contains(me.Body, "not a Vertex AI address") || len(srv3.received()) != 0 {
		t.Errorf("err %v", err)
	}
}

func TestAnthropicNoKey(t *testing.T) {
	srv := newAnthServer(t)
	req, _ := anthRequest(t, map[string]any{"api_base": srv.URL, "api_key_env": "MY_KEY"})
	req.Hooks.Credentials = nil
	_, err := NewAnthropic().Call(context.Background(), req, nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 401 || me.Code != "authentication_error" || !strings.Contains(me.Body, "set MY_KEY") {
		t.Errorf("err %v", err)
	}
	if len(srv.received()) != 0 {
		t.Error("a request went out without a key")
	}
}

func msgs(specs ...string) []json.RawMessage {
	var out []json.RawMessage
	for _, s := range specs {
		out = append(out, json.RawMessage(s))
	}
	return out
}

const (
	cU      = `{"role": "user", "content": [{"type": "text", "text": "u"}]}`
	cA      = `{"role": "assistant", "content": [{"type": "text", "text": "a"}]}`
	cThink  = `{"role": "assistant", "content": [{"type": "text", "text": "a"}, {"type": "thinking", "thinking": "t", "signature": "s"}]}`
	cEmpty  = `{"role": "user", "content": [{"type": "text", "text": ""}]}`
	cMarked = `{"role": "user", "content": [{"type": "text", "text": "u", "cache_control": {"type": "ephemeral"}}]}`
	cSys    = `{"role": "system", "content": "note"}`
	cString = `{"role": "user", "content": "plain"}`
)

func TestCachePointsTable(t *testing.T) {
	cases := []struct {
		name string
		ends []int
		msgs []json.RawMessage
		want []int
	}{
		{"no earlier requests", nil, msgs(cU, cA, cU), nil},
		{"one end", []int{1}, msgs(cU, cA, cU), []int{0}},
		{"three ends", []int{1, 3, 5}, msgs(cU, cA, cU, cA, cU, cA, cU), []int{0, 2, 4}},
		{"duplicates and order", []int{3, 1, 3}, msgs(cU, cA, cU, cA, cU), []int{0, 2}},
		{"the final message is left to the automatic breakpoint", []int{3}, msgs(cU, cA, cU), []int{1}},
		{"end past the list", []int{9}, msgs(cU, cA, cU, cA), []int{2}},
		{"thinking last block moves back", []int{2}, msgs(cU, cThink, cU), []int{0}},
		{"empty text moves back", []int{2}, msgs(cU, cEmpty, cU), []int{0}},
		{"system and string content are skipped", []int{3}, msgs(cU, cString, cSys, cU), []int{0}},
		{"nothing cacheable", []int{2}, msgs(cSys, cString, cU), nil},
		{"same point twice", []int{2, 3}, msgs(cU, cThink, cThink, cU), []int{0}},
		{"existing breakpoints count against the limit", []int{1, 3, 5}, msgs(cMarked, cA, cU, cA, cU, cA, cU), []int{2, 4}},
		{"already marked block is not cacheable", []int{1}, msgs(cMarked, cA), nil},
		{"limit reached by the transcript", []int{1, 3}, msgs(cMarked, cMarked, cMarked, cU, cA), nil},
	}
	for _, c := range cases {
		if got := CachePoints(c.ends, c.msgs); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	marked := markCachePoints(msgs(cU, cA), []int{0})
	if gjson.GetBytes(marked[0], "content.0.cache_control.type").String() != "ephemeral" {
		t.Errorf("marked %s", marked[0])
	}
	if gjson.GetBytes(marked[1], "content.0.cache_control").Exists() {
		t.Error("unmarked message changed")
	}
}

func TestAnthropicCacheFollowsRequests(t *testing.T) {
	srv := newAnthServer(t, anthOK, anthOK, anthOK, anthOK, anthOK)
	p := NewAnthropic()
	items := []string{cU}
	for range 4 {
		req, _ := anthRequest(t, map[string]any{"api_base": srv.URL}, items...)
		if _, err := p.Call(context.Background(), req, nil); err != nil {
			t.Fatal(err)
		}
		items = append(items, cA, cU)
	}
	var got []string
	for _, c := range srv.received() {
		var pts []string
		for i, m := range gjson.GetBytes(c.Body, "messages").Array() {
			blocks := m.Get("content").Array()
			if blocks[len(blocks)-1].Get("cache_control").Exists() {
				pts = append(pts, fmt.Sprint(i))
			}
		}
		got = append(got, strings.Join(pts, ","))
	}
	// request k (1-based) sent 2k-1 messages; the last three requests' ends are marked
	if want := []string{"", "0", "0,2", "0,2,4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("breakpoints per request %q, want %q", got, want)
	}
	p.ResetCachePoints()
	req, _ := anthRequest(t, map[string]any{"api_base": srv.URL}, cU, cA, cU)
	if _, err := p.Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(srv.received()[4].Body), "cache_control") != 1 {
		t.Errorf("after reset only the top-level breakpoint is expected: %s", srv.received()[4].Body)
	}
}

func TestAnthropicBodyOptions(t *testing.T) {
	p := NewAnthropic()
	cases := []struct {
		cfg  map[string]any
		want map[string]string
	}{
		{map[string]any{"reasoning_effort": "none"}, map[string]string{"thinking": `{"type": "disabled"}`, "output_config": ""}},
		{map[string]any{"reasoning_effort": "high", "reasoning_summary": "auto"},
			map[string]string{"thinking": `{"type": "adaptive", "display": "summarized"}`, "output_config": `{"effort": "high"}`}},
		{map[string]any{"model": "claude-sonnet-4-5-20250929"},
			map[string]string{"thinking": "", "output_config": "", "max_tokens": "64000"}},
		{map[string]any{"max_output_tokens": 1000, "parallel_tool_calls": false},
			map[string]string{"max_tokens": "1000", "tool_choice": `{"type": "auto", "disable_parallel_tool_use": true}`}},
		{map[string]any{"model": "gw-claude-opus-5-5", "accounts": map[string]any{"gw-": "team"}},
			map[string]string{"model": `"gw/claude-opus-5-5@team"`}},
	}
	for i, c := range cases {
		req, _ := anthRequest(t, c.cfg)
		body, _ := p.Body(req, nil)
		for k, v := range c.want {
			if got := gjson.GetBytes(body, k).Raw; got != v {
				t.Errorf("case %d: %s = %s, want %s", i, k, got, v)
			}
		}
	}

	// what goes out: dropped blocks/messages, system messages as user text where needed
	req, _ := anthRequest(t, map[string]any{"model": "claude-opus-5-5"},
		`{"role": "user", "content": [{"type": "text", "text": "q"}]}`,
		`{"role": "assistant", "content": [{"type": "thinking", "thinking": "cut", "signature": ""}, {"type": "text", "text": ""}]}`,
		`{"role": "system", "content": "mid"}`,
		`{"role": "user", "content": ""}`,
		`{"role": "assistant", "content": [{"type": "redacted_thinking", "data": "x"}, {"type": "text", "text": "a"}]}`,
		`{"role": "user", "content": [{"type": "text", "text": "r"}]}`,
		`{"role": "system", "content": "last"}`)
	body, n := p.Body(req, nil)
	var roles []string
	for _, m := range gjson.GetBytes(body, "messages").Array() {
		roles = append(roles, m.Get("role").String())
	}
	if n != 5 || strings.Join(roles, ",") != "user,system,assistant,user,system" {
		t.Errorf("messages %s", gjson.GetBytes(body, "messages").Raw)
	}
	req.Config, _ = config.ParseDoc([]byte(`{"model": "claude-opus-4-1"}`))
	body, _ = p.Body(req, nil)
	if strings.Contains(string(body), `"role": "system"`) {
		t.Error("a model without system messages got one")
	}
}

func TestAnthropicImages(t *testing.T) {
	dir := t.TempDir()
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 8)...)
	if err := os.WriteFile(filepath.Join(dir, "a.png"), png, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("<html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	req, _ := anthRequest(t, map[string]any{"workdir": dir},
		`{"role": "user", "content": [{"type": "image", "path": "a.png", "cache_control": {"type": "ephemeral"}},
		 {"type": "image", "source": {"type": "url", "url": "https://x/y.png"}},
		 {"type": "image", "path": "a.txt"}, {"type": "image"},
		 {"type": "tool_result", "tool_use_id": "t", "content": [{"type": "image", "path": "missing.png"}]}]}`)
	body, _ := NewAnthropic().Body(req, nil)
	c := gjson.GetBytes(body, "messages.0.content").Array()
	if c[0].Get("source.media_type").String() != "image/png" || c[0].Get("source.data").String() == "" ||
		c[0].Get("cache_control.type").String() != "ephemeral" {
		t.Errorf("local image: %s", c[0].Raw)
	}
	if c[1].Get("source.url").String() != "https://x/y.png" {
		t.Errorf("url image changed: %s", c[1].Raw)
	}
	if !strings.Contains(c[2].Get("text").String(), "is not a supported PNG") ||
		!strings.Contains(c[3].Get("text").String(), "no local image path") ||
		!strings.Contains(c[4].Get("content.0.text").String(), "does not exist") {
		t.Errorf("unsendable images: %s", gjson.GetBytes(body, "messages.0.content").Raw)
	}
	if strings.Contains(string(req.Items[0]), "base64") {
		t.Error("the transcript item was changed")
	}
}

func TestAnthropicStreamAssembly(t *testing.T) {
	srv := newAnthServer(t, anthSSE(
		"message_start", anthStart,
		"content_block_start", `{"type": "content_block_start", "index": 0, "content_block": {"type": "thinking", "thinking": "", "signature": ""}}`,
		"content_block_delta", `{"type": "content_block_delta", "index": 0, "delta": {"type": "thinking_delta", "thinking": "plan"}}`,
		"content_block_delta", `{"type": "content_block_delta", "index": 0, "delta": {"type": "signature_delta", "signature": "sig"}}`,
		"content_block_stop", `{"type": "content_block_stop", "index": 0}`,
		"content_block_start", `{"type": "content_block_start", "index": 1, "content_block": {"type": "tool_use", "id": "toolu_1", "name": "bash", "input": {}, "caller": null}}`,
		"content_block_delta", `{"type": "content_block_delta", "index": 1, "delta": {"type": "input_json_delta", "partial_json": "{\"command\": \"ls\", \"de"}}`,
		"content_block_stop", `{"type": "content_block_stop", "index": 1}`,
		"message_delta", `{"type": "message_delta", "delta": {"stop_reason": "max_tokens", "stop_sequence": null}, "usage": {"output_tokens": 9, "input_tokens": 11}}`,
		"message_stop", anthDone))
	req, _ := anthRequest(t, map[string]any{"api_base": srv.URL})
	var events []string
	resp, err := NewAnthropic().Call(context.Background(), req, func(e Event) { events = append(events, e.Kind) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != "incomplete" || string(resp.Incomplete) != `{"reason": "max_tokens"}` || resp.Usage.InputTokens != 101 {
		t.Errorf("status %s %s usage %+v", resp.Status, resp.Incomplete, resp.Usage)
	}
	want := `[{"signature": "sig", "thinking": "plan", "type": "thinking"}, {"id": "toolu_1", "input": {"command": "ls"}, "name": "bash", "type": "tool_use"}]`
	if string(resp.Output) != want {
		t.Errorf("output\n got %s\nwant %s", resp.Output, want)
	}
	if strings.Join(events, " ") != "response.reasoning_summary_part.added response.reasoning_summary_text.delta "+
		"response.reasoning_summary_part.done response.output_item.done response.completed" {
		t.Errorf("events %v", events)
	}
	items, calls, _ := NewAnthropic().Digest(resp, false)
	if len(items) != 1 || strings.Contains(string(items[0]), "thinking") || len(calls) != 1 ||
		calls[0] != (ToolCall{CallID: "toolu_1", Name: "bash", Arguments: `{"command": "ls"}`}) {
		t.Errorf("digest %s %+v", items, calls)
	}
}

func TestPartialJSON(t *testing.T) {
	for in, want := range map[string]string{
		`{"a": 1}`:                     `{"a": 1}`,
		`{"a": "x", "b": "unfin`:       `{"a": "x"}`,
		`{"a": [1, 2`:                  `{"a": [1, 2]}`,
		`{"a": {"b": "c"}, "d`:         `{"a": {"b": "c"}}`,
		`{"a": 12`:                     `{"a": 12}`,
		`{"a": "q\"uo`:                 `{}`,
		``:                             `{}`,
		`{"cmd": "echo \"hi\"", "x": `: `{"cmd": "echo \"hi\""}`,
	} {
		if got := string(partialJSON([]byte(in))); got != want {
			t.Errorf("partialJSON(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestAnthropicRefusal(t *testing.T) {
	srv := newAnthServer(t, anthSSE("message_start", anthStart,
		"message_delta", `{"type": "message_delta", "delta": {"stop_reason": "refusal", "stop_details": {"type": "refusal", "category": "cyber"}}, "usage": {"output_tokens": 0}}`,
		"message_stop", anthDone))
	req, _ := anthRequest(t, map[string]any{"api_base": srv.URL})
	resp, err := NewAnthropic().Call(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Refusal) != `{"type": "refusal", "category": "cyber"}` || resp.Status != "completed" ||
		gjson.GetBytes(resp.Incomplete, "stop_details.category").String() != "cyber" {
		t.Errorf("refusal %s incomplete %s", resp.Refusal, resp.Incomplete)
	}
	if items, _, _ := NewAnthropic().Digest(resp, true); len(items) != 0 {
		t.Errorf("an empty reply became %s", items)
	}
}

func TestAnthropicSSEError(t *testing.T) {
	overloaded := `{"type": "error", "error": {"type": "overloaded_error", "message": "Overloaded"}}`
	srv := newAnthServer(t, anthSSE("message_start", anthStart, "error", overloaded), anthOK)
	req, rec := anthRequest(t, map[string]any{"api_base": srv.URL})
	if _, err := NewAnthropic().Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if got := rec.layers(); !reflect.DeepEqual(got, []string{"stream:200"}) || len(srv.received()) != 2 {
		t.Errorf("retries %v, requests %d", got, len(srv.received()))
	}

	invalid := `{"type": "error", "error": {"type": "invalid_request_error", "message": "bad"}}`
	srv2 := newAnthServer(t, anthSSE("message_start", anthStart, "error", invalid))
	req2, _ := anthRequest(t, map[string]any{"api_base": srv2.URL})
	_, err := NewAnthropic().Call(context.Background(), req2, nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 200 || me.Code != "invalid_request_error" || len(srv2.received()) != 1 {
		t.Errorf("err %v", err)
	}
}

func TestAnthropicInterrupted(t *testing.T) {
	cut := anthSSE("message_start", anthStart, "content_block_start",
		`{"type": "content_block_start", "index": 0, "content_block": {"type": "thinking", "thinking": "", "signature": ""}}`)
	srv := newAnthServer(t, cut, anthOK)
	req, rec := anthRequest(t, map[string]any{"api_base": srv.URL})
	if _, err := NewAnthropic().Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if got := rec.layers(); !reflect.DeepEqual(got, []string{"stream:0"}) {
		t.Errorf("retries %v", got)
	}
}

func TestAnthropicOverloaded529(t *testing.T) {
	body := `{"type": "error", "error": {"type": "overloaded_error", "message": "Overloaded"}}`
	srv := newAnthServer(t, anthStatus(529, body), anthStatus(529, body), anthOK)
	req, rec := anthRequest(t, map[string]any{"api_base": srv.URL})
	resp, err := NewAnthropic().Call(context.Background(), req, nil)
	if err != nil || resp.Status != "completed" {
		t.Fatal(err)
	}
	if got := rec.layers(); !reflect.DeepEqual(got, []string{"request:529", "request:529"}) || len(srv.received()) != 3 {
		t.Errorf("retries %v, requests %d", got, len(srv.received()))
	}
}

func TestAnthropicErrorClassification(t *testing.T) {
	tooLong := `{"type": "error", "error": {"type": "invalid_request_error", "message": "prompt is too long: 210000 tokens > 200000 maximum"}}`
	srv := newAnthServer(t, anthStatus(400, tooLong))
	req, rec := anthRequest(t, map[string]any{"api_base": srv.URL})
	_, err := NewAnthropic().Call(context.Background(), req, nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 400 || !me.ContextFull() || !Overflow(me.Status, me.Code, me.Body) ||
		len(srv.received()) != 1 || len(rec.layers()) != 0 {
		t.Fatalf("context too long: %v (retries %v)", err, rec.layers())
	}

	unpairedBody := `{"type": "error", "error": {"type": "invalid_request_error", "message": "messages.3: ` +
		"`tool_use` ids were found without `tool_result` blocks immediately after: toolu_1" + `"}}`
	srv2 := newAnthServer(t, anthStatus(400, unpairedBody))
	req2, _ := anthRequest(t, map[string]any{"api_base": srv2.URL})
	req2.EditedPending = true
	_, err = NewAnthropic().Call(context.Background(), req2, nil)
	if !errors.As(err, &me) || !me.RejectsTranscriptEdit() || me.ContextFull() || len(srv2.received()) != 1 {
		t.Fatalf("rejected transcript: %v", err)
	}

	// the same rejection inside the stream after an edit ends the call too
	srv3 := newAnthServer(t, anthSSE("message_start", anthStart, "error", unpairedBody))
	req3, _ := anthRequest(t, map[string]any{"api_base": srv3.URL})
	req3.EditedPending = true
	_, err = NewAnthropic().Call(context.Background(), req3, nil)
	if !errors.As(err, &me) || me.Status != 200 || !me.RejectsTranscriptEdit() || len(srv3.received()) != 1 {
		t.Fatalf("rejected transcript in stream: %v", err)
	}
}

func TestVertexTarget(t *testing.T) {
	for in, want := range map[string][3]string{
		"https://aiplatform.googleapis.com/v1/projects/p/locations/global":               {"https://aiplatform.googleapis.com/v1", "p", "global"},
		"https://us-east5-aiplatform.googleapis.com/v1/projects/a-b/locations/us-east5/": {"https://us-east5-aiplatform.googleapis.com/v1", "a-b", "us-east5"},
	} {
		root, project, loc, ok := VertexTarget(in)
		if !ok || [3]string{root, project, loc} != want {
			t.Errorf("%s: %s %s %s %v", in, root, project, loc, ok)
		}
	}
	for _, in := range []string{"https://api.anthropic.com", "https://x/v1/projects/p", "https://x/v1/projects/p/locations/l/extra"} {
		if _, _, _, ok := VertexTarget(in); ok {
			t.Errorf("%s matched", in)
		}
	}
	if !TakesSystem("gw-claude-opus-5-5") || !TakesSystem("claude-sonnet-7") || TakesSystem("claude-opus-4-1") {
		t.Error("TakesSystem")
	}
}
