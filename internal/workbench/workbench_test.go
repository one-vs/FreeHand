package workbench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
)

type fakeHost struct {
	sessions map[string]Session
	projects []string
	busy     map[string]bool
	listed   []string
}

func (h *fakeHost) Session(id string) (Session, error) {
	s, ok := h.sessions[id]
	if !ok {
		return Session{}, &Error{Msg: "No such session.", Status: 404, Code: "missing"}
	}
	return s, nil
}
func (h *fakeHost) Projects() []string { return h.projects }
func (h *fakeHost) IdleFolder(folder string) error {
	if h.busy[resolve(folder)] {
		return errors.New("A session is working in this folder.")
	}
	return nil
}
func (h *fakeHost) ListProject(folder string) { h.listed = append(h.listed, folder) }

type env struct {
	t    *testing.T
	wb   *Workbench
	srv  *httptest.Server
	host *fakeHost
	cwd  string // the project folder
}

func setup(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	t.Setenv(home.EnvHome, filepath.Join(root, "home"))
	cwd := filepath.Join(root, "project")
	must(os.MkdirAll(cwd, 0o755))
	cwd = resolve(cwd)
	host := &fakeHost{sessions: map[string]Session{}, projects: []string{cwd}, busy: map[string]bool{}}
	var shell []string
	if runtime.GOOS == "windows" {
		shell = []string{os.Getenv("ComSpec")}
	}
	wb := New(Options{Host: host, Shell: shell})
	srv := httptest.NewServer(wb)
	t.Cleanup(func() {
		srv.Close()
		_ = wb.Close()
	})
	return &env{t: t, wb: wb, srv: srv, host: host, cwd: cwd}
}

// create adds a conversation: in the project, or in a workspace of its own.
func (e *env) create(id string, noProject bool) Session {
	dir := filepath.Join(home.SessionsPath(), id)
	must(os.MkdirAll(dir, 0o700))
	s := Session{ID: id, Dir: dir, Cwd: e.cwd, Project: e.cwd, HasProject: true}
	if noProject {
		s.Cwd = filepath.Join(home.WorkspacesPath(), id)
		must(os.MkdirAll(s.Cwd, 0o700))
		s.Project, s.HasProject = "", false
	}
	e.host.sessions[id] = s
	return s
}

func (e *env) get(action, sid string, args ...string) (int, map[string]any) {
	q := url.Values{}
	if sid != "" {
		q.Set("session", sid)
	}
	for i := 0; i+1 < len(args); i += 2 {
		q.Set(args[i], args[i+1])
	}
	resp, err := http.Get(e.srv.URL + "/api/workbench/" + action + "?" + q.Encode())
	if err != nil {
		e.t.Fatal(err)
	}
	return decode(e.t, resp)
}

