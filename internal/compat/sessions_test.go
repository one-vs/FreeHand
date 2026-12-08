// Package compat checks that sessions recorded under testdata/compat and sessions
// written by this build can be read and continued by each other.
package compat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/provider/golden"
	"github.com/tidwall/gjson"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fhcompat")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "freehand")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, "github.com/one-vs/freehand-go/cmd/freehand")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func sseText(text string) golden.Reply {
	ev := func(kind, data string) golden.SSEEvent {
		k := kind
		return golden.SSEEvent{Event: &k, Data: json.RawMessage(data)}
	}
	t, _ := json.Marshal(text)
	msg := fmt.Sprintf(`{"type": "message", "id": "m1", "role": "assistant", "status": "completed", "content": [{"type": "output_text", "text": %s, "annotations": []}]}`, t)
	return golden.Reply{Status: 200, ContentType: "text/event-stream", SSE: []golden.SSEEvent{
		ev("response.output_item.done", `{"type": "response.output_item.done", "output_index": 0, "item": `+msg+`}`),
		ev("response.completed", `{"type": "response.completed", "response": {"id": "r1", "status": "completed", "model": "fake", "output": [], "usage": {"input_tokens": 10, "output_tokens": 2}}}`),
	}}
}

func run(t *testing.T, home, cwd string, args ...string) (int, string, string) {
	t.Helper()
	c := exec.Command(binary, args...)
	c.Dir = cwd
	c.Env = append(os.Environ(), "FREEHAND_HOME="+home, "OPENAI_API_KEY=sk-test-not-real")
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	rc := 0
	if ee, ok := err.(*exec.ExitError); ok {
		rc = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return rc, out.String(), errb.String()
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// install puts a recorded session into a fresh home, pointed at work and url.
func install(t *testing.T, name, url string) (home, work, id string) {
	t.Helper()
	src := filepath.Join("..", "..", "testdata", "compat", "sessions", name)
	rec, err := os.ReadFile(filepath.Join(src, "recorded.json"))
	if err != nil {
		t.Skip("no recorded sessions")
	}
	id = gjson.GetBytes(rec, "id").String()
	home, work = t.TempDir(), t.TempDir()
	d := filepath.Join(home, "sessions", id)
	copyDir(t, filepath.Join(src, id), d)
	cfgPath := filepath.Join(d, "config.json")
	raw, _ := os.ReadFile(cfgPath)
	cfg, err := config.ParseDoc(raw)
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg.Set("workdir", work)
	_ = cfg.Set("api_base", url+"/v1")
	if err := config.WriteSessionConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	return home, work, id
}

func items(t *testing.T, home, id string) []gjson.Result {
	raw, err := os.ReadFile(filepath.Join(home, "sessions", id, "transcript.json"))
	if err != nil {
		t.Fatal(err)
	}
	return gjson.GetBytes(raw, "items").Array()
}

func TestResumeRecordedSessions(t *testing.T) {
	for _, tc := range []struct{ name, earlier string }{
		{"simple", "hello from the reference"},
		{"tools", "echo hi > a.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := golden.NewServer(t, sseText("go continued"))
			home, work, id := install(t, tc.name, srv.URL)
			before := len(items(t, home, id))
			rc, out, errs := run(t, home, work, "--resume", id, "-p", "next message")
			if rc != 0 || !strings.Contains(out, "go continued") {
				t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
			}
			got := srv.Received()
			if len(got) != 1 {
				t.Fatalf("%d requests", len(got))
			}
			body := string(got[0].Body)
			if !strings.Contains(body, tc.earlier) || !strings.Contains(body, "next message") {
				t.Fatalf("request lacks the earlier conversation: %s", body)
			}
			if after := len(items(t, home, id)); after <= before {
				t.Fatalf("transcript did not grow: %d -> %d", before, after)
			}
			rc, out, _ = run(t, home, work, "sessions", "list", "--all")
			if rc != 0 || !strings.Contains(out, id) {
				t.Fatalf("list rc=%d %q", rc, out)
			}
			if rc, out, _ = run(t, home, work, "sessions", "export", id); rc != 0 || !strings.Contains(out, "go continued") {
				t.Fatalf("export rc=%d %q", rc, out)
			}
		})
	}
}

func TestContinueRecordedSession(t *testing.T) {
	srv := golden.NewServer(t, sseText("continued here"))
	home, work, id := install(t, "simple", srv.URL)
	// -c picks the latest session of the directory it was started in.
	d := filepath.Join(home, "sessions", id, "session.json")
	raw, _ := os.ReadFile(d)
	doc, _ := config.ParseDoc(raw)
	_ = doc.Set("cwd", work)
	_ = os.WriteFile(d, append(doc.Bytes(), '\n'), 0o644)
	rc, out, errs := run(t, home, work, "-c", "-p", "again")
	if rc != 0 || !strings.Contains(out, "continued here") {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
}

// TestReferenceReadsGoSession runs testdata/compat/gen/gen.py check (FREEHAND_COMPAT_PY=1).
func TestReferenceReadsGoSession(t *testing.T) {
	if os.Getenv("FREEHAND_COMPAT_PY") == "" {
		t.Skip("set FREEHAND_COMPAT_PY=1 to run testdata/compat/gen/gen.py check")
	}
	srv := golden.NewServer(t, sseText("made by go"))
	home, work := t.TempDir(), t.TempDir()
	if rc, _, errs := run(t, home, work, "--api-base", srv.URL+"/v1", "-p", "created in go"); rc != 0 {
		t.Fatal(errs)
	}
	gen := filepath.Join("..", "..", "testdata", "compat", "gen", "gen.py")
	py := "python3"
	if runtime.GOOS == "windows" {
		py = "python"
	}
	out, err := exec.Command(py, gen, "check", home).Output()
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	res := gjson.ParseBytes(out[bytes.LastIndexByte(bytes.TrimRight(out, "\n"), '\n')+1:])
	for _, k := range []string{"list", "export", "resume"} {
		if res.Get(k+".rc").Int() != 0 {
			t.Errorf("%s: %s", k, res.Get(k).Raw)
		}
	}
	if !strings.Contains(res.Get("export.stdout").String(), "made by go") {
		t.Errorf("export: %s", res.Get("export").Raw)
	}
	req := res.Get("resume.request").Raw
	if !strings.Contains(req, "made by go") || !strings.Contains(req, "continue please") {
		t.Errorf("resumed request lacks the conversation: %s", req)
	}
}
