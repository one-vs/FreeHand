package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/proc"
)

// usage is what the load test compares before and after.
type usage struct {
	goroutines int
	rss        uint64
	heap       uint64
}

func (u usage) String() string {
	return fmt.Sprintf("%d goroutines, RSS %.1f MiB, live heap %.1f MiB", u.goroutines, mib(u.rss), mib(u.heap))
}

func mib(n uint64) float64 { return float64(n) / (1 << 20) }

// settle is the usage once the garbage is collected and returned to the
// system, after waiting up to 10 s for the goroutine count to drop to at most
// want (0: no wait).
func settle(want int) usage {
	var u usage
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		runtime.GC()
		u.goroutines = runtime.NumGoroutine()
		if want == 0 || u.goroutines <= want || time.Now().After(end) {
			break
		}
	}
	debug.FreeOSMemory()
	u.rss, _ = proc.RSS()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	u.heap = ms.HeapAlloc
	if os.Getenv("FH_LOAD_DUMP") != "" {
		fmt.Fprintf(os.Stderr, "memstats: sys %.1f heapsys %.1f heapidle %.1f released %.1f inuse %.1f stacksys %.1f gcsys %.1f other %.1f\n",
			mib(ms.Sys), mib(ms.HeapSys), mib(ms.HeapIdle), mib(ms.HeapReleased), mib(ms.HeapInuse), mib(ms.StackSys), mib(ms.GCSys), mib(ms.OtherSys))
	}
	return u
}

// dump writes the goroutines and the heap profile to FH_LOAD_DUMP/<name>.*
// when that variable names a folder.
func dump(t *testing.T, name string) {
	dir := os.Getenv("FH_LOAD_DUMP")
	if dir == "" {
		return
	}
	b := make([]byte, 4<<20)
	_ = os.WriteFile(filepath.Join(dir, name+".stacks.txt"), b[:runtime.Stack(b, true)], 0o644)
	if f, err := os.Create(filepath.Join(dir, name+".heap.pprof")); err == nil {
		_ = pprof.Lookup("heap").WriteTo(f, 0)
		f.Close()
	}
	t.Logf("dumped %s to %s", name, dir)
}

// load is one load run on a fresh server: sessions with perSession event
// streams each, rounds of one message to every session at once, at most 16
// turns at a time; then every stream and the server are stopped.
type load struct {
	sessions, perSession, rounds int
	errs                         []string
	peak                         uint64
	turns                        int
	took                         time.Duration
}