func (e *env) post(action, sid string, data map[string]any) (int, map[string]any) {
	body := map[string]any{"session": sid}
	if sid == "" {
		body["session"] = nil
	}
	for k, v := range data {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	resp, err := http.Post(e.srv.URL+"/api/workbench/"+action, "application/json", bytes.NewReader(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	return decode(e.t, resp)
}

func decode(t *testing.T, resp *http.Response) (int, map[string]any) {
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("status %d: %v", resp.StatusCode, err)
	}
	return resp.StatusCode, out
}

func (e *env) ok(status int, data map[string]any) map[string]any {
	t := e.t
	t.Helper()
	if status != 200 {
		t.Fatalf("status %d: %v", status, data)
	}
	return data
}

func status(t *testing.T, want, got int, data map[string]any) {
	t.Helper()
	if got != want {
		t.Fatalf("status %d, want %d: %v", got, want, data)
	}
}

func drafts(t *testing.T, state map[string]any) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal([]byte(state["freehand.drafts"].(string)), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestStateSurvivesAndMergesSeparateDrafts(t *testing.T) {
	e := setup(t)
	e.ok(e.post("state", "", map[string]any{"changes": map[string]any{"freehand.drafts": map[string]any{"a": "first"}, "freehand.sideWidth": "333"}}))
	e.ok(e.post("state", "", map[string]any{"changes": map[string]any{"freehand.drafts": map[string]any{"b": "second"}}}))
	e.ok(e.post("state", "", map[string]any{"changes": map[string]any{"freehand.drafts": map[string]any{"a": "new"}}}))

	// Another server on another port reads the same state.
	other := New(Options{Host: e.host})
	defer other.Close()
	v, err := other.Do("GET", "state", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	state := map[string]any{}
	for k, s := range v.(map[string]string) {
		state[k] = s
	}
	if got := state["freehand.drafts"]; got != `{"a": "new", "b": "second"}` {
		t.Fatalf("drafts stored as %q", got)
	}
	if state["freehand.sideWidth"] != "333" {
		t.Fatal(state)
	}
	st, data := e.post("state", "", map[string]any{"changes": map[string]any{"not-a-preference": "x"}})
	status(t, 400, st, data)
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(home.WorkbenchPath())
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("state file mode %v %v", fi.Mode(), err)
		}
	}
	e.ok(e.post("state", "", map[string]any{"changes": map[string]any{"freehand.drafts": map[string]any{"a": nil}}}))
	d := drafts(t, e.ok(e.get("state", "")))
	if len(d) != 1 || d["b"] != "second" {
		t.Fatal(d)
	}

	resp, err := http.Get(e.srv.URL + "/api/workbench/bootstrap.js")
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(b.String(), "window.freehandSavedState={") || !strings.HasSuffix(b.String(), "};") {
		t.Fatal(b.String())
	}
}

func TestStateBadValuesAreTransactional(t *testing.T) {
	e := setup(t)
	e.ok(e.post("state", "", map[string]any{"changes": map[string]any{"freehand.drafts": map[string]any{"A": "kept"}}}))
	st, data := e.post("state", "", map[string]any{"changes": map[string]any{"freehand.drafts": map[string]any{"A": "bad"}, "freehand.large": 123}})
	status(t, 400, st, data)
	if d := drafts(t, e.ok(e.get("state", ""))); d["A"] != "kept" {
		t.Fatal(d)
	}
	st, data = e.post("state", "", map[string]any{"changes": map[string]any{}, "seq": -1})
	status(t, 400, st, data)
}

func TestOutOfOrderWritesCannotReplaceNewerDraft(t *testing.T) {
	e := setup(t)
	patch := func(seq int, d map[string]any) {
		e.ok(e.post("state", "", map[string]any{"changes": map[string]any{"freehand.drafts": d}, "client": "tab", "seq": seq}))
	}
	patch(2, map[string]any{"A": "new"})
	patch(1, map[string]any{"A": "old", "B": "other"})
	if d := drafts(t, e.ok(e.get("state", ""))); len(d) != 2 || d["A"] != "new" || d["B"] != "other" {
		t.Fatal(d)
	}
	patch(3, map[string]any{"A": nil})
	patch(2, map[string]any{"A": "new"})
	if d := drafts(t, e.ok(e.get("state", ""))); len(d) != 1 || d["B"] != "other" {
		t.Fatal(d)
	}
}

func TestExplorerAndSymlinkBoundaries(t *testing.T) {
	e := setup(t)
	s := e.create("s1", true)
	must(os.MkdirAll(filepath.Join(s.Cwd, "notes"), 0o755))
	must(os.WriteFile(filepath.Join(s.Cwd, "notes", "report.csv"), []byte("name,value\n\"A,B\",\"<script>\"\n"), 0o644))
	linked := os.Symlink(e.cwd, filepath.Join(s.Cwd, "outside")) == nil
	data := e.ok(e.get("files", "s1"))
	items := data["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["name"] != "notes" || items[0].(map[string]any)["directory"] != true {
		t.Fatal(items)
	}
	if linked {
		st, d := e.get("files", "s1", "path", "outside")
		status(t, 403, st, d)
	}
	st, d := e.get("files", "s1", "path", "../")
	status(t, 403, st, d)
	st, d = e.get("files", "s1", "path", "missing")
	status(t, 404, st, d)
	csv := e.ok(e.get("csv", "s1", "path", "notes/report.csv"))
	rows := csv["rows"].([]any)
	if r := rows[1].([]any); r[0] != "A,B" || r[1] != "<script>" {
		t.Fatal(rows)
	}
	if root := e.ok(e.get("files", "s1", "root", "session"))["root"].(string); !strings.HasSuffix(root, "s1") {
		t.Fatal(root)
	}
	st, d = e.get("files", "")
	status(t, 409, st, d)
	st, d = e.get("files", "nobody")
	status(t, 404, st, d)
}

func gitT(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = cwd
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func needGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func TestGitOperationsAndIsolatedWorktree(t *testing.T) {
	needGit(t)
	e := setup(t)
	e.create("s1", false)
	gitT(t, e.cwd, "init", "-b", "main")
	file := filepath.Join(e.cwd, "a space.txt")
	must(os.WriteFile(file, []byte("first\n"), 0o644))
	e.ok(e.post("git", "s1", map[string]any{"action": "stage", "paths": []string{"a space.txt"}}))
	files := e.ok(e.get("git", "s1"))["files"].([]any)
	if files[0].(map[string]any)["index"] != "A" {
		t.Fatal(files)
	}
	e.ok(e.post("git", "s1", map[string]any{"action": "unstage", "paths": []string{"a space.txt"}}))
	if f := e.ok(e.get("git", "s1"))["files"].([]any); f[0].(map[string]any)["index"] != "?" {
		t.Fatal(f)
	}
	gitT(t, e.cwd, "add", ".")
	gitT(t, e.cwd, "commit", "-m", "initial")
	must(os.WriteFile(file, []byte("second\n"), 0o644))
	diff := e.ok(e.get("git-diff", "s1", "path", "a space.txt"))["patch"].(string)
	if !strings.Contains(diff, "+second") || !strings.Contains(diff, "-first") {
		t.Fatal(diff)
	}
	st, d := e.post("git", "s1", map[string]any{"action": "discard", "paths": []string{"a space.txt"}})
	status(t, 400, st, d)
	e.ok(e.post("git", "s1", map[string]any{"action": "discard", "paths": []string{"a space.txt"}, "confirm": true}))
	if b, _ := os.ReadFile(file); strings.ReplaceAll(string(b), "\r", "") != "first\n" {
		t.Fatalf("%q", b)
	}
	st, d = e.post("git", "s1", map[string]any{"action": "stage", "paths": []string{"../outside"}})
	status(t, 403, st, d)

	added := e.ok(e.post("git", "s1", map[string]any{"action": "worktree-add", "branch": "task-isolated"}))
	path := added["path"].(string)
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() || samePath(resolve(path), e.cwd) {
		t.Fatal(path, err)
	}
	if len(e.host.listed) != 1 {
		t.Fatal(e.host.listed)
	}
	if !InRelatedWorktree(e.cwd, filepath.Join(path, "a space.txt")) || InRelatedWorktree(e.cwd, filepath.Join(e.cwd, "a space.txt")) {
		t.Fatal("related worktree check")
	}
	must(os.WriteFile(filepath.Join(path, "a space.txt"), []byte("isolated\n"), 0o644))
	if b, _ := os.ReadFile(file); strings.ReplaceAll(string(b), "\r", "") != "first\n" {
		t.Fatalf("%q", b)
	}
	st, d = e.post("git", "s1", map[string]any{"action": "worktree-remove", "path": path, "confirm": true})
	status(t, 409, st, d)
	gitT(t, path, "restore", "a space.txt")
	e.ok(e.post("git", "s1", map[string]any{"action": "worktree-remove", "path": path, "confirm": true}))
	if _, err := os.Stat(path); err == nil {
		t.Fatal("worktree still there")
	}

	e.host.busy[e.cwd] = true
	st, d = e.post("git", "s1", map[string]any{"action": "stash"})
	status(t, 409, st, d)
}

func TestGitCommitBranchRemoteAndHistory(t *testing.T) {
	needGit(t)
	e := setup(t)
	e.create("s1", false)
	gitT(t, e.cwd, "init", "-b", "main")
	gitT(t, e.cwd, "config", "user.name", "Workbench test")
	gitT(t, e.cwd, "config", "user.email", "workbench@example.invalid")
	gitT(t, e.cwd, "config", "commit.gpgsign", "false")
	gitT(t, e.cwd, "config", "core.hooksPath", filepath.Join(e.cwd, "no-hooks"))
	must(os.WriteFile(filepath.Join(e.cwd, "note.txt"), []byte("hello\n"), 0o644))
	e.ok(e.post("git", "s1", map[string]any{"action": "stage", "paths": []string{"note.txt"}}))
	e.ok(e.post("git", "s1", map[string]any{"action": "commit", "message": "Workbench commit"}))
	state := e.ok(e.get("git", "s1"))
	sha := strings.Split(state["log"].(string), "\t")[0]
	if p := e.ok(e.get("git-commit", "s1", "commit", sha))["patch"].(string); !strings.Contains(p, "+hello") {
		t.Fatal(p)
	}
	st, d := e.get("git-commit", "s1", "commit", "--help")
	status(t, 400, st, d)
	e.ok(e.post("git", "s1", map[string]any{"action": "branch", "branch": "review"}))
	e.ok(e.post("git", "s1", map[string]any{"action": "switch", "branch": "main"}))
	e.ok(e.post("git", "s1", map[string]any{"action": "branch-delete", "branch": "review", "confirm": true}))
	e.ok(e.post("git", "s1", map[string]any{"action": "remote-add", "name": "origin", "url": "https://example.invalid/repo.git", "confirm": true}))
	if r := e.ok(e.get("git", "s1"))["remotes"].([]any); len(r) != 1 || r[0] != "origin" {
		t.Fatal(r)
	}
	summary := e.ok(e.get("git-summary", "s1", "pr", "0"))
	if summary["repo"] != true || summary["branch"] != "main" || summary["web"] != "https://example.invalid/repo" {
		t.Fatal(summary)
	}
	if q := summary["quick"].(map[string]any); q["label"] != "Push" {
		t.Fatal(q)
	}
	e.ok(e.post("git", "s1", map[string]any{"action": "remote-remove", "name": "origin", "confirm": true}))
	if r := e.ok(e.get("git", "s1"))["remotes"].([]any); len(r) != 0 {
		t.Fatal(r)
	}
	st, d = e.post("git", "s1", map[string]any{"action": "remote-add", "name": "bad", "url": "ext::echo bad", "confirm": true})
	status(t, 400, st, d)
	st, d = e.post("git", "s1", map[string]any{"action": "push"})
	status(t, 400, st, d)

	// A folder outside Git.
	e.create("s2", true)
	if s := e.ok(e.get("git-summary", "s2")); s["repo"] != false {
		t.Fatal(s)
	}
}

func TestScriptsBelongToTheProject(t *testing.T) {
	e := setup(t)
	e.create("s1", false)
	e.create("s2", true)
	items := []map[string]any{{"name": "Test", "command": "go test ./...", "setup": false}}
	e.ok(e.post("scripts", "s1", map[string]any{"items": items}))
	got := e.ok(e.get("scripts", "", "folder", e.cwd))
	list := got["items"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["command"] != "go test ./..." || got["project"] != e.cwd {
		t.Fatal(got)
	}
	st, d := e.post("scripts", "s2", map[string]any{"items": items})
	status(t, 409, st, d)
	st, d = e.post("scripts", "s1", map[string]any{"items": []map[string]any{{"name": "x", "command": "a\nb"}}})
	status(t, 400, st, d)
	st, d = e.get("scripts", "", "folder", t.TempDir())
	status(t, 404, st, d)
	e.ok(e.post("scripts", "s1", map[string]any{"items": []any{}}))
	if l := e.ok(e.get("scripts", "s1"))["items"].([]any); len(l) != 0 {
		t.Fatal(l)
	}
}

func TestUnknownActionsGoToFallback(t *testing.T) {
	e := setup(t)
	st, d := e.get("not-a-route", "")
	status(t, 404, st, d)
	wb := New(Options{Fallback: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(418)
		_, _ = w.Write([]byte(`{"from": "fallback"}`))
	})})
	defer wb.Close()
	rec := httptest.NewRecorder()
	wb.ServeHTTP(rec, httptest.NewRequest("GET", "/api/workbench/usage", nil))
	if rec.Code != 418 {
		t.Fatal(rec.Code)
	}
}

// waitFor polls cond for up to 15 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTerminalInteractionInterruptAndOwnerIsolation(t *testing.T) {
	e := setup(t)
	e.create("s1", false)
	e.create("s2", true)
	term := e.ok(e.post("terminal", "s1", map[string]any{"action": "start"}))
	tid := term["id"].(string)
	st, d := e.post("terminal", "s2", map[string]any{"action": "input", "id": tid, "text": "echo wrong\r"})
	status(t, 404, st, d)

	echo, want, long, after, wantAfter := "printf 'term-%s\\n' ready\r", "term-ready", "sleep 30\r",
		"printf 'after-%s\\n' interrupt\r", "after-interrupt"
	if runtime.GOOS == "windows" {
		echo, want, long, after, wantAfter = "set /a 40+2\r", "42", "ping -n 30 127.0.0.1\r", "set /a 6*7+100\r", "142"
	}
	output := func() string {
		items := e.ok(e.get("terminals", "s1", "id", tid))["items"].([]any)
		return items[0].(map[string]any)["output"].(string)
	}
	e.ok(e.post("terminal", "s1", map[string]any{"action": "input", "id": tid, "text": echo}))
	waitFor(t, "terminal output", func() bool { return strings.Contains(output(), want) })
	e.ok(e.post("terminal", "s1", map[string]any{"action": "resize", "id": tid, "rows": 40, "cols": 110}))
	e.ok(e.post("terminal", "s1", map[string]any{"action": "input", "id": tid, "text": long}))
	time.Sleep(300 * time.Millisecond)
	// A Ctrl+C that comes before the command is the terminal's foreground job
	// reaches the shell instead (and the line typed after it is dropped with
	// the input queue): press it again, as a person would.
	interrupted := false
	for try := 0; try < 5 && !interrupted; try++ {
		e.ok(e.post("terminal", "s1", map[string]any{"action": "input", "id": tid, "text": "\x03"}))
		e.ok(e.post("terminal", "s1", map[string]any{"action": "input", "id": tid, "text": after}))
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if strings.Contains(output(), wantAfter) {
				interrupted = true
				break
			}
		}
		if !interrupted && os.Getenv("WB_DEBUG") != "" {
			t.Logf("try %d: %q", try, output())
		}
	}
	if !interrupted {
		t.Fatalf("no output after an interrupt: %q", output())
	}

	// The cursor gives only new output.
	items := e.ok(e.get("terminals", "s1", "id", tid))["items"].([]any)
	cursor := int(items[0].(map[string]any)["cursor"].(float64))
	rest := e.ok(e.get("terminals", "s1", "id", tid, "after", itoa(cursor)))["items"].([]any)
	if r := rest[0].(map[string]any); r["reset"] != false || len(r["output"].(string)) > 200 {
		t.Fatal(r)
	}
	if !e.wb.TerminalsRunning() {
		t.Fatal("terminal not running")
	}
	start := time.Now()
	e.ok(e.post("terminal", "s1", map[string]any{"action": "close", "id": tid}))
	if time.Since(start) > 6*time.Second {
		t.Fatalf("close took %v", time.Since(start))
	}
	if l := e.ok(e.get("terminals", "s1"))["items"].([]any); len(l) != 0 {
		t.Fatal(l)
	}
	if e.wb.TerminalsRunning() {
		t.Fatal("terminal still running")
	}
}

