package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/provider/golden"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/tidwall/gjson"
)

// fakeWS is a Responses endpoint with a WebSocket mode. Each upgrade runs ws
// (default: answer one response.create with reply frames); POSTs get an SSE
// reply.
type fakeWS struct {
	t      *testing.T
	refuse int // answer the upgrade with this status
	ws     func(ctx context.Context, c *websocket.Conn)

	mu       sync.Mutex
	creates  [][]byte
	upgrades int
	posts    int
	headers  []http.Header
}

func (f *fakeWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.posts++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		for _, fr := range replyFrames("http", "over http") {
			fmt.Fprintf(w, "data: %s\n\n", fr)
		}
		return
	}
	f.mu.Lock()
	f.upgrades++
	f.headers = append(f.headers, r.Header.Clone())
	f.mu.Unlock()
	if f.refuse != 0 {
		http.Error(w, "no", f.refuse)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		f.t.Errorf("accept: %v", err)
		return
	}
	c.SetReadLimit(-1)
	defer c.CloseNow()
	if f.ws != nil {
		f.ws(r.Context(), c)
		return
	}
	f.readCreate(r.Context(), c)
	for _, fr := range replyFrames("resp1", "over websocket") {
		if c.Write(r.Context(), websocket.MessageText, fr) != nil {
			return
		}
	}
	_, _, _ = c.Read(r.Context()) // until the client closes
}

func (f *fakeWS) readCreate(ctx context.Context, c *websocket.Conn) []byte {
	_, data, err := c.Read(ctx)
	if err != nil {
		return nil
	}
	f.mu.Lock()
	f.creates = append(f.creates, data)
	f.mu.Unlock()
	return data
}

func (f *fakeWS) counts() (upgrades, posts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.upgrades, f.posts
}

// replyFrames are the events of a completed response with one text message.
func replyFrames(id, text string) [][]byte {
	msg := fmt.Sprintf(`{"type":"message","id":"m_%s","role":"assistant","status":"completed","content":[{"type":"output_text","text":%q,"annotations":[]}]}`, id, text)
	return [][]byte{
		[]byte(fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"status":"in_progress","output":[]}}`, id)),
		[]byte(fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, msg)),
		[]byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","model":"fake","output":[],"usage":{"input_tokens":10,"output_tokens":2}}}`, id)),
	}
}

func wsRequest(t *testing.T, apiBase string, extra map[string]any) *Request {
	t.Helper()
	cfg := map[string]any{"model": "fake", "api_base": apiBase, "mid_turn_steering": true,
		"request_max_retries": 0, "stream_max_retries": 1, "stream_idle_timeout_ms": 5000}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	doc, err := config.ParseDoc(raw)
	if err != nil {
		t.Fatal(err)
	}
	return &Request{Items: []json.RawMessage{userText("hi")}, Prompt: "p", Config: doc, SessionID: testSession,
		Hooks: Hooks{Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
			Credentials: func(context.Context, bool) (Credentials, error) {
				return Credentials{Token: "k", Kind: "api_key"}, nil
			}}}
}

func fallbacks(events []Event) []string {
	var out []string
	for _, e := range events {
		if e.Kind == "transport_fallback" {
			out = append(out, gjson.GetBytes(e.Data, "detail").String())
		}
	}
	return out
}

