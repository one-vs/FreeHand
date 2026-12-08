package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/swarm"
	"github.com/one-vs/freehand-go/internal/workspace"
	"github.com/one-vs/freehand-go/internal/workspace/vgstub"
	"github.com/tidwall/gjson"
)

// engine is a fake chat engine that always replies "done" and keeps every
// request body.
type engine struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	e.bodies = append(e.bodies, body)
	e.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"model": "fake", "choices": [{"index": 0, "message": {"role": "assistant", "content": "done"}, `+
		`"finish_reason": "stop"}], "usage": {"prompt_tokens": 10, "completion_tokens": 2}}`)
}

func (e *engine) requests() [][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([][]byte(nil), e.bodies...)
}

// runSwarm runs one agent per task in the workspace ws against a fake engine.
func runSwarm(t *testing.T, ws workspace.Workspace, tasks []swarm.Task, maxResubmits int) (*swarm.Report, *engine, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("FREEHAND_HOME", filepath.Join(tmp, "home"))
	t.Setenv("OPENAI_API_KEY", "")
	e := &engine{}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	sessions := filepath.Join(tmp, "sessions")
	s, err := swarm.New(swarm.Config{
		Workspace: ws, MaxResubmits: maxResubmits, RunID: "t",
		Prefix: swarm.BuildPrefix(provider.Chat, "Make it work."), Tasks: tasks,
		NewSession: func(i int, _ swarm.Task, dir string) (string, error) {
			d := filepath.Join(sessions, strconv.Itoa(i))
			if err := os.MkdirAll(d, 0o755); err != nil {
				return "", err
			}
			raw, _ := json.Marshal(map[string]any{"provider": provider.Chat, "api_base": srv.URL + "/v1",
				"model": "fake", "workdir": dir, "api_key_env": nil, "stream": false,
				"profile": "local-engine", "kv_retry_max": 0, "bash_timeout_s": 60})
			return d, os.WriteFile(filepath.Join(d, "config.json"), raw, 0o644)
		},
		Setup: func(_ int, a *agent.Agent) {
			a.Credentials = func(context.Context, bool) (provider.Credentials, error) {
				return provider.Credentials{Kind: "none"}, nil
			}
			a.RetrySleep = func(context.Context, time.Duration) error { return nil }
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rep, e, tmp
}

func hasArgs(call string, args ...string) bool {
	return strings.Contains(" "+call+" ", " "+strings.Join(args, " ")+" ")
}

// A22: the lease, the draft and the submission come in order, and the
// lease's generation and base reach the next calls.
func TestVGOpenSubmitOrder(t *testing.T) {
	st := vgstub.New(t)
	st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 7, "vg1-aaa", "Add a discount"), "vg task next: waiting")
	st.Reply(t, "submit", 0, 0, vgstub.SubmitDone("shop/g1/t1", 7, "rev-42"), "")
	v := st.VG()
	v.RunID = "r1"
	ctx := context.Background()
	h, err := v.Open(ctx, workspace.Task{Index: 0, Title: "Add a discount", Addr: "shop/g1/t1"})
	if err != nil {
		t.Fatal(err)
	}
	if h.Generation != 7 || h.Base != "vg1-aaa" || h.Addr != "shop/g1/t1" || h.Label != "shop/g1/t1" || h.Title != "Add a discount" {
		t.Fatalf("handle %+v", h)
	}
	if fi, err := os.Stat(h.Dir); err != nil || !fi.IsDir() {
		t.Fatalf("draft dir %s: %v", h.Dir, err)
	}
	if !strings.HasSuffix(filepath.ToSlash(h.Dir), "/drafts/r1/01-add-a-discount") {
		t.Errorf("draft dir %s", h.Dir)
	}
	o, err := v.Submit(ctx, h, workspace.Result{Title: "Add a discount", Summary: "Added it."})
	if err != nil {
		t.Fatal(err)
	}
	if o.Kind != workspace.Done || o.Revision != "rev-42" || !strings.HasPrefix(o.Next, "submitted; all checks passed") {
		t.Fatalf("outcome %+v", o)
	}
	calls := st.Calls()
	if len(calls) != 3 {
		t.Fatalf("calls %q", calls)
	}
	if !strings.HasPrefix(calls[0], "task next ") || !hasArgs(calls[0], "--addr", "shop/g1/t1") ||
		!hasArgs(calls[0], "--lease", "1800") || !hasArgs(calls[0], "--timeout", "9m0s") {
		t.Errorf("next: %s", calls[0])
	}
	if !strings.HasPrefix(calls[1], "draft open ") || !hasArgs(calls[1], "--base", "vg1-aaa") ||
		!hasArgs(calls[1], "--dir", st.Drafts+"/r1/01-add-a-discount") {
		t.Errorf("open: %s", calls[1])
	}
	if !strings.HasPrefix(calls[2], "task submit ") || !hasArgs(calls[2], "--addr", "shop/g1/t1") ||
		!hasArgs(calls[2], "--generation", "7") || !hasArgs(calls[2], "--dir", h.ExecDir) ||
		!hasArgs(calls[2], "--title", "Add", "a", "discount") || !strings.Contains(calls[2], `--result {"summary":"Added it."}`) {
		t.Errorf("submit: %s", calls[2])
	}
	if !st.TokenSeen() {
		t.Error("the wrapper's token did not reach the tool")
	}
	t.Logf("A22: calls in order:\n%s", strings.Join(calls, "\n"))
}

// A22: exit 6 (nothing to do) and 7 (held by another worker) of `vg task
// next` open no draft and start no agent.
func TestVGExitCodesNoAgent(t *testing.T) {
	for _, c := range []struct {
		exit int
		want error
		doc  string
	}{
		{6, workspace.ErrNothing, `{"schema":"vg.task-next/v1","work":false,"finished":true,"reason":"done","goal":{"open":0,"done":3},"waited_ms":1}`},
		{7, workspace.ErrHeld, `{"schema":"vg.task-next/v1","work":false,"finished":false,"addr":"shop/g1/t1","state":"leased","holder":"agent-b","goal":{"open":1,"done":0},"waited_ms":0}`},
		{4, workspace.ErrNothing, `{"schema":"vg.task-next/v1","work":false,"finished":false,"reason":"timeout","goal":{"open":1,"done":0},"waited_ms":540000}`},
	} {
		t.Run(strconv.Itoa(c.exit), func(t *testing.T) {
			st := vgstub.New(t)
			st.Reply(t, "next", 0, c.exit, c.doc, "")
			_, err := st.VG().Open(context.Background(), workspace.Task{Title: "x", Addr: "shop/g1/t1"})
			if !errors.Is(err, c.want) {
				t.Fatalf("Open: %v, want %v", err, c.want)
			}
			st2 := vgstub.New(t)
			st2.Reply(t, "next", 0, c.exit, c.doc, "")
			rep, e, _ := runSwarm(t, st2.VG(), []swarm.Task{{Title: "x", Addr: "shop/g1/t1", Text: "Do it."}}, 0)
			r := rep.Results[0]
			if r.Status != swarm.StatusNothing || r.Session != "" {
				t.Fatalf("result %+v", r)
			}
			if n := len(e.requests()); n != 0 {
				t.Fatalf("the agent made %d model calls", n)
			}
			if calls := st2.Calls(); len(calls) != 1 || !strings.HasPrefix(calls[0], "task next") {
				t.Fatalf("calls %q", calls)
			}
			t.Logf("A22: exit %d -> %v; no draft, no agent (%s)", c.exit, c.want, r.Summary)
		})
	}
}