func (l *load) run(t *testing.T, cwd string, client *http.Client) {
	c := newClient(t, cwd)
	c.httpc = client
	c.srv.Limits.Turns = 16
	t0 := time.Now()
	ids := make([]string, l.sessions)
	streams := make([][]*stream, l.sessions)
	for i := range ids {
		dir := filepath.Join(cwd, fmt.Sprint("s", i)) // a folder (and a snapshot store) per session, as agents have
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		trust(t, dir)
		code, made := c.request("/api/sessions", map[string]any{"cwd": dir})
		if code != 200 {
			t.Fatalf("create: %d %v", code, made)
		}
		ids[i] = made["id"].(string)
		for range l.perSession {
			streams[i] = append(streams[i], c.events(ids[i], ""))
		}
	}
	var mu sync.Mutex
	fail := func(f string, a ...any) {
		mu.Lock()
		l.errs = append(l.errs, fmt.Sprintf(f, a...))
		mu.Unlock()
	}
	for round := range l.rounds {
		var wg sync.WaitGroup
		for i, sid := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				before := len(streams[i][0].events())
				if code, out := c.send(sid, fmt.Sprint("round ", round)); code != 200 || out["result"] != "started" {
					fail("send %s: %d %v", sid, code, out)
					return
				}
				for _, s := range streams[i] {
					if !s.waitAfter(before, "idle", 120*time.Second) {
						fail("no idle on %s in round %d", sid, round)
						return
					}
				}
				for _, ev := range streams[i][0].events()[before:] {
					if ev["type"] == "turn_end" {
						if ev["status"] != "replied" {
							fail("turn_end %v", ev)
						}
						mu.Lock()
						l.turns++
						mu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
		if rss, err := proc.RSS(); err == nil && rss > l.peak {
			l.peak = rss
		}
		if h := c.srv.health(); h["subscribers"] != l.sessions*l.perSession || h["sessions"] != l.sessions {
			fail("health in round %d: %v", round, h)
		}
	}
	l.took = time.Since(t0)
	for _, ss := range streams {
		for _, s := range ss {
			s.close()
			s.forget()
		}
	}
	c.stop()
	client.CloseIdleConnections()
}

// TestLoadSessionsStreamsTurns (A27): 32 sessions with two event streams each
// run three rounds of 32 turns, 16 at a time, against the fake engine, with no
// error; once the server is stopped the goroutine count, the live heap and
// the resident memory are back at the base (±10 %). The base is taken after a
// first server carried the same load and stopped: the runtime keeps memory
// sized by the highest load it has seen (stacks, span and GC metadata), which
// a leak test must not count (RCA H.6-2). Each run lets go of its server and
// streams once it has stopped them, so both measurements reach the same test
// data. Under the race detector the resident memory is not compared: it
// includes the detector's own memory, which rises and falls with the history
// it keeps whatever the program holds (RCA Q.13).
func TestLoadSessionsStreamsTurns(t *testing.T) {
	if testing.Short() {
		t.Skip("load test")
	}
	const sessions, perSession, rounds = 32, 2, 3
	tmp := tmpHome(t)
	var script []controltest.Step
	for i := range 2 * rounds * sessions {
		script = append(script, controltest.Step{Command: fmt.Sprintf("echo line %d", i)}, controltest.Step{Text: "done"})
	}
	e := engine(t, script...)
	e.Discard = true
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}

	warm := &load{sessions: sessions, perSession: perSession, rounds: rounds}
	warm.run(t, filepath.Join(tmp, "work"), client)
	if len(warm.errs) > 0 {
		t.Fatalf("warm-up: %v", warm.errs[0])
	}
	base := settle(0)
	t.Logf("base: %v", base)
	dump(t, "base")

	l := &load{sessions: sessions, perSession: perSession, rounds: rounds}
	l.run(t, filepath.Join(tmp, "work"), client)
	if len(l.errs) > 0 {
		t.Fatalf("%d errors under load, first: %s", len(l.errs), strings.Join(l.errs[:min(5, len(l.errs))], "; "))
	}
	t.Logf("%d sessions, %d streams, %d turns (16 at a time) in %v, 0 errors; %d engine requests in all; peak RSS %.1f MiB",
		sessions, sessions*perSession, l.turns, l.took.Round(time.Millisecond), e.Count(), mib(l.peak))
	if l.turns != sessions*rounds {
		t.Fatalf("%d turns ended", l.turns)
	}
	after := settle(base.goroutines + base.goroutines/10)
	t.Logf("after: %v", after)
	dump(t, "after")
	if float64(after.goroutines) > float64(base.goroutines)*1.1 {
		b := make([]byte, 1<<20)
		t.Fatalf("goroutines: %d after, %d before:\n%s", after.goroutines, base.goroutines, b[:runtime.Stack(b, true)])
	}
	if float64(after.heap) > float64(base.heap)*1.1 {
		t.Fatalf("live heap: %.1f MiB after, %.1f MiB before", mib(after.heap), mib(base.heap))
	}
	if raceBuild {
		return // the race detector's own memory is in RSS and is not the program's (RCA Q.13)
	}
	if float64(after.rss) > float64(base.rss)*1.1 {
		t.Fatalf("RSS: %.1f MiB after, %.1f MiB before", mib(after.rss), mib(base.rss))
	}
}
