// Command bench measures the targets of acceptance check A9: binary size,
// cold start of `freehand --version`, time until the web server answers
// GET /api/ping, and the server's resident memory idle with one open session
// and during a turn against a local fake model engine.
//
// Usage: go run ./scripts/bench [-bin PATH] [-idle 60s] [-runs 20]
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const mib = 1 << 20

func main() {
	bin := flag.String("bin", "", "binary to measure (default: build dist/freehand with -trimpath -s -w)")
	idle := flag.Duration("idle", 60*time.Second, "how long the server idles before its memory is read")
	runs := flag.Int("runs", 20, "runs of --version (and a quarter of that of web start)")
	flag.Parse()
	if err := run(*bin, *idle, *runs); err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

type result struct {
	name, got, target string
	ok                bool
}

func run(bin string, idle time.Duration, runs int) error {
	if bin == "" {
		bin = filepath.Join("dist", "freehand")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		build := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", bin, "./cmd/freehand")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			return fmt.Errorf("build: %v\n%s", err, out)
		}
	}
	bin, _ = filepath.Abs(bin)
	var res []result

	fi, err := os.Stat(bin)
	if err != nil {
		return err
	}
	size := float64(fi.Size()) / mib
	res = append(res, result{"binary size", fmt.Sprintf("%.1f MiB", size), "<= 40 MiB", size <= 40})

	tmp, err := os.MkdirTemp("", "freehand-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	// cold start of --version: the first run warms the file cache, the median of the rest counts
	var vers []time.Duration
	for i := 0; i <= runs; i++ {
		cmd := exec.Command(bin, "--version")
		cmd.Env = benchEnv(filepath.Join(tmp, "home-version"))
		start := time.Now()
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("--version: %v\n%s", err, out)
		}
		if i > 0 {
			vers = append(vers, time.Since(start))
		}
	}
	v := median(vers)
	res = append(res, result{"freehand --version", fmt.Sprintf("median %s, min %s (%d runs)", ms(v), ms(minOf(vers)), len(vers)),
		"<= 50 ms", v <= 50*time.Millisecond})

	// web start until GET /api/ping = 200
	var webs []time.Duration
	n := runs / 4
	if n < 3 {
		n = 3
	}
	for i := 0; i < n; i++ {
		s, err := startWeb(bin, filepath.Join(tmp, fmt.Sprintf("home-web-%d", i)), tmp, "")
		if err != nil {
			return err
		}
		webs = append(webs, s.ready)
		s.stop()
	}
	w := median(webs)
	res = append(res, result{"web start to /api/ping 200", fmt.Sprintf("median %s, max %s (%d runs)", ms(w), ms(maxOf(webs)), len(webs)),
		"<= 300 ms", w <= 300*time.Millisecond})

	// memory: one open session, idle; then one turn against the fake engine
	engine, err := newEngine()
	if err != nil {
		return err
	}
	defer engine.Close()
	cwd := filepath.Join(tmp, "work")
	_ = os.MkdirAll(cwd, 0o755)
	s, err := startWeb(bin, filepath.Join(tmp, "home-rss"), cwd, engine.url+"/v1")
	if err != nil {
		return err
	}
	defer s.stop()
	if _, err := s.api("POST", "/api/trust", map[string]any{"cwd": cwd, "trusted": true}); err != nil {
		return err
	}
	made, err := s.api("POST", "/api/sessions", map[string]any{"cwd": cwd})
	if err != nil {
		return err
	}
	sid, _ := made["id"].(string)
	if _, err := s.api("GET", "/api/sessions/"+sid, nil); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bench: idling %s with one open session...\n", idle)
	time.Sleep(idle)
	rssIdle, err := rss(s.cmd.Process.Pid)
	if err != nil {
		return err
	}
	res = append(res, result{fmt.Sprintf("RSS idle, 1 open session, after %s", idle), fmt.Sprintf("%.1f MiB", float64(rssIdle)/mib),
		"<= 60 MiB", float64(rssIdle)/mib <= 60})

	peak, samples := uint64(0), 0
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			if r, err := rss(s.cmd.Process.Pid); err == nil {
				samples++
				if r > peak {
					peak = r
				}
			}
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	start := time.Now()
	if _, err := s.api("POST", "/api/sessions/"+sid+"/message", map[string]any{"text": "run the check"}); err != nil {
		close(stop)
		return err
	}
	turnErr := waitIdle(s, sid, engine, 60*time.Second)
	close(stop)
	wg.Wait()
	if turnErr != nil {
		return turnErr
	}
	res = append(res, result{"RSS peak during one fake-engine turn (bash + answer)",
		fmt.Sprintf("%.1f MiB (%d samples, turn %s)", float64(peak)/mib, samples, ms(time.Since(start))),
		"<= 60 MiB (idle target, informational)", float64(peak)/mib <= 60})

	fmt.Printf("binary: %s (%s/%s)\n\n", bin, runtime.GOOS, runtime.GOARCH)
	fmt.Println("| metric | result | target | ok |")
	fmt.Println("|---|---|---|---|")
	fail := false
	for _, r := range res {
		mark := "Go"
		if !r.ok {
			mark, fail = "No-Go", true
		}
		fmt.Printf("| %s | %s | %s | %s |\n", r.name, r.got, r.target, mark)
	}
	if fail {
		return fmt.Errorf("a target is missed")
	}
	return nil
}