// lastUser is the text of the last user message of a chat request body.
func lastUser(body []byte) string {
	msgs := gjson.GetBytes(body, "messages").Array()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Get("role").String() == "user" {
			return msgs[i].Get("content").String()
		}
	}
	return ""
}

func countPrefix(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// A23: failed checks reach the model as a user message in the same
// conversation, and the draft is submitted again with the same generation.
func TestResubmitFix(t *testing.T) {
	st := vgstub.New(t)
	st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 5, "vg1-bbb", "Rename Foo"), "")
	st.Reply(t, "submit", 1, 1, vgstub.SubmitFailed("shop/g1/t1", 5, "shop/api: main.go:3: undefined: Foo"), "")
	st.Reply(t, "submit", 2, 0, vgstub.SubmitDone("shop/g1/t1", 5, "rev-7"), "")
	rep, e, _ := runSwarm(t, st.VG(), []swarm.Task{{Title: "shop/g1/t1", Addr: "shop/g1/t1"}}, 0)
	r := rep.Results[0]
	if r.Status != agent.StatusDone || !strings.Contains(r.Summary, "all checks passed") || !strings.Contains(r.Summary, "rev-7") {
		t.Fatalf("result %+v", r)
	}
	reqs := e.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d model calls, want 2", len(reqs))
	}
	if got := lastUser(reqs[0]); !strings.Contains(got, "Rename Foo") {
		t.Errorf("first task message %q: the lease's title is the task", got)
	}
	fix := lastUser(reqs[1])
	for _, want := range []string{"checks failed:", "shop/api: main.go:3: undefined: Foo", "Broken consumers: shop/api",
		"(2 more diagnostics)", "Repro: vg check --base vg1-abc --rev rev-1"} {
		if !strings.Contains(fix, want) {
			t.Errorf("diagnostics message lacks %q:\n%s", want, fix)
		}
	}
	// Append-only: the second request starts with every message of the first.
	m0 := gjson.GetBytes(reqs[0], "messages").Array()
	m1 := gjson.GetBytes(reqs[1], "messages").Array()
	for i := range m0 {
		if m0[i].Raw != m1[i].Raw {
			t.Fatalf("message %d changed between calls", i)
		}
	}
	calls := st.Calls()
	if countPrefix(calls, "task submit") != 2 || countPrefix(calls, "draft open") != 1 || countPrefix(calls, "task next") != 1 {
		t.Fatalf("calls %q", calls)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "task submit") && !hasArgs(c, "--generation", "5") {
			t.Errorf("resubmission under another generation: %s", c)
		}
	}
	t.Logf("A23: fix -> diagnostics to the model -> resubmitted with generation 5 -> %s", r.Summary)
}

