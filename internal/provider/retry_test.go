package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
)

func TestSSEReader(t *testing.T) {
	in := ": comment\r\nevent: a\r\ndata: one\r\ndata:two\r\n\r\n\nevent: lonely\n\ndata: {\"x\": 1}\n\ndata: tail"
	r := NewSSEReader(strings.NewReader(in))
	want := [][2]string{{"a", "one\ntwo"}, {"", `{"x": 1}`}, {"", "tail"}}
	for i, w := range want {
		ev, data, err := r.Next()
		if err != nil || ev != w[0] || data != w[1] {
			t.Fatalf("event %d = (%q, %q, %v), want %q", i, ev, data, err, w)
		}
	}
	if _, _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
}

// script is a fake Responses endpoint: each request runs the next handler.
type script struct {
	mu       sync.Mutex
	handlers []http.HandlerFunc
	n        int
}

func (s *script) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	s.mu.Lock()
	i := s.n
	s.n++
	s.mu.Unlock()
	if i >= len(s.handlers) {
		http.Error(w, "script exhausted", http.StatusTeapot)
		return
	}
	s.handlers[i](w, r)
}

func (s *script) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	for _, e := range events {
		fmt.Fprintf(w, "data: %s\n\n", e)
		w.(http.Flusher).Flush()
	}
}

const (
	evItem      = `{"type": "response.output_item.done", "output_index": 0, "item": {"type": "message", "id": "m1", "role": "assistant", "content": [{"type": "output_text", "text": "hi"}]}}`
	evCompleted = `{"type": "response.completed", "response": {"id": "r1", "status": "completed", "model": "fake", "usage": {"input_tokens": 10, "output_tokens": 2}}}`
)

func complete(w http.ResponseWriter, _ *http.Request) { sse(w, evItem, evCompleted) }

func statusReply(status int, body string, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

type harness struct {
	t       *testing.T
	srv     *httptest.Server
	sc      *script
	retries []RetryInfo
	mu      sync.Mutex
}

func newHarness(t *testing.T, handlers ...http.HandlerFunc) *harness {
	h := &harness{t: t, sc: &script{handlers: handlers}}
	h.srv = httptest.NewServer(h.sc)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) request(cfg map[string]any) *Request {
	if cfg == nil {
		cfg = map[string]any{}
	}
	if _, ok := cfg["api_base"]; !ok {
		cfg["api_base"] = h.srv.URL
	}
	cfg["model"] = "fake"
	raw, _ := json.Marshal(cfg)
	doc, err := config.ParseDoc(raw)
	if err != nil {
		h.t.Fatal(err)
	}
	return &Request{
		Items:     []json.RawMessage{json.RawMessage(`{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hi"}]}`)},
		Prompt:    "p",
		Config:    doc,
		SessionID: testSession,
		Hooks: Hooks{
			OnRetry: func(r RetryInfo) bool {
				h.mu.Lock()
				h.retries = append(h.retries, r)
				h.mu.Unlock()
				return true
			},
			Sleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() }, // virtual time
			Delay: func(n int) time.Duration { return time.Duration(n+1) * time.Second },
		},
	}
}

func (h *harness) layers() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var s []string
	for _, r := range h.retries {
		s = append(s, fmt.Sprintf("%s:%d:%s", r.Layer, r.Status, r.Wait))
	}
	return strings.Join(s, " ")
}