func TestWSGoldenSteer(t *testing.T) {
	root, err := golden.Root()
	if err != nil {
		t.Fatal(err)
	}
	sc, err := golden.Load(root, "steer_responses_ws")
	if err != nil {
		t.Fatal(err)
	}
	read := func(rel string) []byte {
		b, err := sc.ReadJSON(rel)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	wantCreate, wantSteer := read("requests/001.ws_create.json"), read("requests/001.ws_steer.json")
	var frames []json.RawMessage
	if err := json.Unmarshal(read("responses/ws_frames.json"), &frames); err != nil {
		t.Fatal(err)
	}
	final, err := transcript.Parse(read("session/transcript.json"))
	if err != nil {
		t.Fatal(err)
	}
	steerText := gjson.GetBytes(wantSteer, "input").String()

	holding := make(chan struct{})
	var steerGot []byte
	f := &fakeWS{t: t}
	f.ws = func(ctx context.Context, c *websocket.Conn) {
		f.readCreate(ctx, c)
		for _, fr := range frames {
			if gjson.GetBytes(fr, "type").String() == "response.steer.accepted" {
				close(holding)
				_, data, err := c.Read(ctx)
				if err != nil {
					t.Errorf("no steer: %v", err)
					return
				}
				steerGot = data
			}
			if c.Write(ctx, websocket.MessageText, fr) != nil {
				return
			}
		}
		_, _, _ = c.Read(ctx)
	}
	srv := httptest.NewServer(f)
	defer srv.Close()

	cfg, prompt, tools, items := requestInputs(t, Responses, wantCreate)
	cfg["api_base"] = srv.URL
	cfg["mid_turn_steering"] = true
	raw, _ := json.Marshal(cfg)
	doc, err := config.ParseDoc(raw)
	if err != nil {
		t.Fatal(err)
	}
	p := NewResponses()
	p.Steerable = true
	req := &Request{Items: items, Prompt: prompt, Tools: tools, Config: doc, SessionID: testSession, UserAgent: "freehand/0.1.3"}
	steerErr := make(chan error, 1)
	go func() {
		<-holding
		steerErr <- p.Steer(context.Background(), steerText)
	}()
	resp, err := p.Call(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-steerErr; err != nil {
		t.Fatalf("steer: %v", err)
	}
	masks := golden.Masks{}
	f.mu.Lock()
	create := f.creates[0]
	f.mu.Unlock()
	norm, _ := masks.Normalize(create)
	if eq, d := golden.EqualOrdered(norm, wantCreate); !eq {
		t.Errorf("response.create differs: %s", d)
	}
	if eq, d := golden.EqualOrdered(steerGot, wantSteer); !eq {
		t.Errorf("response.steer differs: %s\n%s", d, steerGot)
	}
	if resp.Transport != "websocket" || len(resp.Steered) != 1 || resp.Steered[0] != steerText {
		t.Errorf("transport %q steered %q", resp.Transport, resp.Steered)
	}
	if resp.Usage.InputTokens != 220 || resp.Usage.OutputTokens != 8 || resp.Status != "completed" {
		t.Errorf("usage %+v status %q", resp.Usage, resp.Status)
	}
	digested, _, text := p.Digest(resp, true)
	if text != "Half a poem.Steered." {
		t.Errorf("reply %q", text)
	}
	k := len(items)
	if k+len(digested) > len(final) {
		t.Fatalf("%d digested items run past the transcript", len(digested))
	}
	for i, it := range digested {
		n, _ := masks.Normalize(it)
		if eq, d := golden.EqualOrdered(n, final[k+i]); !eq {
			t.Errorf("digested item %d: %s\n got %s", i, d, n)
		}
	}
	if err := p.Steer(context.Background(), "late"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("steer after the call: %v", err)
	}
}

func TestWSSteerIdle(t *testing.T) {
	if err := NewResponses().Steer(context.Background(), "x"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
}

func TestWSPlain(t *testing.T) {
	f := &fakeWS{t: t}
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := NewResponses()
	p.Steerable = true
	resp, err := p.Call(context.Background(), wsRequest(t, srv.URL, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, text := p.Digest(resp, true)
	if resp.Transport != "websocket" || text != "over websocket" || len(resp.Steered) != 0 {
		t.Fatalf("transport %q text %q", resp.Transport, text)
	}
	h := f.headers[0]
	if h.Get("Authorization") != "Bearer k" || h.Get("session_id") == "" || h.Get("User-Agent") != "freehand" {
		t.Errorf("handshake headers %v", h)
	}
	if gjson.GetBytes(f.creates[0], "stream").Exists() || gjson.GetBytes(f.creates[0], "type").String() != "response.create" {
		t.Errorf("create %s", f.creates[0])
	}
	// Not steerable, or steering off: plain HTTP.
	p2 := NewResponses()
	resp, err = p2.Call(context.Background(), wsRequest(t, srv.URL, nil), nil)
	if err != nil || resp.Transport != "http" {
		t.Fatalf("not steerable: %v %+v", err, resp)
	}
	resp, err = p.Call(context.Background(), wsRequest(t, srv.URL, map[string]any{"mid_turn_steering": "off"}), nil)
	if err != nil || resp.Transport != "http" {
		t.Fatalf("off: %v %+v", err, resp)
	}
}

func TestWSAuto(t *testing.T) {
	p := NewResponses()
	p.Steerable = true
	for _, c := range []struct {
		base, model string
		want        bool
	}{
		{"https://api.openai.com/v1", "gpt-6", true},
		{"https://api.openai.com/v1", "openai/gpt-6.1-mini", true},
		{"https://api.openai.com/v1", "gpt-10", true},
		{"https://api.openai.com/v1", "gpt-5.2", false},
		{"https://api.openai.com/v1", "gpt-60x", false},
		{"https://chatgpt.com/backend-api/codex", "gpt-6", false},
	} {
		raw, _ := json.Marshal(map[string]any{"api_base": c.base, "model": c.model})
		doc, _ := config.ParseDoc(raw)
		if got := p.useWS(settings{doc}); got != c.want {
			t.Errorf("%s %s: %v", c.base, c.model, got)
		}
	}
}

func TestWSHandshakeRefused(t *testing.T) {
	f := &fakeWS{t: t, refuse: http.StatusForbidden}
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := NewResponses()
	p.Steerable = true
	var events []Event
	resp, err := p.Call(context.Background(), wsRequest(t, srv.URL, nil), func(e Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Transport != "http" {
		t.Errorf("transport %q", resp.Transport)
	}
	if fb := fallbacks(events); len(fb) != 1 || !strings.Contains(fb[0], "HTTP 403") {
		t.Errorf("fallback events %q", fb)
	}
	// The session stays on HTTP.
	if _, err := p.Call(context.Background(), wsRequest(t, srv.URL, nil), nil); err != nil {
		t.Fatal(err)
	}
	if up, posts := f.counts(); up != 1 || posts != 2 {
		t.Errorf("upgrades %d posts %d", up, posts)
	}
}

func TestWSHandshakeRetryable(t *testing.T) {
	f := &fakeWS{t: t, refuse: http.StatusUnauthorized}
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := NewResponses()
	p.Steerable = true
	var events []Event
	_, err := p.Call(context.Background(), wsRequest(t, srv.URL, nil), func(e Event) { events = append(events, e) })
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 401 {
		t.Fatalf("want a 401 ModelError, got %v", err)
	}
	if len(fallbacks(events)) != 0 {
		t.Errorf("a 401 is not a reason to leave WebSocket mode")
	}
}

func TestWSConnectFailed(t *testing.T) {
	// A server that is not a WebSocket at all: the connection is cut during the upgrade.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeWS{t: t}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			c.Close()
			return
		}
		f.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	p := NewResponses()
	p.Steerable = true
	var events []Event
	resp, err := p.Call(context.Background(), wsRequest(t, "http://"+ln.Addr().String(), nil), func(e Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Transport != "http" || len(fallbacks(events)) != 1 {
		t.Errorf("transport %q fallbacks %q", resp.Transport, fallbacks(events))
	}
}

func TestWSDropThenFallback(t *testing.T) {
	f := &fakeWS{t: t}
	f.ws = func(ctx context.Context, c *websocket.Conn) {
		f.readCreate(ctx, c)
		_ = c.Write(ctx, websocket.MessageText, replyFrames("resp1", "x")[0])
		// Dropped without a close frame.
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := NewResponses()
	p.Steerable = true
	var events []Event
	var retries []RetryInfo
	req := wsRequest(t, srv.URL, nil)
	req.Hooks.OnRetry = func(r RetryInfo) bool { retries = append(retries, r); return true }
	resp, err := p.Call(context.Background(), req, func(e Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if up, posts := f.counts(); up != 2 || posts != 1 {
		t.Errorf("upgrades %d posts %d, want 2 and 1", up, posts)
	}
	if resp.Transport != "http" || len(fallbacks(events)) != 1 || len(retries) != 1 || retries[0].Layer != "stream" {
		t.Errorf("transport %q fallbacks %q retries %+v", resp.Transport, fallbacks(events), retries)
	}
}

func TestWSCancelClosesSocket(t *testing.T) {
	closed := make(chan error, 1)
	f := &fakeWS{t: t}
	f.ws = func(ctx context.Context, c *websocket.Conn) {
		f.readCreate(ctx, c)
		_ = c.Write(ctx, websocket.MessageText, replyFrames("resp1", "x")[0])
		_, _, err := c.Read(context.Background())
		closed <- err
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := NewResponses()
	p.Steerable = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := p.Call(ctx, wsRequest(t, srv.URL, nil), func(e Event) {
		if e.Kind == "response.created" {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	select {
	case err := <-closed:
		if err == nil {
			t.Error("the server read a message instead of a closed socket")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the socket stayed open after cancel")
	}
	if err := p.Steer(context.Background(), "x"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("steer after cancel: %v", err)
	}
}

// TestWSProxy runs in a child process, where the proxy environment is read for
// the first time.
func TestWSProxy(t *testing.T) {
	if os.Getenv("FH_WS_PROXY_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWSProxy$", "-test.v")
		cmd.Env = append(os.Environ(), "FH_WS_PROXY_CHILD=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestWSProxy") {
			t.Fatalf("child: %v\n%s", err, out)
		}
		return
	}
	f := &fakeWS{t: t}
	srv := httptest.NewTLSServer(f)
	defer srv.Close()
	target := srv.Listener.Addr().String()

	pl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pl.Close()
	connects := make(chan string, 4)
	go func() {
		for {
			c, err := pl.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				r, err := http.ReadRequest(br)
				if err != nil || r.Method != http.MethodConnect {
					return
				}
				connects <- r.Host
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
				go func() { _, _ = io.Copy(up, br) }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTPS_PROXY", "http://"+pl.Addr().String())

	tr := http.DefaultTransport.(*http.Transport).Clone() // keeps the environment proxy
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	p := NewResponses()
	p.Steerable = true
	p.Client = &http.Client{Transport: tr}
	_, port, _ := net.SplitHostPort(target)
	resp, err := p.Call(context.Background(), wsRequest(t, "https://example.com:"+port, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Transport != "websocket" {
		t.Fatalf("transport %q", resp.Transport)
	}
	select {
	case h := <-connects:
		if h != "example.com:"+port {
			t.Errorf("CONNECT %q", h)
		}
	default:
		t.Fatal("no CONNECT reached the proxy")
	}
}
