package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/workspace"
	"github.com/one-vs/freehand-go/internal/workspace/vgstub"
	"github.com/tidwall/gjson"
)

// engine is a fake chat engine; answer decides the reply to a request of agent
// i (taken from its task text "task-<i>") and may block on the request context.
type engine struct {
	mu       sync.Mutex
	bodies   map[int][][]byte
	inflight int
	peak     int
	answer   func(r *http.Request, i, n int) (int, string)
}

var taskID = regexp.MustCompile(`task-(\d+)`)

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	i := -1
	msgs := gjson.GetBytes(body, "messages").Array()
	for _, m := range msgs {
		if s := taskID.FindStringSubmatch(m.Get("content").String()); s != nil {
			i, _ = strconv.Atoi(s[1])
		}
	}
	e.mu.Lock()
	n := len(e.bodies[i])
	e.bodies[i] = append(e.bodies[i], body)
	e.inflight++
	e.peak = max(e.peak, e.inflight)
	e.mu.Unlock()
	status, out := e.answer(r, i, n)
	e.mu.Lock()
	e.inflight--
	e.mu.Unlock()
	if status == 0 {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, out)
}

func reply(text string) string {
	b, _ := json.Marshal(text)
	return fmt.Sprintf(`{"model": "fake", "choices": [{"index": 0, "message": {"role": "assistant", "content": %s}, `+
		`"finish_reason": "stop"}], "usage": {"prompt_tokens": 10, "completion_tokens": 2}}`, b)
}