func TestCallSuccess(t *testing.T) {
	h := newHarness(t, complete)
	resp, err := NewResponses().Call(context.Background(), h.request(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	items, calls, text := NewResponses().Digest(resp, true)
	if text != "hi" || len(calls) != 0 || len(items) != 1 || resp.Usage.InputTokens != 10 || resp.Status != "completed" {
		t.Fatalf("got %q %v %s %+v", text, calls, items, resp)
	}
}

func TestStreamBreakRetried(t *testing.T) {
	h := newHarness(t,
		func(w http.ResponseWriter, r *http.Request) { sse(w, evItem) }, // ends before response.completed
		func(w http.ResponseWriter, r *http.Request) { // connection cut mid-stream
			sse(w, evItem)
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			_ = c.Close()
		},
		complete)
	if _, err := NewResponses().Call(context.Background(), h.request(nil), nil); err != nil {
		t.Fatal(err)
	}
	if got := h.layers(); got != "stream:0:1s stream:0:2s" || h.sc.count() != 3 {
		t.Fatalf("retries %q, requests %d", got, h.sc.count())
	}
}

func TestStreamRetriesExhausted(t *testing.T) {
	var hs []http.HandlerFunc
	for range 10 {
		hs = append(hs, func(w http.ResponseWriter, r *http.Request) { sse(w, evItem) })
	}
	h := newHarness(t, hs...)
	_, err := NewResponses().Call(context.Background(), h.request(map[string]any{"stream_max_retries": 2}), nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 0 || !strings.Contains(me.Body, "cut before the reply") {
		t.Fatalf("err %v", err)
	}
	if h.sc.count() != 3 || me.RetriedFor != 3*time.Second {
		t.Fatalf("requests %d, retried for %s", h.sc.count(), me.RetriedFor)
	}
}

func Test5xxRequestRetries(t *testing.T) {
	h := newHarness(t, statusReply(500, `{"error": {"message": "boom"}}`), statusReply(503, "<html><title>down</title></html>"), complete)
	if _, err := NewResponses().Call(context.Background(), h.request(nil), nil); err != nil {
		t.Fatal(err)
	}
	if got := h.layers(); got != "request:500:1s request:503:2s" {
		t.Fatalf("retries %q", got)
	}
	if h.retries[1].Detail != "down" || !h.retries[0].Throttle() {
		t.Fatalf("detail %q", h.retries[1].Detail)
	}
}

func Test5xxGivesUp(t *testing.T) {
	var hs []http.HandlerFunc
	for range 10 {
		hs = append(hs, statusReply(502, `{"error": {"message": "bad gateway"}}`))
	}
	h := newHarness(t, hs...)
	_, err := NewResponses().Call(context.Background(), h.request(nil), nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 502 {
		t.Fatalf("err %v", err)
	}
	// request_max_retries 4: five attempts, then no server advice → no stream-level retry.
	if h.sc.count() != 5 {
		t.Fatalf("requests %d", h.sc.count())
	}
}

func Test5xxWithRetryAfterGetsStreamRetry(t *testing.T) {
	var hs []http.HandlerFunc
	for range 2 {
		hs = append(hs, statusReply(503, `{}`, "Retry-After", "7"))
	}
	hs = append(hs, complete)
	h := newHarness(t, hs...)
	_, err := NewResponses().Call(context.Background(), h.request(map[string]any{"request_max_retries": 0}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.layers(); got != "stream:503:7s stream:503:7s" {
		t.Fatalf("retries %q", got)
	}
}

func Test429(t *testing.T) {
	t.Run("retry-after", func(t *testing.T) {
		h := newHarness(t, statusReply(429, `{"error": {"message": "slow down"}}`, "Retry-After", "3"), complete)
		if _, err := NewResponses().Call(context.Background(), h.request(nil), nil); err != nil {
			t.Fatal(err)
		}
		if got := h.layers(); got != "stream:429:3s" {
			t.Fatalf("retries %q", got)
		}
	})
	t.Run("rate-limit code", func(t *testing.T) {
		h := newHarness(t, statusReply(429, `{"error": {"code": "rate_limit_exceeded"}}`), complete)
		if _, err := NewResponses().Call(context.Background(), h.request(nil), nil); err != nil {
			t.Fatal(err)
		}
		if got := h.layers(); got != "stream:429:1s" {
			t.Fatalf("retries %q", got)
		}
	})
	t.Run("no advice", func(t *testing.T) {
		h := newHarness(t, statusReply(429, `{"error": {"message": "slow"}}`), complete)
		_, err := NewResponses().Call(context.Background(), h.request(nil), nil)
		var me *ModelError
		if !errors.As(err, &me) || me.Status != 429 || h.sc.count() != 1 {
			t.Fatalf("err %v, requests %d", err, h.sc.count())
		}
	})
	t.Run("quota", func(t *testing.T) {
		h := newHarness(t, statusReply(429, `{"error": {"code": "insufficient_quota"}}`, "Retry-After", "1"))
		_, err := NewResponses().Call(context.Background(), h.request(nil), nil)
		var me *ModelError
		if !errors.As(err, &me) || me.Code != "insufficient_quota" || h.sc.count() != 1 {
			t.Fatalf("err %v", err)
		}
	})
}

func TestStreamFailure(t *testing.T) {
	failed := func(code string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sse(w, `{"type": "response.failed", "response": {"error": {"code": "`+code+`", "message": "m", "retry_after_ms": 1500}}}`)
		}
	}
	h := newHarness(t, failed("server_error"), complete)
	if _, err := NewResponses().Call(context.Background(), h.request(nil), nil); err != nil {
		t.Fatal(err)
	}
	if got := h.layers(); got != "stream:200:1.5s" {
		t.Fatalf("retries %q", got)
	}
	h = newHarness(t, failed("context_length_exceeded"), complete)
	_, err := NewResponses().Call(context.Background(), h.request(nil), nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 200 || !me.ContextFull() || h.sc.count() != 1 {
		t.Fatalf("err %v", err)
	}
	rejected := func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"type": "error", "error": {"code": "validation_error", "message": "No tool output found for function call call_1"}}`)
	}
	h = newHarness(t, rejected, complete)
	req := h.request(nil)
	req.EditedPending = true
	_, err = NewResponses().Call(context.Background(), req, nil)
	if !errors.As(err, &me) || !me.RejectsTranscriptEdit() || h.sc.count() != 1 {
		t.Fatalf("err %v", err)
	}
	h = newHarness(t, rejected, complete)
	if _, err = NewResponses().Call(context.Background(), h.request(nil), nil); err != nil || h.sc.count() != 2 {
		t.Fatalf("err %v, requests %d", err, h.sc.count())
	}
}

func TestIdleTimeout(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stall := func(w http.ResponseWriter, r *http.Request) {
		sse(w, evItem)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	stallHeaders := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	h := newHarness(t, stall, stallHeaders, complete)
	start := time.Now()
	resp, err := NewResponses().Call(context.Background(), h.request(map[string]any{"stream_idle_timeout_ms": 50}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != "completed" || time.Since(start) > 5*time.Second {
		t.Fatalf("status %q after %s", resp.Status, time.Since(start))
	}
	// mid-stream: a broken stream (stream layer); before headers: no answer yet (request layer).
	if got := h.layers(); got != "stream:0:1s request:0:1s" {
		t.Fatalf("retries %q", got)
	}
	if !strings.Contains(h.retries[1].Reason, "did not answer in time") {
		t.Fatalf("reason %q", h.retries[1].Reason)
	}
}

func TestIdleTimeoutDefault(t *testing.T) {
	if d := (settings{}).idleTimeout(); d != 300*time.Second {
		t.Fatalf("default idle timeout %s", d)
	}
}

func TestCancel(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, evItem)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	go func() {
		time.Sleep(50 * time.Millisecond)
		once.Do(cancel)
	}()
	start := time.Now()
	_, err := NewResponses().Call(ctx, h.request(nil), nil)
	if !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
	// cancel during backoff
	h = newHarness(t, statusReply(500, `{}`))
	req := h.request(nil)
	ctx, cancel = context.WithCancel(context.Background())
	req.Hooks.Sleep = func(c context.Context, d time.Duration) error {
		cancel()
		<-c.Done()
		return c.Err()
	}
	if _, err := NewResponses().Call(ctx, req, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
}

func TestLocalRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	h := newHarness(t)
	_, err = NewResponses().Call(context.Background(), h.request(map[string]any{"api_base": "http://" + addr}), nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 0 || !strings.Contains(me.Body, "nothing is listening at "+addr) {
		t.Fatalf("err %v", err)
	}
	if got := h.layers(); got != "request:0:1s request:0:2s" {
		t.Fatalf("retries %q", got)
	}
}

func TestConnectionLostWaitsUnbounded(t *testing.T) {
	// A reset before any reply is a lost connection: after the request retries it is
	// waited out with growing connection-layer pauses, unbounded by stream_max_retries.
	var n atomic.Int32
	h := newHarness(t)
	h.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) <= 4 {
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = c.Close()
			return
		}
		complete(w, r)
	})
	_, err := NewResponses().Call(context.Background(), h.request(map[string]any{"request_max_retries": 1, "stream_max_retries": 0}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.layers(); got != "request:0:1s connection:0:5s request:0:1s connection:0:10s" {
		t.Fatalf("retries %q", got)
	}
}

func TestRetryBudget(t *testing.T) {
	h := newHarness(t, statusReply(500, `{}`), statusReply(500, `{}`), complete)
	_, err := NewResponses().Call(context.Background(), h.request(map[string]any{"retry_budget_s": 1.5}), nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 500 || h.sc.count() != 2 {
		t.Fatalf("err %v, requests %d", err, h.sc.count())
	}
}

func TestRefreshOn401(t *testing.T) {
	h := newHarness(t, statusReply(401, `{"error": {"message": "expired"}}`), complete)
	req := h.request(nil)
	var forced []bool
	req.Hooks.Credentials = func(_ context.Context, force bool) (Credentials, error) {
		forced = append(forced, force)
		return Credentials{Token: "t", Kind: "chatgpt"}, nil
	}
	if _, err := NewResponses().Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(forced) != "[false true]" {
		t.Fatalf("forced %v", forced)
	}
	req.Hooks.Credentials = func(context.Context, bool) (Credentials, error) {
		return Credentials{}, fmt.Errorf("no sign-in: %w", ErrNeedLogin)
	}
	if _, err := NewResponses().Call(context.Background(), req, nil); !errors.Is(err, ErrNeedLogin) {
		t.Fatalf("err %v", err)
	}
}

func TestUnreadableJSON(t *testing.T) {
	h := newHarness(t, statusReply(200, `{"status": "compl`), statusReply(200, `{"status": "compl`))
	req := h.request(map[string]any{"stream": false})
	_, err := NewResponses().Call(context.Background(), req, nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 200 || h.sc.count() != 2 {
		t.Fatalf("err %v, requests %d", err, h.sc.count())
	}
	h = newHarness(t, statusReply(200, `{"id": "r", "status": "completed", "output": [], "usage": {"input_tokens": 3}}`))
	resp, err := NewResponses().Call(context.Background(), h.request(map[string]any{"stream": false}), nil)
	if err != nil || resp.Usage.InputTokens != 3 {
		t.Fatalf("err %v", err)
	}
}

func TestResponsesHeadersAndBody(t *testing.T) {
	var got http.Header
	var body []byte
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone(); complete(w, r) })
	req := h.request(map[string]any{"reasoning_summary": "auto", "service_tier": "flex", "max_output_tokens": 100,
		"accounts": map[string]string{"fa": "team"}})
	req.Hooks.OnSend = func(b []byte, key string) { body = b }
	req.Items = append(req.Items,
		json.RawMessage(`{"type": "reasoning", "id": "rs", "summary": []}`),
		json.RawMessage(`{"type": "function_call", "id": "fc", "call_id": "c", "name": "bash", "arguments": "{}", "x": 1}`))
	if _, err := NewResponses().Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if got.Get("Session_id") != "01234567-89ab-cdef-0123-456789abcdef" || got.Get("User-Agent") != "freehand" {
		t.Fatalf("headers %v", got)
	}
	want := `{"model": "fa/ke@team", "instructions": "p", "input": [{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hi"}]}, {"type": "function_call", "call_id": "c", "name": "bash", "arguments": "{}", "x": 1}], "tools": [], "parallel_tool_calls": true, "reasoning": {"effort": "medium", "summary": "auto"}, "store": false, "include": ["reasoning.encrypted_content"], "stream": true, "service_tier": "flex", "prompt_cache_key": "` + testSession + `", "max_output_tokens": 100}`
	if string(body) != want {
		t.Fatalf("body\n%s\nwant\n%s", body, want)
	}
	if b := NewResponses().Body(req, true); strings.Contains(string(b), "max_output_tokens") {
		t.Fatalf("plan body keeps max_output_tokens: %s", b)
	}
	if err := NewResponses().Steer(context.Background(), "x"); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
}