// A23: at most max_resubmits resubmissions, then the run stops as checks_failed.
func TestResubmitLimit(t *testing.T) {
	st := vgstub.New(t)
	st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 3, "vg1-ccc", "Rename Foo"), "")
	st.Reply(t, "submit", 0, 1, vgstub.SubmitFailed("shop/g1/t1", 3, "shop/api: main.go:3: undefined: Foo"), "")
	rep, e, _ := runSwarm(t, st.VG(), []swarm.Task{{Title: "Rename", Addr: "shop/g1/t1", Text: "Rename Foo."}}, 2)
	r := rep.Results[0]
	if r.Status != workspace.StatusChecksFailed {
		t.Fatalf("result %+v", r)
	}
	if n := len(e.requests()); n != 3 {
		t.Errorf("%d model calls, want 3 (the run and 2 fixes)", n)
	}
	if n := countPrefix(st.Calls(), "task submit"); n != 3 {
		t.Errorf("%d submissions, want 3", n)
	}
	t.Logf("A23: limit 2 -> 3 submissions, status %s", r.Status)
}

// A23: STALE_LEASE stops at once without another submission or fix.
func TestResubmitStale(t *testing.T) {
	st := vgstub.New(t)
	st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 9, "vg1-ddd", "Rename Foo"), "")
	st.Reply(t, "submit", 0, 2, vgstub.Stale, "vg task submit: STALE_LEASE: the lease belongs to another worker")
	rep, e, _ := runSwarm(t, st.VG(), []swarm.Task{{Title: "Rename", Addr: "shop/g1/t1", Text: "Rename Foo."}}, 0)
	r := rep.Results[0]
	if r.Status != workspace.StatusStaleLease || !strings.Contains(r.Summary, "STALE_LEASE") {
		t.Fatalf("result %+v", r)
	}
	if n := len(e.requests()); n != 1 {
		t.Errorf("%d model calls, want 1", n)
	}
	if n := countPrefix(st.Calls(), "task submit"); n != 1 {
		t.Errorf("%d submissions, want 1", n)
	}
	if _, err := os.Stat(r.Worktree); err != nil {
		t.Errorf("the draft is gone: %v", err)
	}
	t.Logf("A23: STALE_LEASE -> %s after 1 submission", r.Status)
}

// SubmitLoop on its own: the turn gets the diagnostics, its summary is
// handed in next.
func TestResubmitLoopUnit(t *testing.T) {
	ws := &fakeWS{outcomes: []workspace.Outcome{{Kind: workspace.Fix, Diagnostics: "d1"}, {Kind: workspace.Done, Next: "ok"}}}
	var got []string
	lr, err := workspace.SubmitLoop(context.Background(), ws, workspace.Handle{Generation: 4},
		workspace.Result{Summary: "s0"}, func(_ context.Context, text string) (string, error) {
			got = append(got, text)
			return "s1", nil
		}, 3)
	if err != nil || lr.Status != "" || lr.Resubmits != 1 || lr.Summary != "s1" {
		t.Fatalf("%+v %v", lr, err)
	}
	if len(got) != 1 || got[0] != "d1" || ws.results[0].Summary != "s0" || ws.results[1].Summary != "s1" {
		t.Fatalf("turns %q results %+v", got, ws.results)
	}
	for _, h := range ws.handles {
		if h.Generation != 4 {
			t.Fatalf("generation %d", h.Generation)
		}
	}
}

type fakeWS struct {
	outcomes []workspace.Outcome
	results  []workspace.Result
	handles  []workspace.Handle
}

func (f *fakeWS) Kind() string { return workspace.KindVG }
func (f *fakeWS) Open(context.Context, workspace.Task) (workspace.Handle, error) {
	return workspace.Handle{}, nil
}
func (f *fakeWS) Submit(_ context.Context, h workspace.Handle, r workspace.Result) (workspace.Outcome, error) {
	f.results, f.handles = append(f.results, r), append(f.handles, h)
	o := f.outcomes[0]
	f.outcomes = f.outcomes[1:]
	return o, nil
}
func (f *fakeWS) Close(context.Context, workspace.Handle) error { return nil }
func (f *fakeWS) Note() string                                  { return "" }

