// Command soak is acceptance check A28: a web server in this process, with a
// fake model engine, runs turns in a circle for a while (each a command and a
// reply), while every session's event streams drop and reconnect with
// Last-Event-ID. Every few seconds it notes resident memory, open handles and
// goroutines. Every -rotate turns a session is replaced by a new one in the
// same folder and the old one deleted, so what the server must keep stays
// bounded and growth means a leak. It fails when resident memory grows window after window
// (one-minute windows after a warm-up minute) or handles grow.
//
// Usage: go run ./scripts/soak [-d 10m] [-sessions 8] [-every 10s]
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/server"
	"github.com/one-vs/freehand-go/internal/session"
)

const mib = 1 << 20

// sample is one reading.
type sample struct {
	At         int    `json:"at_s"`
	RSS        uint64 `json:"rss"`
	Handles    int    `json:"handles"`
	Goroutines int    `json:"goroutines"`
	Turns      int64  `json:"turns"`
	Reconnects int64  `json:"reconnects"`
	// Go runtime memory: live heap objects, heap spans in use, stacks, and all
	// the runtime got from the system minus what it gave back.
	Heap   uint64 `json:"heap"`
	InUse  uint64 `json:"heap_inuse"`
	Stacks uint64 `json:"stacks"`
	Mapped uint64 `json:"mapped"`
}