func toolCall(id, command string) string {
	args, _ := json.Marshal(map[string]string{"command": command, "description": "Run a command"})
	a, _ := json.Marshal(string(args))
	return fmt.Sprintf(`{"model": "fake", "choices": [{"index": 0, "message": {"role": "assistant", "content": null, `+
		`"tool_calls": [{"id": %q, "type": "function", "function": {"name": "bash", "arguments": %s}}]}, `+
		`"finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 10, "completion_tokens": 2}}`, id, a)
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// fixture makes a repository, a fake engine and a swarm config for n tasks.
func fixture(t *testing.T, n int, e *engine) (Config, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("FREEHAND_HOME", filepath.Join(tmp, "home"))
	t.Setenv("OPENAI_API_KEY", "")
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	git(t, repo, "config", "user.email", "t@example.invalid")
	git(t, repo, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")
	e.bodies = map[int][][]byte{}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	var tasks []Task
	for i := range n {
		tasks = append(tasks, Task{Title: fmt.Sprintf("Task %d", i), Text: fmt.Sprintf("Do task-%d.", i)})
	}
	sessions := filepath.Join(tmp, "sessions")
	cfg := Config{
		Repo: repo, RunID: "t", Prefix: BuildPrefix(provider.Chat, "Make it work.\r\nStep by step."), Tasks: tasks,
		NewSession: func(i int, _ Task, worktree string) (string, error) {
			d := filepath.Join(sessions, strconv.Itoa(i))
			if err := os.MkdirAll(d, 0o755); err != nil {
				return "", err
			}
			raw, _ := json.Marshal(map[string]any{"provider": provider.Chat, "api_base": srv.URL + "/v1",
				"model": "fake", "workdir": worktree, "api_key_env": nil, "stream": false,
				"profile": "local-engine", "kv_retry_max": 0, "bash_timeout_s": 60})
			return d, os.WriteFile(filepath.Join(d, "config.json"), raw, 0o644)
		},
		Setup: func(_ int, a *agent.Agent) {
			a.Credentials = func(context.Context, bool) (provider.Credentials, error) {
				return provider.Credentials{Kind: "none"}, nil
			}
			a.RetrySleep = func(context.Context, time.Duration) error { return nil }
		},
	}
	return cfg, repo
}

// A12: 16 agents send the same system and shared prefix, byte for byte, each
// from a worktree of its own, and the repository's own tree is not touched.
func TestSharedPrefix(t *testing.T) {
	e := &engine{answer: func(*http.Request, int, int) (int, string) { return 200, reply("done") }}
	cfg, repo := fixture(t, 16, e)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	want := cfg.Prefix.Items()[0]
	sums := map[string]int{}
	branches := map[string]bool{}
	for i, r := range rep.Results {
		if r.Status != agent.StatusDone {
			t.Fatalf("agent %d: %s %v %s", i, r.Status, r.Err, r.Summary)
		}
		if len(e.bodies[i]) != 1 {
			t.Fatalf("agent %d: %d requests", i, len(e.bodies[i]))
		}
		var msgs []json.RawMessage
		if err := json.Unmarshal([]byte(gjson.GetBytes(e.bodies[i][0], "messages").Raw), &msgs); err != nil {
			t.Fatal(err)
		}
		if gjson.ParseBytes(msgs[1]).Raw != gjson.ParseBytes(want).Raw {
			t.Fatalf("agent %d prefix:\n%s\n%s", i, msgs[1], want)
		}
		sums[HashMessages(msgs, 2)]++
		branches[r.Branch] = true
		if got := git(t, r.Worktree, "rev-parse", "--abbrev-ref", "HEAD"); got != r.Branch {
			t.Errorf("agent %d on %s, want %s", i, got, r.Branch)
		}
	}
	if len(sums) != 1 {
		t.Fatalf("prefix hashes differ: %v", sums)
	}
	if len(branches) != 16 {
		t.Fatalf("%d branches", len(branches))
	}
	if st := git(t, repo, "status", "--porcelain"); st != "" {
		t.Errorf("repository changed:\n%s", st)
	}
	if err := cfg.Prefix.Check(); err != nil {
		t.Fatal(err)
	}
	t.Logf("A12: 16 agents, 1 distinct sha256 of system+prefix: %s", firstKey(sums))
}

func firstKey(m map[string]int) string {
	for k := range m {
		return k
	}
	return ""
}

// A13: 16 agents call the engine at once over the shared client; cancelling one
// leaves the others running.
func TestParallelCancelOne(t *testing.T) {
	const n, victim = 16, 3
	all := make(chan struct{})
	var once sync.Once
	var e *engine
	e = &engine{answer: func(r *http.Request, i, _ int) (int, string) {
		e.mu.Lock()
		full := e.inflight == n
		e.mu.Unlock()
		if full {
			once.Do(func() { close(all) })
		}
		select {
		case <-all:
		case <-time.After(10 * time.Second):
			return 500, `{"error": {"message": "not all agents arrived"}}`
		}
		if i == victim {
			<-r.Context().Done()
			return 0, ""
		}
		return 200, reply("done")
	}}
	cfg, _ := fixture(t, n, e)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-all
		s.Cancel(victim)
	}()
	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range rep.Results {
		want := agent.StatusDone
		if i == victim {
			want = StatusCancelled
		}
		if r.Status != want {
			t.Errorf("agent %d: %s (%v), want %s", i, r.Status, r.Err, want)
		}
	}
	e.mu.Lock()
	peak := e.peak
	e.mu.Unlock()
	if peak != n {
		t.Errorf("peak %d requests in flight, want %d", peak, n)
	}
	t.Logf("A13: peak %d concurrent requests; agent %d cancelled alone", peak, victim)
}

// A13: cancelling the swarm stops every agent within a second: requests in
// flight are dropped and running commands are killed with their trees.
func TestCancelAll(t *testing.T) {
	const n = 16
	var closed sync.WaitGroup
	closed.Add(n / 2)
	started := make(chan int, n)
	e := &engine{answer: func(r *http.Request, i, k int) (int, string) {
		if i%2 == 0 {
			started <- i
			<-r.Context().Done()
			closed.Done()
			return 0, ""
		}
		if k == 0 {
			started <- i
			return 200, toolCall("c1", "sleep 60")
		}
		return 200, reply("done")
	}}
	cfg, _ := fixture(t, n, e)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type out struct {
		rep *Report
		err error
	}
	done := make(chan out, 1)
	go func() {
		rep, err := s.Run(ctx)
		done <- out{rep, err}
	}()
	for range n {
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			t.Fatal("agents did not start")
		}
	}
	time.Sleep(500 * time.Millisecond) // let the sleep commands start
	t0 := time.Now()
	cancel()
	var o out
	select {
	case o = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("swarm did not stop")
	}
	elapsed := time.Since(t0)
	conns := make(chan struct{})
	go func() { closed.Wait(); close(conns) }()
	select {
	case <-conns:
	case <-time.After(time.Second):
		t.Fatal("engine connections still open")
	}
	if elapsed > time.Second {
		t.Errorf("stopped after %v", elapsed)
	}
	if o.err == nil {
		t.Error("no cancellation error")
	}
	for i, r := range o.rep.Results {
		if r.Status != StatusCancelled {
			t.Errorf("agent %d: %s", i, r.Status)
		}
	}
	t.Logf("A13: 16 agents (8 in a request, 8 in sleep 60) stopped in %v", elapsed)
}

func TestParseTasks(t *testing.T) {
	got := ParseTasks("# Tasks\n\n## One\nbody 1\n\n## Two\nbody 2\n")
	if len(got) != 2 || got[0].Title != "One" || !strings.Contains(got[1].Text, "body 2") {
		t.Fatalf("%+v", got)
	}
	got = ParseTasks("- first\n  more\n- second\n")
	if len(got) != 2 || got[0].Text != "first\nmore" || got[1].Title != "second" {
		t.Fatalf("%+v", got)
	}
}

func TestPrefixFrozen(t *testing.T) {
	p := BuildPrefix(provider.Chat, "plan")
	items := p.Items()
	items[0][0] = 'x'
	if err := p.Check(); err != nil {
		t.Fatal(err)
	}
	if BuildPrefix(provider.Chat, "plan\r\n").SHA != p.SHA {
		t.Fatal("line endings change the prefix")
	}
}

