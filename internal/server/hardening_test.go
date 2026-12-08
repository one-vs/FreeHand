package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/home"
)

// syncBuffer is a journal tests can read while the server writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newSession creates a session through the API and returns its id.
func (c *client) newSession() string {
	c.t.Helper()
	st, made := c.request("/api/sessions", map[string]any{})
	if st != 200 {
		c.t.Fatalf("create: %d %v", st, made)
	}
	return made["id"].(string)
}

func (c *client) send(sid, text string) (int, map[string]any) {
	c.t.Helper()
	return c.request("/api/sessions/"+sid+"/message", map[string]any{"text": text})
}

// TestPanicInHandlerIsA500 (A29): a route that panics answers 500 with JSON,
// the journal has the panic, and the server keeps answering.
func TestPanicInHandlerIsA500(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	log := &syncBuffer{}
	c.srv.Log = NewLogger(log, "info")
	c.srv.Workbench = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("route exploded") })
	st, out := c.request("/api/workbench/anything", nil)
	if st != http.StatusInternalServerError || out["code"] != "error" || !strings.Contains(fmt.Sprint(out["detail"]), "route exploded") {
		t.Fatalf("panicking route: %d %v", st, out)
	}
	if st, _ := c.request("/api/ping", nil); st != 200 {
		t.Fatalf("ping after the panic: %d", st)
	}
	if !strings.Contains(log.String(), `"msg":"panic recovered"`) {
		t.Fatalf("journal: %s", log.String())
	}
}

// TestPanicInSessionThroughTheAPI (A29): a command that panics on a session's
// actor is an error; the session then runs a turn as does its neighbour.
func TestPanicInSessionThroughTheAPI(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t, controltest.Step{Text: "fine"}, controltest.Step{Text: "fine too"})
	trust(t, c.cwd)
	bad, good := c.newSession(), c.newSession()
	cs, err := c.srv.Session(bad)
	if err != nil {
		t.Fatal(err)
	}
	// the session's state snapshot is built on the actor; a panic there is a panic of the actor
	if err := cs.Edit(func(*agent.Agent) error { panic("edit exploded") }); err == nil {
		t.Fatal("a panicking edit returned no error")
	}
	evBad, evGood := c.events(bad, ""), c.events(good, "")
	if st, _ := c.send(bad, "hi"); st != 200 {
		t.Fatalf("send after the panic: %d", st)
	}
	if st, _ := c.send(good, "hi"); st != 200 {
		t.Fatal(st)
	}
	for _, ev := range []*stream{evBad, evGood} {
		seen := ev.wait(t, "idle")
		for _, e := range seen {
			if e["type"] == "turn_end" && e["status"] != "replied" {
				t.Fatalf("turn_end %v", e)
			}
		}
	}
}

// TestLimitsBodySubscribersAndTurns (A32).
func TestLimitsBodySubscribersAndTurns(t *testing.T) {
	t.Run("Body", func(t *testing.T) {
		c := newClient(t, filepath.Join(tmpHome(t), "work"))
		c.srv.Limits.Body = 1000
		st, out := c.request("/api/settings", map[string]any{"pad": strings.Repeat("x", 2000)})
		if st != http.StatusRequestEntityTooLarge {
			t.Fatalf("large body: %d %v", st, out)
		}
		if st, _ := c.request("/api/ping", nil); st != 200 {
			t.Fatal(st)
		}
	})
	t.Run("Subscribers", func(t *testing.T) {
		c := newClient(t, filepath.Join(tmpHome(t), "work"))
		engine(t)
		trust(t, c.cwd)
		c.srv.Limits.Subscribers = 2
		sid := c.newSession()
		a := c.events(sid, "")
		c.events(sid, "")
		st, out := c.request("/api/sessions/"+sid+"/events", nil)
		if st != http.StatusTooManyRequests || out["code"] != "too_many_streams" {
			t.Fatalf("third stream: %d %v", st, out)
		}
		a.close()
		waitFor(t, func() bool { cs, _ := c.srv.Session(sid); return cs.Events.Subscribers() == 1 })
		c.events(sid, "") // a place is free again
	})
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("Turns/refuse=%v", refuse), func(t *testing.T) {
			c := newClient(t, filepath.Join(tmpHome(t), "work"))
			hold := make(chan struct{})
			var script []controltest.Step
			for range 16 {
				script = append(script, controltest.Step{Text: "held", Hold: hold})
			}
			e := engine(t, append(script, controltest.Step{Text: "the 17th"})...)
			trust(t, c.cwd)
			c.srv.Limits.Turns, c.srv.Limits.TurnsRefuse = 16, refuse
			var ids []string
			for range 17 {
				ids = append(ids, c.newSession())
			}
			last := c.events(ids[16], "")
			for _, sid := range ids[:16] {
				if st, out := c.send(sid, "go"); st != 200 {
					t.Fatalf("send: %d %v", st, out)
				}
			}
			waitFor(t, func() bool { return len(e.Requests()) == 16 })
			st, out := c.send(ids[16], "one more")
			if refuse {
				if st != http.StatusConflict || !strings.Contains(fmt.Sprint(out["error"]), "16 turns") {
					t.Fatalf("17th turn: %d %v", st, out)
				}
				close(hold)
				return
			}
			if st != 200 || out["result"] != "started" {
				t.Fatalf("17th turn: %d %v", st, out)
			}
			last.wait(t, "turn_wait")
			time.Sleep(200 * time.Millisecond)
			if n := len(e.Requests()); n != 16 {
				t.Fatalf("the 17th turn reached the model while 16 ran: %d requests", n)
			}
			if _, h := c.request("/api/health", nil); h["turns_waiting"] != float64(1) || h["turns"] != float64(17) {
				t.Fatalf("health while waiting: %v", h)
			}
			close(hold)
			seen := last.wait(t, "idle")
			if seen[len(seen)-2]["status"] != "replied" {
				t.Fatalf("17th turn: %v", kinds(seen))
			}
		})
	}
	t.Run("Queue", func(t *testing.T) {
		c := newClient(t, filepath.Join(tmpHome(t), "work"))
		hold := make(chan struct{})
		defer close(hold)
		engine(t, controltest.Step{Text: "held", Hold: hold})
		trust(t, c.cwd)
		c.srv.Limits.Queue = 2
		sid := c.newSession()
		c.send(sid, "first")
		for i := range 2 {
			if st, out := c.send(sid, fmt.Sprint("queued ", i)); st != 200 || out["result"] != "queued" {
				t.Fatalf("queued %d: %d %v", i, st, out)
			}
		}
		if st, out := c.send(sid, "too many"); st != http.StatusConflict {
			t.Fatalf("third queued: %d %v", st, out)
		}
	})
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out")
}