func main() {
	d := flag.Duration("d", 10*time.Minute, "how long to run")
	sessions := flag.Int("sessions", 8, "sessions running turns in a circle")
	every := flag.Duration("every", 10*time.Second, "how often to sample")
	warm := flag.Duration("warm", time.Minute, "warm-up left out of the verdict")
	window := flag.Duration("window", time.Minute, "window of the verdict")
	profiles := flag.String("profile", "", "folder to write heap profiles to (after the warm-up and at the end)")
	rotate := flag.Int("rotate", 25, "turns before a session is replaced by a new one")
	flag.Parse()
	ok, err := run(*d, *sessions, *rotate, *every, *warm, *window, *profiles)
	if err != nil {
		fmt.Fprintln(os.Stderr, "soak:", err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

func run(d time.Duration, n, rotate int, every, warm, window time.Duration, profiles string) (bool, error) {
	tmp, err := os.MkdirTemp("", "freehand-soak-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp)
	os.Setenv(home.EnvHome, filepath.Join(tmp, "home"))
	os.Setenv("OPENAI_API_KEY", "")
	eng := &controltest.Engine{Discard: true, Cycle: true, Script: []controltest.Step{
		{Command: "echo soak; ls > /dev/null"}, {Text: "Done."}}}
	if err := eng.Start(); err != nil {
		return false, err
	}
	defer eng.Close()
	work := filepath.Join(tmp, "work")
	srv, err := server.New(work)
	if err != nil {
		return false, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return false, err
	}
	srv.SetPort(l.Addr().(*net.TCPAddr).Port)
	hs := srv.HTTPServer(nil)
	go func() { _ = hs.Serve(l) }()
	c := &client{base: "http://" + l.Addr().String(), token: srv.Token,
		http: &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}}

	open := func(dir string) (string, error) {
		var made map[string]any
		if err := c.post("/api/sessions", map[string]any{"cwd": dir}, &made); err != nil {
			return "", err
		}
		id, _ := made["id"].(string)
		return id, nil
	}
	dirs := make([]string, n)
	slots := make([]*atomic.Value, n) // the session each slot runs now
	for i := range slots {
		dir := filepath.Join(work, fmt.Sprint("s", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false, err
		}
		if err := session.SetTrust(dir, true); err != nil {
			return false, err
		}
		id, err := open(dir)
		if err != nil {
			return false, err
		}
		dirs[i], slots[i] = dir, &atomic.Value{}
		slots[i].Store(id)
	}

	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var turns, reconnects, failures atomic.Int64
	var lastErr atomic.Value
	fail := func(err error) {
		failures.Add(1)
		lastErr.Store(err.Error())
	}
	var wg sync.WaitGroup
	for i, cur := range slots {
		// two streams per session that drop and reconnect where they left off
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				last, was := "", ""
				for ctx.Err() == nil {
					sid := cur.Load().(string)
					if sid != was {
						last, was = "", sid
					}
					hold := time.Duration(3+rand.IntN(10)) * time.Second
					sctx, scancel := context.WithTimeout(ctx, hold)
					id, err := c.stream(sctx, sid, last, nil)
					scancel()
					if id != "" {
						last = id
					}
					if err != nil && ctx.Err() == nil && sid == cur.Load().(string) { // not a session just replaced
						fail(err)
						time.Sleep(time.Second)
					}
					reconnects.Add(1)
				}
			}()
		}
		// turns one after another
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; ctx.Err() == nil; k++ {
				sid := cur.Load().(string)
				idle := make(chan struct{})
				sctx, scancel := context.WithCancel(ctx)
				ready := make(chan struct{})
				go func() {
					_, _ = c.stream(sctx, sid, "", func(ev map[string]any) bool {
						switch ev["type"] {
						case "hello":
							close(ready)
						case "idle":
							close(idle)
							return false
						}
						return true
					})
				}()
				select {
				case <-ready:
				case <-time.After(10 * time.Second):
				case <-ctx.Done():
				}
				var out map[string]any
				if err := c.post("/api/sessions/"+sid+"/message", map[string]any{"text": fmt.Sprint("turn ", k)}, &out); err != nil {
					scancel()
					if ctx.Err() == nil {
						fail(err)
						time.Sleep(time.Second)
					}
					continue
				}
				select {
				case <-idle:
					turns.Add(1)
				case <-ctx.Done():
				}
				scancel()
				if (k+1)%max(1, rotate) == 0 && ctx.Err() == nil {
					next, err := open(dirs[i])
					if err != nil {
						fail(err)
						continue
					}
					cur.Store(next)
					if err := c.post("/api/sessions/"+sid+"/delete", map[string]any{}, &map[string]any{}); err != nil && ctx.Err() == nil {
						fail(err)
					}
				}
			}
		}()
	}

	t0 := time.Now()
	var samples []sample
	take := func() {
		s := sample{At: int(time.Since(t0).Round(time.Second).Seconds()), Goroutines: runtime.NumGoroutine(),
			Turns: turns.Load(), Reconnects: reconnects.Load()}
		s.RSS, _ = proc.RSS()
		s.Handles, _ = proc.Handles()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		s.Heap, s.InUse, s.Stacks, s.Mapped = m.HeapAlloc, m.HeapInuse, m.StackSys, m.Sys-m.HeapReleased
		samples = append(samples, s)
		fmt.Printf("%4ds  RSS %6.1f MiB  handles %5d  goroutines %5d  turns %6d  reconnects %6d  failures %d  heap %5.1f inuse %5.1f stacks %4.1f mapped %5.1f MiB\n",
			s.At, float64(s.RSS)/mib, s.Handles, s.Goroutines, s.Turns, s.Reconnects, failures.Load(),
			float64(s.Heap)/mib, float64(s.InUse)/mib, float64(s.Stacks)/mib, float64(s.Mapped)/mib)
	}
	take()
	tick := time.NewTicker(every)
loop:
	for {
		select {
		case <-tick.C:
			take()
			if profiles != "" && time.Since(t0) >= warm && time.Since(t0) < warm+every {
				heapProfile(filepath.Join(profiles, "warm.pprof"))
			}
		case <-ctx.Done():
			break loop
		}
	}
	tick.Stop()
	take()
	if profiles != "" {
		heapProfile(filepath.Join(profiles, "end.pprof"))
	}
	wg.Wait()
	sctx, scancel := context.WithTimeout(context.Background(), server.ShutdownTimeout)
	t1 := time.Now()
	_ = srv.Shutdown(sctx, hs)
	scancel()
	stopTook := time.Since(t1)
	c.http.CloseIdleConnections()

	ok := true
	verdict := func(good bool, f string, a ...any) {
		mark := "ok  "
		if !good {
			mark, ok = "FAIL", false
		}
		fmt.Printf("%s %s\n", mark, fmt.Sprintf(f, a...))
	}
	verdict(failures.Load() == 0, "%d failures (last: %v)", failures.Load(), lastErr.Load())
	verdict(turns.Load() > 0, "%d turns, %d stream reconnects in %v", turns.Load(), reconnects.Load(), d)
	verdict(stopTook <= server.ShutdownTimeout, "stopped in %v", stopTook.Round(time.Millisecond))
	rss, handles := windows(samples, warm, window)
	if len(rss) < 2 {
		verdict(false, "too short for a verdict: %d windows after the warm-up", len(rss))
	} else {
		rising := true
		for i := 1; i < len(rss); i++ {
			if rss[i] <= rss[i-1] {
				rising = false
			}
		}
		growth := float64(rss[len(rss)-1])/float64(rss[0]) - 1
		verdict(!rising || growth <= 0.10, "RSS per window (max, MiB): %s; growth %+.1f%%; monotonic: %v",
			listMiB(rss), growth*100, rising)
		first, last := handles[0], handles[len(handles)-1]
		verdict(last <= first+first/10+20, "handles per window (max): %v", handles)
	}
	raw, _ := json.Marshal(samples)
	_ = os.WriteFile(filepath.Join(os.TempDir(), "freehand-soak.json"), raw, 0o644)
	return ok, nil
}

// windows is the largest RSS and handle count of each window after warm.
func windows(samples []sample, warm, window time.Duration) (rss []uint64, handles []int) {
	idx := -1
	for _, s := range samples {
		at := time.Duration(s.At) * time.Second
		if at < warm {
			continue
		}
		w := int((at - warm) / window)
		if w != idx {
			rss, handles = append(rss, 0), append(handles, 0)
			idx = w
		}
		rss[len(rss)-1] = max(rss[len(rss)-1], s.RSS)
		handles[len(handles)-1] = max(handles[len(handles)-1], s.Handles)
	}
	// a window cut short at the end says little
	if len(rss) > 2 {
		rss, handles = rss[:len(rss)-1], handles[:len(handles)-1]
	}
	return rss, handles
}

func listMiB(v []uint64) string {
	var parts []string
	for _, n := range v {
		parts = append(parts, fmt.Sprintf("%.1f", float64(n)/mib))
	}
	return strings.Join(parts, " ")
}

// client speaks to the server as its page does.
type client struct {
	base, token string
	http        *http.Client
}

func (c *client) post(path string, body, out any) error {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, c.base+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %d %s", path, resp.StatusCode, data)
	}
	return json.Unmarshal(data, out)
}

// stream reads a session's events from after last until ctx is done or each
// returns false; it returns the id of the last event read.
func (c *client) stream(ctx context.Context, sid, last string, each func(map[string]any) bool) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/sessions/"+sid+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	if last != "" {
		req.Header.Set("Last-Event-ID", last)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", nil
		}
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("events: %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<26)
	id := ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			id = line[4:]
		case strings.HasPrefix(line, "data: ") && each != nil:
			var ev map[string]any
			if json.Unmarshal([]byte(line[6:]), &ev) == nil && !each(ev) {
				return id, nil
			}
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
		return id, err
	}
	return id, nil
}

// heapProfile writes the live heap, after a collection, to path.
func heapProfile(path string) {
	runtime.GC()
	if f, err := os.Create(path); err == nil {
		_ = pprof.Lookup("heap").WriteTo(f, 0)
		f.Close()
	}
}
