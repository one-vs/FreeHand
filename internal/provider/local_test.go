package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

const chatDone = `{"choices": [{"index": 0, "delta": {"content": "ok"}, "finish_reason": "stop"}]}`

func chatOK(w http.ResponseWriter, _ *http.Request) { sse(w, chatDone, `[DONE]`) }

func TestLocalEngineLoraAdapterBody(t *testing.T) {
	cases := []struct {
		cfg   map[string]any
		field string
		want  string
	}{
		{nil, "", ""},
		{map[string]any{"lora_adapter": "cfg-a"}, "", "cfg-a"},
		{nil, "req-a", "req-a"},
		{map[string]any{"lora_adapter": "cfg-a"}, "req-a", "req-a"},
	}
	for i, c := range cases {
		req := chatRequest(t, "http://127.0.0.1:1/v1", c.cfg)
		req.LoraAdapter = c.field
		v := gjson.GetBytes(NewChat().Body(req), "lora_adapter")
		if c.want == "" && v.Exists() || c.want != "" && v.String() != c.want {
			t.Errorf("case %d: lora_adapter %s, want %q", i, v.Raw, c.want)
		}
	}
}

func TestLocalEngine507RetriedThenSucceeds(t *testing.T) {
	h := newHarness(t, statusReply(507, `{"error": {"message": "kv cache full"}}`), chatOK)
	var infos []RetryInfo
	req := chatRequest(t, h.srv.URL, nil)
	req.Hooks.OnRetry = func(r RetryInfo) bool { infos = append(infos, r); return true }
	if _, err := NewChat().Call(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if h.sc.count() != 2 || len(infos) != 1 || infos[0].Status != 507 {
		t.Fatalf("requests %d, retries %+v", h.sc.count(), infos)
	}
}

func TestLocalEngine507Exhausted(t *testing.T) {
	kv := statusReply(507, `{"error": {"message": "kv cache full"}}`)
	for _, c := range []struct {
		cfg  map[string]any
		want int
	}{{nil, DefaultKVRetryMax + 1}, {map[string]any{"kv_retry_max": 1}, 2}, {map[string]any{"kv_retry_max": 0}, 1}} {
		h := newHarness(t, kv, kv, kv, kv, kv, kv)
		_, err := NewChat().Call(context.Background(), chatRequest(t, h.srv.URL, c.cfg), nil)
		var me *ModelError
		if !errors.Is(err, ErrKVExhausted) || !errors.As(err, &me) || me.Status != 507 || h.sc.count() != c.want {
			t.Fatalf("cfg %v: err %v, requests %d (want %d)", c.cfg, err, h.sc.count(), c.want)
		}
	}
}

func TestLocalEngine404WithAdapter(t *testing.T) {
	nf := statusReply(404, `{"error": {"message": "adapter not found"}}`)
	h := newHarness(t, nf, nf, nf)
	req := chatRequest(t, h.srv.URL, map[string]any{"lora_adapter": "a1"})
	_, err := NewChat().Call(context.Background(), req, nil)
	var me *ModelError
	if !errors.Is(err, ErrNoAdapter) || !errors.As(err, &me) || !strings.Contains(me.Error(), `"a1"`) || h.sc.count() != 1 {
		t.Fatalf("err %v, requests %d", err, h.sc.count())
	}
}

func TestLocalEngine404WithoutAdapter(t *testing.T) {
	nf := statusReply(404, `{"error": {"message": "no route"}}`)
	h := newHarness(t, nf, nf, nf)
	_, err := NewChat().Call(context.Background(), chatRequest(t, h.srv.URL, nil), nil)
	var me *ModelError
	if !errors.As(err, &me) || me.Status != 404 || errors.Is(err, ErrNoAdapter) || errors.Is(err, ErrKVExhausted) || h.sc.count() != 1 {
		t.Fatalf("err %v, requests %d", err, h.sc.count())
	}
}

func TestLocalEngineSharedClientPool(t *testing.T) {
	c := SharedClient()
	if c != SharedClient() || c != DefaultClient {
		t.Fatal("SharedClient is not one shared client used by default")
	}
	tr := c.Transport.(*http.Transport)
	if tr.MaxIdleConnsPerHost < 16 || tr.MaxConnsPerHost < 16 || tr.DisableKeepAlives || tr.ForceAttemptHTTP2 {
		t.Fatalf("transport %+v", tr)
	}
}

// 16 calls must be in flight at once on the shared client: the server holds
// every request until all 16 have arrived.
func TestLocalEngineConcurrentSharedClient(t *testing.T) {
	const n = 16
	var (
		mu      sync.Mutex
		arrived int
		addrs   = map[string]bool{}
		all     = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		arrived++
		addrs[r.RemoteAddr] = true
		if arrived == n {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(10 * time.Second):
		}
		chatOK(w, r)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p := NewChat()
	errs := make(chan error, n)
	for range n {
		go func() {
			_, err := p.Call(ctx, chatRequest(t, srv.URL, nil), nil)
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-all:
	default:
		t.Fatal("the calls were not concurrent")
	}
	if len(addrs) != n {
		t.Fatalf("%d connections, want %d", len(addrs), n)
	}
}

func TestLocalEngineCancelClosesConnection(t *testing.T) {
	gone := make(chan time.Time, 1)
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "data: {\"choices\": [{\"index\": 0, \"delta\": {\"content\": \"a\"}}]}\n\n")
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-r.Context().Done():
			gone <- time.Now()
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := NewChat().Call(ctx, chatRequest(t, srv.URL, nil), nil)
		done <- err
	}()
	<-started
	t0 := time.Now()
	cancel()
	select {
	case at := <-gone:
		if d := at.Sub(t0); d > time.Second {
			t.Fatalf("server saw the disconnect after %s", d)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not see the disconnect within 1s")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
}