// TestShutdownWithBusySessionsIsQuick (A31): eight sessions each run a command that
// never ends and have two streams open; Shutdown takes at most 5 s, every
// command stops, every stream ends and every transcript is valid JSON.
func TestShutdownWithBusySessionsIsQuick(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	const n = 8
	var script []controltest.Step
	for i := range n {
		script = append(script, controltest.Step{Command: fmt.Sprintf(
			"i=0; while true; do i=$((i+1)); echo $i > tick%d; sleep 0.1; done", i)})
	}
	engine(t, script...)
	trust(t, c.cwd)
	var ids []string
	var streams []*stream
	for range n {
		sid := c.newSession()
		ids = append(ids, sid)
		streams = append(streams, c.events(sid, ""), c.events(sid, ""))
		if st, _ := c.send(sid, "loop"); st != 200 {
			t.Fatal(st)
		}
	}
	tick := func(i int) string {
		b, _ := os.ReadFile(filepath.Join(c.cwd, fmt.Sprintf("tick%d", i)))
		return strings.TrimSpace(string(b))
	}
	waitFor(t, func() bool {
		for i := range n {
			if tick(i) == "" {
				return false
			}
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), ShutdownTimeout)
	defer cancel()
	t0 := time.Now()
	err := c.srv.Shutdown(ctx, c.http.Config)
	took := time.Since(t0)
	t.Logf("shutdown of %d busy sessions and %d streams: %v", n, len(streams), took)
	if err != nil || took > ShutdownTimeout {
		t.Fatalf("shutdown: %v after %v", err, took)
	}
	for _, st := range streams {
		select {
		case <-st.done:
		case <-time.After(time.Second):
			t.Fatal("a stream is still open")
		}
	}
	before := make([]string, n)
	for i := range n {
		before[i] = tick(i)
	}
	time.Sleep(time.Second)
	for i := range n {
		if now := tick(i); now != before[i] {
			t.Fatalf("command %d still runs: %s -> %s", i, before[i], now)
		}
	}
	for _, sid := range ids {
		raw, err := os.ReadFile(home.SessionPath(sid) + "/transcript.json")
		if err != nil || !json.Valid(raw) {
			t.Fatalf("transcript of %s: %v", sid, err)
		}
	}
}

// TestHealthAndJournalKeepNoSecrets (H.5).
func TestHealthAndJournalKeepNoSecrets(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	log := &syncBuffer{}
	c.srv.Log = NewLogger(log, "debug")
	st, h := c.request("/api/health", nil)
	if st != 200 {
		t.Fatal(st)
	}
	for _, k := range []string{"version", "uptime_s", "sessions", "turns", "goroutines", "rss_bytes", "subscribers"} {
		if _, ok := h[k]; !ok {
			t.Fatalf("health lacks %s: %v", k, h)
		}
	}
	if h["goroutines"].(float64) < 1 || h["rss_bytes"].(float64) < 1e6 {
		t.Fatalf("health: %v", h)
	}
	if st, _ := c.request("/api/health", nil, opts{noToken: true}); st != http.StatusForbidden {
		t.Fatalf("health without the token: %d", st)
	}
	req, _ := http.NewRequest(http.MethodGet, c.base+"/?token="+c.srv.Token, nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	c.request("/api/state?token="+c.srv.Token, nil)
	journal := log.String()
	if strings.Contains(journal, c.srv.Token) || strings.Contains(journal, "Bearer") || strings.Contains(journal, "token=") {
		t.Fatalf("the journal holds a secret: %s", journal)
	}
	lines := 0
	for _, ln := range strings.Split(strings.TrimSpace(journal), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("not a JSON line: %q", ln)
		}
		if rec["msg"] == "request" {
			lines++
		}
	}
	if lines < 3 {
		t.Fatalf("%d request lines: %s", lines, journal)
	}
}