func TestTerminalExitAndCommand(t *testing.T) {
	e := setup(t)
	e.create("s1", false)
	cmd, want := "printf 'cmd-%s\\n' done; exit 3", "cmd-done"
	if runtime.GOOS == "windows" {
		cmd, want = "set /a 500+5 & exit 3", "505"
	}
	term := e.ok(e.post("terminal", "s1", map[string]any{"action": "start", "command": cmd, "name": "build"}))
	if term["name"] != "build" {
		t.Fatal(term)
	}
	tid := term["id"].(string)
	var last map[string]any
	waitFor(t, "exit", func() bool {
		last = e.ok(e.get("terminals", "s1", "id", tid))["items"].([]any)[0].(map[string]any)
		return last["exit"] != nil
	})
	if last["exit"].(float64) != 3 || !strings.Contains(last["output"].(string), want) {
		t.Fatal(last)
	}
	st, d := e.post("terminal", "s1", map[string]any{"action": "input", "id": tid, "text": "x"})
	status(t, 400, st, d)
	e.wb.CloseTerminalsOf("s1")
	if e.wb.TerminalsOf("s1") != 0 {
		t.Fatal("terminals left")
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestDefaultShellStartsAndExits(t *testing.T) {
	e := setup(t)
	e.wb.opt.Shell = nil
	e.create("s1", false)
	tid := e.ok(e.post("terminal", "s1", map[string]any{"action": "start"}))["id"].(string)
	e.ok(e.post("terminal", "s1", map[string]any{"action": "input", "id": tid, "text": "exit\r"}))
	waitFor(t, "the shell to exit", func() bool {
		return e.ok(e.get("terminals", "s1", "id", tid))["items"].([]any)[0].(map[string]any)["exit"] != nil
	})
}

// The git panel of a Virtual Git draft session answers with a message and
// runs no git; the file explorer works in the plain directory.
func TestGitPanelOffInDraft(t *testing.T) {
	e := setup(t)
	s := e.create("d1", false)
	must(os.WriteFile(filepath.Join(s.Dir, "config.json"), []byte(`{"workspace": "vg"}`), 0o644))
	must(os.WriteFile(filepath.Join(e.cwd, "a.txt"), []byte("x\n"), 0o644))
	for _, a := range []string{"git", "git-diff", "git-commit"} {
		code, data := e.get(a, "d1", "path", "a.txt", "commit", "abcd")
		status(t, http.StatusConflict, code, data)
		if !strings.Contains(fmt.Sprint(data), "Virtual Git draft") {
			t.Fatalf("%s: %v", a, data)
		}
	}
	code, data := e.post("git", "d1", map[string]any{"action": "stage", "paths": []string{"a.txt"}})
	status(t, http.StatusConflict, code, data)
	e.ok(e.get("files", "d1"))
	if _, err := os.Stat(filepath.Join(e.cwd, ".git")); err == nil {
		t.Fatal("a .git appeared")
	}
}
