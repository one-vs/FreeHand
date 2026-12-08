package server

import (
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control/controltest"
)

// Idle sessions are closed and opened again on the next request: one with a
// turn running or an open event stream stays; what an idle one held
// (goroutines) is given back; a page that reconnects after the closing gets
// no events of the new opening taken for the ones it missed.
func TestSessionsCloseWhenIdle(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	hold := make(chan struct{})
	defer close(hold)
	e := engine(t, controltest.Step{Text: "first"}, controltest.Step{Text: "held", Hold: hold}, controltest.Step{Text: "again"})
	trust(t, c.cwd)
	idle := c.newSession()
	st := c.events(idle, "")
	c.send(idle, "hi")
	st.wait(t, "idle")
	st.close()
	waitFor(t, func() bool { cs, _ := c.srv.Session(idle); return cs.Events.Subscribers() == 0 })
	before, _ := c.srv.Session(idle)
	lastSeq := before.Events.Seq()

	watched := c.newSession()
	c.events(watched, "")
	busy := c.newSession()
	c.send(busy, "hold on")
	waitFor(t, func() bool { return len(e.Requests()) == 2 })

	base := runtime.NumGoroutine()
	var many []string
	for range 50 {
		sid := c.newSession()
		if code, out := c.request("/api/sessions/"+sid, nil); code != 200 {
			t.Fatalf("open: %d %v", code, out)
		}
		many = append(many, sid)
	}
	opened := runtime.NumGoroutine()

	// nothing is closed before the limit
	if got := c.srv.CloseIdle(time.Now(), time.Hour); len(got) != 0 {
		t.Fatalf("closed before the limit: %v", got)
	}
	closed := c.srv.CloseIdle(time.Now().Add(2*time.Hour), time.Hour)
	if len(closed) != 51 || !slices.Contains(closed, idle) || slices.Contains(closed, watched) || slices.Contains(closed, busy) {
		t.Fatalf("closed %d: idle %v watched %v busy %v", len(closed), slices.Contains(closed, idle),
			slices.Contains(closed, watched), slices.Contains(closed, busy))
	}
	var after int
	waitFor(t, func() bool { runtime.GC(); after = runtime.NumGoroutine(); return after <= base+2 })
	t.Logf("goroutines: %d with 50 more sessions open (%+d), %d after closing them", opened, opened-base, after)
	if _, h := c.request("/api/health", nil); h["sessions"] != float64(2) || h["sessions_closed_idle"] != float64(51) {
		t.Fatalf("health: sessions %v closed %v", h["sessions"], h["sessions_closed_idle"])
	}

	// opened again: the same conversation, events numbered after the old ones
	if code, out := c.request("/api/sessions/"+idle, nil); code != 200 {
		t.Fatalf("reopen: %d %v", code, out)
	}
	again, _ := c.srv.Session(idle)
	if again == before || again.Events.Seq() != lastSeq {
		t.Fatalf("reopened: same %v, seq %d want %d", again == before, again.Events.Seq(), lastSeq)
	}
	same := c.events(idle, strconv.FormatInt(lastSeq, 10))
	if h := same.events()[0]; h["resumed"] != true {
		t.Fatalf("a stream that missed nothing: %v", h)
	}
	gap := c.events(idle, strconv.FormatInt(lastSeq-1, 10))
	if h := gap.events()[0]; h["resumed"] != false {
		t.Fatalf("a stream that missed events of the old opening: %v", h)
	}
	if code, out := c.send(idle, "more"); code != 200 {
		t.Fatalf("send after reopening: %d %v", code, out)
	}
	seen := same.wait(t, "idle")
	for _, ev := range seen[1:] {
		if n, _ := ev["seq"].(float64); int64(n) <= lastSeq {
			t.Fatalf("event %v numbered within the old opening (last %d)", ev, lastSeq)
		}
	}
	if st, _ := c.request("/api/sessions/"+busy, nil); st != 200 {
		t.Fatal(st)
	}
}

// Requests racing with CloseIdle always reach their session (it is opened
// again, never half-closed), under -race.
func TestSessionsCloseIdleRacesRequests(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t)
	trust(t, c.cwd)
	ids := []string{c.newSession(), c.newSession(), c.newSession()}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				c.srv.CloseIdle(time.Now().Add(time.Hour), time.Nanosecond)
			}
		}
	}()
	errs := make(chan string, 300)
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 30 {
				sid := ids[(i+j)%len(ids)]
				if code, out := c.request("/api/sessions/"+sid, nil); code != http.StatusOK {
					errs <- fmt.Sprint(code, out)
				}
			}
		}()
	}
	time.Sleep(10 * time.Millisecond)
	for range 30 {
		if code, out := c.request("/api/sessions/"+ids[0], nil); code != 200 {
			errs <- fmt.Sprint(code, out)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	c.srv.mu.Lock()
	n := c.srv.open.closed
	c.srv.mu.Unlock()
	if n == 0 {
		t.Fatal("nothing was closed while the requests ran")
	}
	t.Logf("%d closings while 210 requests ran", n)
}

func TestSessionIdleSetting(t *testing.T) {
	for raw, want := range map[string]time.Duration{`{}`: DefaultSessionIdle, `{"session_idle_close_min":0}`: 0,
		`{"session_idle_close_min":5}`: 5 * time.Minute, `{"session_idle_close_min":0.5}`: 30 * time.Second,
		`{"session_idle_close_min":-1}`: DefaultSessionIdle, `{"session_idle_close_min":"x"}`: DefaultSessionIdle} {
		d, err := config.ParseDoc([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := LimitsFrom(d).SessionIdle; got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
	if closeIdleEvery(30*time.Minute) != time.Minute || closeIdleEvery(8*time.Second) != 2*time.Second {
		t.Fatal(closeIdleEvery(30*time.Minute), closeIdleEvery(8*time.Second))
	}
}