func benchEnv(home string) []string {
	return append(os.Environ(), "FREEHAND_HOME="+home, "OPENAI_API_KEY=sk-test-not-real", "FREEHAND_WEB_IDLE_S=3600")
}

type web struct {
	cmd          *exec.Cmd
	base, token  string
	ready        time.Duration
	freehandHome string
}

// startWeb runs `freehand web --port 0 --no-open --json` and times it until GET /api/ping answers 200.
func startWeb(bin, freehandHome, cwd, apiBase string) (*web, error) {
	_ = os.MkdirAll(freehandHome, 0o755)
	if apiBase != "" {
		cfg, _ := json.Marshal(map[string]any{"api_base": apiBase, "model": "fake"})
		if err := os.WriteFile(filepath.Join(freehandHome, "config.json"), cfg, 0o600); err != nil {
			return nil, err
		}
	}
	cmd := exec.Command(bin, "web", "--port", "0", "--no-open", "--json")
	cmd.Dir, cmd.Env, cmd.Stderr = cwd, benchEnv(freehandHome), io.Discard
	hide(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	w := &web{cmd: cmd, freehandHome: freehandHome}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		w.stop()
		return nil, fmt.Errorf("web --json: %v %q", err, line)
	}
	go func() { _, _ = io.Copy(io.Discard, out) }()
	var got struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(line), &got); err != nil || got.URL == "" {
		w.stop()
		return nil, fmt.Errorf("web --json: %q", line)
	}
	base, token, _ := strings.Cut(got.URL, "/?token=")
	w.base, w.token = strings.TrimSuffix(base, "/"), token
	for time.Since(start) < 10*time.Second {
		req, _ := http.NewRequest("GET", w.base+"/api/ping", nil)
		req.Header.Set("Authorization", "Bearer "+w.token)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				w.ready = time.Since(start)
				return w, nil
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	w.stop()
	return nil, fmt.Errorf("web: no /api/ping 200 within 10 s")
}

func (w *web) api(method, path string, body any) (map[string]any, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, w.base+path, rd)
	req.Header.Set("Authorization", "Bearer "+w.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	got := map[string]any{}
	_ = json.Unmarshal(raw, &got)
	return got, nil
}

func (w *web) stop() {
	if w.cmd.Process != nil {
		_, _ = w.api("POST", "/api/shutdown", map[string]any{})
		done := make(chan struct{})
		go func() { _ = w.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			killTree(w.cmd)
			<-done
		}
	}
}

// waitIdle waits until the session is no longer busy after the engine has answered twice.
func waitIdle(w *web, sid string, e *engine, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if e.count() >= 2 {
			got, err := w.api("GET", "/api/ping", nil)
			if err == nil && got["busy"] == false {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("turn of session %s did not end within %s (engine requests: %d)", sid, limit, e.count())
}

// engine is a fake model engine speaking the Responses streaming protocol:
// the first request gets a bash call, every later one a short answer.
type engine struct {
	srv *http.Server
	url string
	mu  sync.Mutex
	n   int
}

func newEngine() (*engine, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	e := &engine{url: "http://" + ln.Addr().String()}
	e.srv = &http.Server{Handler: http.HandlerFunc(e.serve)}
	go func() { _ = e.srv.Serve(ln) }()
	return e, nil
}

func (e *engine) Close() { _ = e.srv.Close() }

func (e *engine) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.n
}

func (e *engine) serve(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	e.mu.Lock()
	e.n++
	n := e.n
	e.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(kind, data string) {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	done := `{"type": "response.completed", "response": {"id": "r%d", "status": "completed", "model": "fake", "output": [], "usage": {"input_tokens": 10, "output_tokens": 2}}}`
	if n == 1 {
		args, _ := json.Marshal(map[string]string{"command": "echo bench && sleep 2"})
		a, _ := json.Marshal(string(args))
		item := `{"type": "function_call", "id": "fc1", "call_id": "call_1", "name": "bash", "arguments": ` + string(a) + `}`
		send("response.output_item.done", `{"type": "response.output_item.done", "output_index": 0, "item": `+item+`}`)
		send("response.completed", fmt.Sprintf(done, n))
		return
	}
	msg := `{"type": "message", "id": "m1", "role": "assistant", "status": "completed", "content": [{"type": "output_text", "text": "done", "annotations": []}]}`
	send("response.output_text.delta", `{"type": "response.output_text.delta", "delta": "done"}`)
	send("response.output_item.done", `{"type": "response.output_item.done", "output_index": 0, "item": `+msg+`}`)
	send("response.completed", fmt.Sprintf(done, n))
}

func median(d []time.Duration) time.Duration {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

func minOf(d []time.Duration) time.Duration {
	m := d[0]
	for _, x := range d {
		m = min(m, x)
	}
	return m
}

func maxOf(d []time.Duration) time.Duration {
	m := d[0]
	for _, x := range d {
		m = max(m, x)
	}
	return m
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000) }
