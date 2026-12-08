package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/workspace"
	"github.com/one-vs/freehand-go/internal/workspace/vgstub"
	"github.com/tidwall/gjson"
	"go.uber.org/goleak"
)

// fault is what the stub does to one agent of TestVGFaults.
type fault int

const (
	submits     fault = iota // checks pass at once
	fixesOnce                // checks fail once, pass after the fixing turn
	staleLease               // the lease was lost: STALE_LEASE
	crashes                  // vg dies with a panic and prints no JSON
	neverPasses              // checks keep failing past the resubmit limit
)

// vgPanic is how a crashed vg looks on the terminal: the start of its output,
// then a Go panic on stderr and exit code 2.
const vgPanic = "panic: runtime error: invalid memory address or nil pointer dereference\n" +
	"[signal SIGSEGV: segmentation violation code=0x1 addr=0x18 pc=0x6b1c2a]\n\ngoroutine 1 [running]:\n" +
	"main.submit(...)\n\t/src/vg/internal/cli/tasksubmit.go:212 +0x4a"

// gitShim puts a git first on PATH that records its arguments in the
// returned file and fails, so that any git the harness runs is seen.
func gitShim(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "git.log")
	sh := "#!/bin/sh\nprintf '%s\\n' \"git $*\" >> '" + filepath.ToSlash(log) + "'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		bat := "@echo git %*>>\"" + log + "\"\r\n@exit /b 1\r\n"
		if err := os.WriteFile(filepath.Join(dir, "git.bat"), []byte(bat), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// the shim is the git the harness finds
	if err := exec.Command("git", "--version").Run(); err == nil {
		t.Fatal("git still runs past the shim")
	}
	if b, err := os.ReadFile(log); err != nil || !strings.Contains(string(b), "git --version") {
		t.Fatalf("the shim did not record git: %q %v", b, err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	return log
}

// A34: 16 agents in vg drafts while the stub fails some of them: three get
// "checks failed" and pass after one fixing turn, one loses its lease, one
// meets a crashed vg, one keeps failing past the resubmit limit; the other ten
// hand in at once. Each agent ends with its own status, the faults of one
// never reach another (calls, generations, diagnostics, drafts), the report
// says each status, the shared prefix stays one sha256, no git command runs,
// and no goroutine outlives the run.
func TestVGFaults(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t, goleak.IgnoreCurrent()) }) // runs last
	const n = 16
	faults := map[int]fault{1: fixesOnce, 5: fixesOnce, 9: fixesOnce, 3: staleLease, 7: crashes, 12: neverPasses}
	addr := func(i int) string { return fmt.Sprintf("shop/g1/t%02d", i) }
	gen := func(i int) int64 { return int64(100 + i) }
	diag := func(i int) string { return fmt.Sprintf("shop/api: main.go:3: undefined: Foo (diag-for-%02d)", i) }

	st := vgstub.New(t)
	for i := range n {
		a := addr(i)
		st.ReplyFor(t, a, "next", 0, 0, vgstub.Next(a, gen(i), "vg1-base", fmt.Sprintf("Task %d", i)), "")
		done := vgstub.SubmitDone(a, gen(i), fmt.Sprintf("rev-%02d", i))
		switch faults[i] {
		case submits:
			st.ReplyFor(t, a, "submit", 0, 0, done, "")
		case fixesOnce:
			st.ReplyFor(t, a, "submit", 1, 1, vgstub.SubmitFailed(a, gen(i), diag(i)), "")
			st.ReplyFor(t, a, "submit", 0, 0, done, "")
		case staleLease:
			st.ReplyFor(t, a, "submit", 0, 2, vgstub.Stale, "vg task submit: STALE_LEASE: the lease belongs to another worker")
		case crashes:
			st.ReplyFor(t, a, "submit", 0, 2, "submitting draft "+a+" ...", vgPanic)
		case neverPasses:
			st.ReplyFor(t, a, "submit", 0, 1, vgstub.SubmitFailed(a, gen(i), diag(i)), "")
		}
	}

	e := &engine{answer: func(_ *http.Request, _, k int) (int, string) {
		if k == 0 {
			return 200, reply("done")
		}
		return 200, reply(fmt.Sprintf("fixed, try %d", k))
	}}
	cfg, repo := fixture(t, n, e)
	refs0 := git(t, repo, "for-each-ref", "--format=%(refname)")
	path0 := os.Getenv("PATH")
	gitLog := gitShim(t) // from here on any git is the shim
	for i := range cfg.Tasks {
		cfg.Tasks[i].Addr = addr(i)
	}
	cfg.Repo = ""
	cfg.Workspace = st.VG()
	newSession := cfg.NewSession
	cfg.NewSession = func(i int, t Task, dir string) (string, error) {
		d, err := newSession(i, t, dir)
		if err != nil {
			return d, err
		}
		// as the command line sets up an agent's session in a draft
		path := filepath.Join(d, "config.json")
		var c map[string]any
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &c)
		}
		if err != nil {
			return d, err
		}
		c["workspace"] = workspace.KindVG
		raw, _ = json.Marshal(c)
		return d, os.WriteFile(path, raw, 0o644)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := map[fault]struct {
		status   string
		submits  int
		requests int
		summary  []string
	}{
		submits:     {agent.StatusDone, 1, 1, []string{"vg: submitted; all checks passed", "(revision rev-"}},
		fixesOnce:   {agent.StatusDone, 2, 2, []string{"fixed, try 1", "vg: submitted; all checks passed", "(revision rev-"}},
		staleLease:  {workspace.StatusStaleLease, 1, 1, []string{"vg: STALE_LEASE: the lease belongs to another worker"}},
		crashes:     {agent.StatusError, 1, 1, []string{"vg task submit: exit 2:", "panic: runtime error"}},
		neverPasses: {workspace.StatusChecksFailed, 1 + workspace.DefaultMaxResubmits, 1 + workspace.DefaultMaxResubmits, []string{"fixed, try 3", "vg: checks failed:"}},
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sums := map[string]int{}
	drafts := map[string]bool{}
	for i, r := range rep.Results {
		f := faults[i]
		w := want[f]
		if r.Status != w.status || r.Err != nil {
			t.Errorf("agent %d (%d): status %s, err %v, want %s\n%s", i, f, r.Status, r.Err, w.status, r.Summary)
		}
		for _, s := range w.summary {
			if !strings.Contains(r.Summary, s) {
				t.Errorf("agent %d: summary without %q:\n%s", i, s, r.Summary)
			}
		}
		if f == submits || f == fixesOnce {
			if rev := fmt.Sprintf("(revision rev-%02d)", i); !strings.Contains(r.Summary, rev) {
				t.Errorf("agent %d: summary without its own %s:\n%s", i, rev, r.Summary)
			}
		}
		if r.Branch != addr(i) {
			t.Errorf("agent %d: task %q", i, r.Branch)
		}
		// its own calls only: one lease, its submissions, all under its generation and draft
		calls := st.CallsFor(addr(i))
		var subs int
		for _, c := range calls {
			if !strings.Contains(c, "--addr "+addr(i)) {
				t.Errorf("agent %d: call of another task: %s", i, c)
			}
			if strings.HasPrefix(c, "task submit") {
				subs++
				if !strings.Contains(c, fmt.Sprintf("--generation %d ", gen(i))) {
					t.Errorf("agent %d: submission under another generation: %s", i, c)
				}
				if !strings.Contains(c, fmt.Sprintf("/%02d-task-%d ", i+1, i)) {
					t.Errorf("agent %d: submission of another draft: %s", i, c)
				}
			}
		}
		if len(calls) != 1+w.submits || subs != w.submits || !strings.HasPrefix(calls[0], "task next") {
			t.Errorf("agent %d: calls %q, want 1 lease and %d submissions", i, calls, w.submits)
		}
		// its own diagnostics only
		if got := len(e.bodies[i]); got != w.requests {
			t.Errorf("agent %d: %d requests, want %d", i, got, w.requests)
		}
		for k, body := range e.bodies[i] {
			for j := range n {
				has := strings.Contains(string(body), fmt.Sprintf("diag-for-%02d", j))
				if j != i && has {
					t.Errorf("agent %d request %d carries the diagnostics of agent %d", i, k, j)
				}
				if j == i && k > 0 && !has {
					t.Errorf("agent %d fixing request %d without its diagnostics", i, k)
				}
			}
		}
		var msgs []json.RawMessage
		if err := json.Unmarshal([]byte(gjson.GetBytes(e.bodies[i][0], "messages").Raw), &msgs); err != nil {
			t.Fatal(err)
		}
		sums[HashMessages(msgs, 2)]++
		drafts[r.Worktree] = true
		if _, err := os.Stat(filepath.Join(r.Worktree, ".git")); err == nil {
			t.Errorf("agent %d: the draft is a git repository", i)
		}
	}
	if len(sums) != 1 || firstKey(sums) == "" {
		t.Errorf("prefix hashes differ: %v", sums)
	}
	if len(drafts) != n {
		t.Errorf("%d drafts for %d agents", len(drafts), n)
	}
	if b, err := os.ReadFile(gitLog); err == nil {
		t.Errorf("git ran during the swarm:\n%s", b)
	}

	out := rep.Format()
	lines := strings.Split(out, "\n")
	reasons := map[fault][]string{
		submits:     nil,
		fixesOnce:   nil,
		staleLease:  {"  reason: vg: STALE_LEASE: the lease belongs to another worker"},
		crashes:     {"  reason: vg task submit: exit 2: ", "panic: runtime error"},
		neverPasses: {"  reason: vg: checks failed: fix the draft"},
	}
	for i, r := range rep.Results {
		head := fmt.Sprintf("%2d. [%s] Task %d  task %s  (", i+1, want[faults[i]].status, i, addr(i))
		var line string
		for _, l := range lines {
			if strings.HasPrefix(l, head) {
				line = l
			}
		}
		if line == "" {
			t.Errorf("report has no line %q for agent %d (%s):\n%s", head, i, r.Status, out)
			continue
		}
		want := reasons[faults[i]]
		if len(want) == 0 && strings.Contains(line, "reason:") {
			t.Errorf("agent %d: a reason on a done line: %s", i, line)
		}
		for _, w := range want {
			if !strings.Contains(line, w) {
				t.Errorf("agent %d: line without %q: %s", i, w, line)
			}
		}
		if strings.Contains(line, "fixed, try") {
			t.Errorf("agent %d: the model's text in the reason: %s", i, line)
		}
	}
	if !strings.Contains(out, "Drafts were handed in through Virtual Git") {
		t.Errorf("report:\n%s", out)
	}
	t.Setenv("PATH", path0) // the real git again, to look at the repository
	if got := git(t, repo, "for-each-ref", "--format=%(refname)"); got != refs0 {
		t.Errorf("refs changed:\n%s\nwas\n%s", got, refs0)
	}
	t.Logf("A34: report\n%s", out)
	t.Logf("A34: 16 agents, prefix sha256 %s, statuses as injected, no git command", firstKey(sums))
}
