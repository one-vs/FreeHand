package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/calltrace"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/provider/golden"
	"github.com/one-vs/freehand-go/internal/session"
)

// onlySessionID is the ID of the one session in e's home.
func (e *env) onlySessionID(t *testing.T) string {
	t.Helper()
	ids, _ := os.ReadDir(filepath.Join(e.home, "sessions"))
	if len(ids) != 1 {
		t.Fatalf("sessions %v", ids)
	}
	return ids[0].Name()
}

func TestTraceCommandShowsRebuildsAndVerifiesTheCalls(t *testing.T) {
	e := newEnv(t, sseText("hello there"))
	if rc, _, errs := e.run(t, "", "-p", "say hi"); rc != 0 {
		t.Fatal(errs)
	}
	id := e.onlySessionID(t)

	rc, out, errs := e.run(t, "", "trace")
	if rc != 0 || !strings.Contains(out, id+" · 1 requests (0 failed) · 0 context edits") ||
		!strings.Contains(out, "ok · 10 in, 2 out") || !strings.Contains(out, "--verify checks them all") {
		t.Fatalf("summary rc=%d out=%q err=%q", rc, out, errs)
	}

	rc, out, errs = e.run(t, "", "trace", id[:12], "--request", "1")
	sent := e.srv.Received()[0].Body
	if ok, diff := golden.Equal([]byte(out), sent); rc != 0 || !ok {
		t.Fatalf("--request 1 is not what was sent (rc=%d err=%q): %s", rc, errs, diff)
	}
	if !strings.HasPrefix(out, "{\n \"") {
		t.Fatalf("not laid out with a one-space indent: %.40q", out)
	}

	file := filepath.Join(t.TempDir(), "req.json")
	if rc, out, _ = e.run(t, "", "trace", id, "--request", "1", "-o", file); rc != 0 ||
		strings.TrimSpace(out) != "Request 1 written to "+file {
		t.Fatalf("-o rc=%d out=%q", rc, out)
	}
	if b, _ := os.ReadFile(file); !strings.Contains(string(b), "say hi") {
		t.Fatalf("file %q", b)
	}

	if rc, out, _ = e.run(t, "", "trace", id, "--verify"); rc != 0 ||
		strings.TrimSpace(out) != "1 of 1 requests rebuild exactly as sent" {
		t.Fatalf("--verify rc=%d out=%q", rc, out)
	}
	if rc, _, errs = e.run(t, "", "trace", id, "--request", "9"); rc != 1 || !strings.Contains(errs, "No request 9; this session has 1 to 1.") {
		t.Fatalf("--request 9 rc=%d err=%q", rc, errs)
	}

	// A blob changed after the fact: the request no longer rebuilds to what was sent.
	blobs := filepath.Join(calltrace.Dir(filepath.Join(e.home, "sessions", id)), "blobs.jsonl")
	b, err := os.ReadFile(blobs)
	if err != nil || !strings.Contains(string(b), "say hi") {
		t.Fatalf("blobs %v", err)
	}
	if err := os.WriteFile(blobs, []byte(strings.ReplaceAll(string(b), "say hi", "say ho")), 0o644); err != nil {
		t.Fatal(err)
	}
	if rc, out, _ = e.run(t, "", "trace", id, "--verify"); rc != 1 || !strings.Contains(out, "these do not: 1") {
		t.Fatalf("--verify of a changed trace rc=%d out=%q", rc, out)
	}
	if rc, out, _ = e.run(t, "", "trace", id, "--request", "1", "-o", file); rc != 0 ||
		!strings.Contains(out, "(it does NOT match the recorded hash)") {
		t.Fatalf("-o of a changed trace rc=%d out=%q", rc, out)
	}

	if err := os.RemoveAll(filepath.Dir(blobs)); err != nil {
		t.Fatal(err)
	}
	if rc, _, errs = e.run(t, "", "trace", id); rc != 1 || !strings.Contains(errs, "has no call trace") {
		t.Fatalf("no trace rc=%d err=%q", rc, errs)
	}
	if rc, _, errs = e.run(t, "", "trace", "nosuchsession"); rc != 1 || !strings.Contains(errs, "No single session matches") {
		t.Fatalf("unknown ID rc=%d err=%q", rc, errs)
	}
	e.cwd = t.TempDir()
	if rc, _, errs = e.run(t, "", "trace"); rc != 1 || !strings.Contains(errs, "No session here yet") {
		t.Fatalf("no session here rc=%d err=%q", rc, errs)
	}
}