// grepTree reports the files under root that contain s.
func grepTree(t *testing.T, root, s string) []string {
	t.Helper()
	var hits []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), s) {
			hits = append(hits, p)
		}
		return nil
	})
	return hits
}

// A25: the wrapper's token reaches the tool but no log, report, trace or
// train.jsonl: the harness does not read the wrapper's environment, and a
// token the tool prints is removed when the harness knows its value.
func TestSecrets(t *testing.T) {
	t.Run("unknown", func(t *testing.T) {
		st := vgstub.New(t)
		st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 2, "vg1-eee", "Rename Foo"), "")
		st.Reply(t, "submit", 1, 1, vgstub.SubmitFailed("shop/g1/t1", 2, "shop/api: main.go:3: undefined: Foo"), "")
		st.Reply(t, "submit", 2, 0, vgstub.SubmitDone("shop/g1/t1", 2, "rev-9"), "")
		v := st.VG()
		var logs []string
		v.Log = func(s string) { logs = append(logs, s) }
		rep, _, tmp := runSwarm(t, v, []swarm.Task{{Title: "Rename", Addr: "shop/g1/t1", Text: "Rename Foo."}}, 0)
		checkClean(t, st, rep, tmp, logs)
	})
	t.Run("printed", func(t *testing.T) {
		t.Setenv("VG_TOKEN", vgstub.Token)
		st := vgstub.New(t)
		st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 2, "vg1-eee", "Rename Foo"), "auth with @TOKEN@")
		st.Reply(t, "submit", 1, 1, vgstub.SubmitFailed("shop/g1/t1", 2, "token @TOKEN@ in a diagnostic"), "debug: @TOKEN@")
		st.Reply(t, "submit", 2, 0, vgstub.SubmitDone("shop/g1/t1", 2, "rev-9"), "")
		v := st.VG()
		var logs []string
		v.Log = func(s string) { logs = append(logs, s) }
		rep, e, tmp := runSwarm(t, v, []swarm.Task{{Title: "Rename", Addr: "shop/g1/t1", Text: "Rename Foo."}}, 0)
		checkClean(t, st, rep, tmp, logs)
		reqs := e.requests()
		if len(reqs) != 2 || !strings.Contains(lastUser(reqs[1]), "token [secret] in a diagnostic") {
			t.Fatalf("the diagnostic did not reach the model scrubbed (%d calls)", len(reqs))
		}
		train := filepath.Join(rep.Results[0].Session, "log", "train.jsonl")
		if b, err := os.ReadFile(train); err != nil || !strings.Contains(string(b), "[secret]") {
			t.Fatalf("train.jsonl without the scrubbed diagnostic: %v", err)
		}
	})
}

func checkClean(t *testing.T, st *vgstub.Stub, rep *swarm.Report, tmp string, logs []string) {
	t.Helper()
	r := rep.Results[0]
	if r.Status != agent.StatusDone {
		t.Fatalf("result %+v", r)
	}
	if !st.TokenSeen() {
		t.Fatal("the wrapper's token did not reach the tool")
	}
	if hits := grepTree(t, tmp, vgstub.Token); len(hits) > 0 {
		t.Fatalf("token in %v", hits)
	}
	if strings.Contains(rep.Format(), vgstub.Token) || strings.Contains(strings.Join(logs, "\n"), vgstub.Token) {
		t.Fatal("token in the report or the call log")
	}
	if _, err := os.Stat(filepath.Join(r.Session, "log", "train.jsonl")); err != nil {
		t.Fatalf("no train.jsonl: %v", err)
	}
	t.Logf("A25: token reached the tool; not in %s (sessions, FREEHAND_HOME, traces), report, %d log lines", tmp, len(logs))
}

func TestQuoteRoundTrip(t *testing.T) {
	st := vgstub.New(t)
	st.Reply(t, "version", 0, 0, `{"contract_version":"1.4.0","go_version":"go1.26"}`, "")
	v := st.VG()
	got, err := v.Version(context.Background())
	if err != nil || got != "1.4.0" {
		t.Fatalf("%q %v", got, err)
	}
	st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 1, "vg1-fff", "x"), "")
	st.Reply(t, "submit", 0, 0, vgstub.SubmitDone("shop/g1/t1", 1, "rev-1"), "")
	h, err := v.Open(context.Background(), workspace.Task{Index: 2, Title: "it's", Addr: "shop/g1/t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Submit(context.Background(), h, workspace.Result{Title: `say "it's" $HOME`, Summary: "a'b"}); err != nil {
		t.Fatal(err)
	}
	calls := st.Calls()
	last := calls[len(calls)-1]
	if !strings.Contains(last, `--title say "it's" $HOME`) || !strings.Contains(last, `{"summary":"a'b"}`) {
		t.Fatalf("quoting: %s", last)
	}
}