// A21: without a workspace the swarm keeps its worktree behavior: a branch
// swarm/<run>/<NN-slug> and a worktree per agent, nothing merged.
func TestSwarmWorktreeMode(t *testing.T) {
	e := &engine{answer: func(*http.Request, int, int) (int, string) { return 200, reply("done") }}
	cfg, repo := fixture(t, 2, e)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Kind != workspace.KindWorktree {
		t.Fatalf("kind %q", rep.Kind)
	}
	for i, r := range rep.Results {
		want := fmt.Sprintf("swarm/t/%02d-task-%d", i+1, i)
		if r.Status != agent.StatusDone || r.Branch != want || filepath.Base(r.Worktree) != want[len("swarm/t/"):] {
			t.Fatalf("agent %d: %+v", i, r)
		}
		if got := git(t, r.Worktree, "rev-parse", "--abbrev-ref", "HEAD"); got != want {
			t.Errorf("agent %d on %s", i, got)
		}
		e.mu.Lock()
		tools := gjson.GetBytes(e.bodies[i][0], "tools.0.function.description").String()
		e.mu.Unlock()
		if strings.Contains(tools, "Virtual Git") {
			t.Errorf("worktree mode got the vg note: %s", tools)
		}
	}
	out := rep.Format()
	if !strings.Contains(out, "branch swarm/t/01-task-0") || !strings.Contains(out, "    worktree ") ||
		!strings.Contains(out, "Nothing was merged") {
		t.Fatalf("report:\n%s", out)
	}
	if st := git(t, repo, "status", "--porcelain"); st != "" {
		t.Errorf("repository changed:\n%s", st)
	}
}

// A24: 16 agents in a vg workspace send the same system message and shared
// prefix byte for byte, their tool description carries the fixed note, and
// the repository gets no branch and no worktree.
func TestVGPrefix(t *testing.T) {
	st := vgstub.New(t)
	st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 11, "vg1-abc", "Task"), "")
	st.Reply(t, "submit", 0, 0, vgstub.SubmitDone("shop/g1/t1", 11, "rev-1"), "")
	e := &engine{answer: func(*http.Request, int, int) (int, string) { return 200, reply("done") }}
	cfg, repo := fixture(t, 16, e)
	branches0 := git(t, repo, "for-each-ref", "--format=%(refname)")
	trees0 := git(t, repo, "worktree", "list", "--porcelain")
	cfg.Workspace = st.VG()
	cfg.Repo = ""
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sums := map[string]int{}
	tools := map[string]int{}
	dirs := map[string]bool{}
	for i, r := range rep.Results {
		if r.Status != agent.StatusDone {
			t.Fatalf("agent %d: %s %v %s", i, r.Status, r.Err, r.Summary)
		}
		if len(e.bodies[i]) != 1 {
			t.Fatalf("agent %d: %d requests", i, len(e.bodies[i]))
		}
		var msgs []json.RawMessage
		if err := json.Unmarshal([]byte(gjson.GetBytes(e.bodies[i][0], "messages").Raw), &msgs); err != nil {
			t.Fatal(err)
		}
		sums[HashMessages(msgs, 2)]++
		desc := gjson.GetBytes(e.bodies[i][0], "tools.0.function.description").String()
		if !strings.Contains(desc, workspace.VGNote) {
			t.Fatalf("agent %d tool description without the note: %s", i, desc)
		}
		if !strings.Contains(gjson.ParseBytes(msgs[0]).Get("content").String(), workspace.VGNote) {
			t.Fatalf("agent %d system prompt without the note", i)
		}
		tools[gjson.GetBytes(e.bodies[i][0], "tools").Raw]++
		dirs[r.Worktree] = true
		if _, err := os.Stat(filepath.Join(r.Worktree, ".git")); err == nil {
			t.Errorf("agent %d: the draft is a git repository", i)
		}
	}
	if len(sums) != 1 || len(tools) != 1 {
		t.Fatalf("prefix hashes %v, tool descriptions %d", sums, len(tools))
	}
	if len(dirs) != 16 {
		t.Fatalf("%d drafts", len(dirs))
	}
	if got := git(t, repo, "for-each-ref", "--format=%(refname)"); got != branches0 {
		t.Errorf("refs changed:\n%s\nwas\n%s", got, branches0)
	}
	if got := git(t, repo, "worktree", "list", "--porcelain"); got != trees0 {
		t.Errorf("worktrees changed:\n%s", got)
	}
	if st := git(t, repo, "status", "--porcelain"); st != "" {
		t.Errorf("repository changed:\n%s", st)
	}
	calls := st.Calls()
	for _, p := range []string{"task next", "draft open", "task submit"} {
		n := 0
		for _, c := range calls {
			if strings.HasPrefix(c, p) {
				n++
			}
		}
		if n != 16 {
			t.Errorf("%d calls of %s", n, p)
		}
	}
	if out := rep.Format(); !strings.Contains(out, "task shop/g1/t1") || !strings.Contains(out, "    draft ") || !strings.Contains(out, "Drafts were handed in") {
		t.Errorf("report:\n%s", out)
	}
	t.Logf("A24: 16 agents in vg drafts, 1 sha256 of system+prefix %s, 1 tool description; repository refs and worktrees unchanged",
		firstKey(sums))
}