func writeSkill(t *testing.T, root, dir, name, description string) string {
	t.Helper()
	p := filepath.Join(root, dir, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("---\nname: "+name+"\ndescription: "+description+"\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSkillsCommandListsWhatASessionHereIsToldAbout(t *testing.T) {
	e := newEnv(t)
	rc, out, _ := e.run(t, "", "skills")
	if rc != 0 || !strings.Contains(out, "No skills.") || !strings.Contains(out, filepath.Join(e.home, "skills")) ||
		!strings.Contains(out, "This folder is not trusted") {
		t.Fatalf("no skills rc=%d out=%q", rc, out)
	}

	mine := writeSkill(t, filepath.Join(e.home, "skills"), "mine", "release-notes", "Write release notes")
	theirs := writeSkill(t, filepath.Join(e.cwd, ".agents", "skills"), "proj", "deploy", "Deploy the project")
	if err := session.SetTrust(e.cwd, true); err != nil {
		t.Fatal(err)
	}
	rc, out, _ = e.run(t, "", "skills")
	for _, want := range []string{"release-notes  Write release notes\n    " + mine, "deploy  Deploy the project\n    " + theirs} {
		if rc != 0 || !strings.Contains(out, want) {
			t.Fatalf("trusted: missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "not trusted") || strings.Contains(out, "No skills") {
		t.Fatalf("trusted folder: %q", out)
	}

	if err := session.SetTrust(e.cwd, false); err != nil {
		t.Fatal(err)
	}
	rc, out, _ = e.run(t, "", "skills")
	if rc != 0 || !strings.Contains(out, "release-notes") || strings.Contains(out, "deploy") ||
		!strings.Contains(out, "This folder is not trusted, so its own skills are left out.") {
		t.Fatalf("untrusted rc=%d out=%q", rc, out)
	}
}

// fakeSession writes a session with the given use, last used at updated.
func fakeSession(t *testing.T, freehandHome, id, model, meta string, updated time.Time) {
	t.Helper()
	d := filepath.Join(freehandHome, "sessions", id)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(d, "session.json"):    `{"id": "` + id + `", "cwd": "/x", "created": "2026-12-01T10:00:00+0000"}`,
		filepath.Join(d, "config.json"):     `{"model": "` + model + `"}`,
		home.Session(d).Meta():              meta,
		filepath.Join(d, "transcript.json"): `{"items": []}`,
	}
	for p, body := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(home.Session(d).Meta(), updated, updated); err != nil {
		t.Fatal(err)
	}
}

func TestStatsCommandAddsUpTheSessionsOfThePeriod(t *testing.T) {
	e := newEnv(t)
	if rc, out, _ := e.run(t, "", "stats"); rc != 0 ||
		out != "Token use in the last 7 days (Freehand sessions)\nNothing recorded in this period.\n" {
		t.Fatalf("empty rc=%d out=%q", rc, out)
	}
	now := time.Now()
	fakeSession(t, e.home, "20261201-100000-aaaaaa", "gpt-6.1-sol", `{"turn": 2, "model_calls": 3, "input_tokens": 1500000, `+
		`"cached_tokens": 750000, "output_tokens": 20000, "cost_usd": 1234.5}`, now.Add(-time.Hour))
	fakeSession(t, e.home, "20261201-110000-bbbbbb", "gpt-6.1-sol", `{"turn": 1, "model_calls": 1, "input_tokens": 500000, `+
		`"cached_tokens": 0, "output_tokens": 5000, "cost_usd": 0.5}`, now.Add(-2*time.Hour))
	fakeSession(t, e.home, "20261201-120000-cccccc", "my-local-model", `{"turn": 1, "model_calls": 2, "input_tokens": 1000, `+
		`"cached_tokens": 0, "output_tokens": 100, "cost_usd": 0, "cost_known": false}`, now.Add(-3*time.Hour))
	fakeSession(t, e.home, "20261101-120000-dddddd", "gpt-6.1-sol", `{"turn": 1, "model_calls": 50, "input_tokens": 9000000, `+
		`"cached_tokens": 0, "output_tokens": 9000, "cost_usd": 99}`, now.Add(-30*24*time.Hour))

	rc, out, _ := e.run(t, "", "stats")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if rc != 0 || len(lines) != 3 || !strings.HasPrefix(lines[1], "          sessions   calls     input") {
		t.Fatalf("by tool rc=%d out=%q", rc, out)
	}
	if want := "Freehand         3       6     2.00M     37%    0.025M  $1,235.00 + unpriced"; lines[2] != want {
		t.Fatalf("by tool:\n got %q\nwant %q", lines[2], want)
	}

	rc, out, _ = e.run(t, "", "stats", "--by-model", "--days", "60")
	lines = strings.Split(strings.TrimRight(out, "\n"), "\n")
	if rc != 0 || lines[0] != "Token use in the last 60 days (Freehand sessions)" || len(lines) != 4 {
		t.Fatalf("by model rc=%d out=%q", rc, out)
	}
	if got := strings.Join(strings.Fields(lines[2]), " "); got != "Freehand · gpt-6.1-sol 3 54 11.00M 7% 0.034M $1,334.00" {
		t.Fatalf("priced row %q", lines[2])
	}
	if got := strings.Join(strings.Fields(lines[3]), " "); got != "Freehand · my-local-model 1 2 0.00M 0% 0.000M $0.00 + unpriced" {
		t.Fatalf("unpriced row %q", lines[3])
	}
	if strings.Index(lines[2], "11.00M") != strings.Index(lines[3], "0.00M")-1 {
		t.Fatalf("columns not aligned:\n%s\n%s", lines[2], lines[3])
	}
}

func TestSessionsExportHTMLWritesAWebPage(t *testing.T) {
	e := newEnv(t, sseText("the **answer**"))
	if rc, _, errs := e.run(t, "", "-p", "a question <b>"); rc != 0 {
		t.Fatal(errs)
	}
	id := e.onlySessionID(t)
	rc, out, errs := e.run(t, "", "sessions", "export", id, "--html")
	if rc != 0 || !strings.HasPrefix(out, "<!doctype html>") || !strings.Contains(out, "a question &lt;b&gt;") ||
		!strings.Contains(out, "<strong>answer</strong>") || !strings.Contains(out, id) {
		t.Fatalf("--html rc=%d err=%q out=%.300q", rc, errs, out)
	}
	file := filepath.Join(t.TempDir(), "s.HTML")
	rc, out, _ = e.run(t, "", "sessions", "export", id, "-o", file)
	b, _ := os.ReadFile(file)
	if rc != 0 || strings.TrimSpace(out) != "Exported to "+file || !strings.HasPrefix(string(b), "<!doctype html>") ||
		!strings.HasSuffix(string(b), "</html>\n") {
		t.Fatalf("-o FILE.HTML rc=%d out=%q file=%.80q", rc, out, b)
	}
	md := filepath.Join(t.TempDir(), "s.md")
	if rc, _, _ = e.run(t, "", "sessions", "export", id, "-o", md); rc != 0 {
		t.Fatal(rc)
	}
	if b, _ := os.ReadFile(md); strings.Contains(string(b), "<!doctype") || !strings.Contains(string(b), "## Model") {
		t.Fatalf("markdown export %.200q", b)
	}
}
