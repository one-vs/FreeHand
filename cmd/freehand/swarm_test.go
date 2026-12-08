package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

// chatEngine is a fake chat-completions engine that answers "done" (streamed or
// not, as asked) and keeps every request body.
type chatEngine struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (c *chatEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.bodies = append(c.bodies, body)
	c.mu.Unlock()
	if gjson.GetBytes(body, "stream").Bool() {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"model": "fake", "choices": [{"index": 0, "delta": {"role": "assistant", "content": "done"}, "finish_reason": null}]}`+"\n\n"+
			`data: {"model": "fake", "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 10, "completion_tokens": 1}}`+"\n\n"+
			"data: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"model": "fake", "choices": [{"index": 0, "message": {"role": "assistant", "content": "done"}, `+
		`"finish_reason": "stop"}], "usage": {"prompt_tokens": 10, "completion_tokens": 1}}`)
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// S.3: `freehand swarm --plan --tasks -j` against a fake engine: every agent runs
// in its own branch, all send the same prefix bytes, the report lists the branches.
func TestSwarmCommand(t *testing.T) {
	eng := &chatEngine{}
	srv := httptest.NewServer(eng)
	defer srv.Close()
	t.Setenv(home.EnvHome, t.TempDir())
	t.Setenv("FH_TEST_KEY", "sk-test-not-real")
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "config", "user.email", "t@example.invalid")
	gitIn(t, repo, "config", "user.name", "t")
	files := map[string]string{"README.md": "x\n", "plan.md": "Build the thing.\n",
		"tasks.md": "## Alpha\nDo alpha.\n\n## Beta\nDo beta.\n\n## Gamma\nDo gamma.\n"}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-qm", "init")

	var out, errb bytes.Buffer
	a := &app{stdin: strings.NewReader(""), stdout: &out, stderr: &errb, cwd: repo}
	rc := a.main([]string{"--provider", "openai-chat", "--api-base", srv.URL + "/v1", "--model", "fake",
		"--api-key-env", "FH_TEST_KEY", "swarm", "--plan", "plan.md", "--tasks", "tasks.md", "-j", "2"})
	if rc != 0 {
		t.Fatalf("rc=%d\nout:\n%s\nerr:\n%s", rc, out.String(), errb.String())
	}
	report := out.String()
	for _, want := range []string{"swarm: 3 agents", "[done] Alpha", "[done] Gamma", "swarm/", "Nothing was merged"} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q:\n%s", want, report)
		}
	}
	if len(eng.bodies) != 3 {
		t.Fatalf("%d requests", len(eng.bodies))
	}
	var first string
	for i, b := range eng.bodies {
		msgs := gjson.GetBytes(b, "messages").Array()
		raw, _ := json.Marshal([]string{msgs[0].Raw, msgs[1].Raw})
		if i == 0 {
			first = string(raw)
			if !strings.Contains(msgs[1].Raw, "Build the thing.") {
				t.Fatalf("plan not in prefix: %s", msgs[1].Raw)
			}
		} else if string(raw) != first {
			t.Fatalf("request %d prefix differs", i)
		}
	}
	branches := gitIn(t, repo, "branch", "--list", "swarm/*")
	if n := len(strings.Split(branches, "\n")); n != 3 {
		t.Errorf("branches:\n%s", branches)
	}
	if st := gitIn(t, repo, "status", "--porcelain"); st != "" {
		t.Errorf("repository changed:\n%s", st)
	}
}

func TestSwarmNeedsFiles(t *testing.T) {
	t.Setenv(home.EnvHome, t.TempDir())
	var out, errb bytes.Buffer
	a := &app{stdin: strings.NewReader(""), stdout: &out, stderr: &errb, cwd: t.TempDir()}
	if rc := a.main([]string{"swarm"}); rc != 2 || !strings.Contains(errb.String(), "--plan") {
		t.Fatalf("rc=%d %q", rc, errb.String())
	}
}

// The default of -j is the field max_parallel of the settings object swarm.
func TestSwarmJobsFromSettings(t *testing.T) {
	for raw, want := range map[string]int{`{"swarm":{"max_parallel":4}}`: 4, `{}`: 0, `{"swarm":{}}`: 0} {
		d, err := config.ParseDoc([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := swarmJobs(d); got != want {
			t.Errorf("%s: %d, want %d", raw, got, want)
		}
	}
}

// TestLockedWriterKeepsLinesWhole: progress lines written by many goroutines at
// once (as swarm agents do through errorf) arrive whole and without a race.
func TestLockedWriterKeepsLinesWhole(t *testing.T) {
	var buf bytes.Buffer
	a := &app{stdout: io.Discard, stderr: &buf}
	a.stdout, a.stderr = locked(a.stdout), locked(a.stderr)
	if locked(a.stderr) != a.stderr {
		t.Fatal("a second wrap nests the writer")
	}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				a.errorf("swarm: agent %d started: %s", i, strings.Repeat("x", 40))
			}
		}()
	}
	wg.Wait()
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 32*50 {
		t.Fatalf("%d lines, want %d", len(lines), 32*50)
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, "swarm: agent ") || !strings.HasSuffix(l, strings.Repeat("x", 40)) {
			t.Fatalf("broken line %q", l)
		}
	}
}
