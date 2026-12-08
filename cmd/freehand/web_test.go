package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
)

// webBinary builds freehand once for the web tests.
func webBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "freehand")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// background runs `freehand web --background` as build and returns its JSON line.
func background(t *testing.T, bin, freehandHome, cwd, build, idle string) map[string]any {
	t.Helper()
	cmd := exec.Command(bin, "web", "--background")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), home.EnvHome+"="+freehandHome, "FREEHAND_WEB_BUILD="+build,
		"FREEHAND_WEB_IDLE_S="+idle)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("web --background: %v\n%s", err, errb.String())
	}
	got := map[string]any{}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &got); err != nil {
		t.Fatalf("not one JSON line: %q", out.String())
	}
	return got
}

func stateIn(t *testing.T, freehandHome string) *webState {
	t.Helper()
	t.Setenv(home.EnvHome, freehandHome)
	return readWebState()
}

func TestWebBackgroundServerIsReusedReplacedKeptWhileBusyAndEndsWhenIdle(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the program")
	}
	bin := webBinary(t)
	fh, cwd := t.TempDir(), t.TempDir()
	t.Setenv(home.EnvHome, fh)
	defer func() {
		if st := readWebState(); st != nil {
			_, _, _ = webCall(st, "/api/shutdown", map[string]any{}, 3*time.Second)
		}
	}()

	first := background(t, bin, fh, cwd, "build-a", "600")
	if first["reused"] != false || first["stale"] != false || !strings.Contains(first["url"].(string), "token=") {
		t.Fatalf("first start: %v", first)
	}
	st := stateIn(t, fh)
	if st == nil || st.Build != "build-a" || st.URL != first["url"] {
		t.Fatalf("web.json: %+v", st)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(home.WebPath()); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("web.json mode: %v %v", fi.Mode(), err)
		}
	}
	if again := background(t, bin, fh, cwd, "build-a", "600"); again["reused"] != true || again["url"] != first["url"] {
		t.Fatalf("same build: %v", again)
	}

	// a terminal keeps the old build working: it is kept and said to be stale
	code, made, err := webCall(st, "/api/sessions", map[string]any{"no_project": true}, 10*time.Second)
	if err != nil || code != 200 {
		t.Fatalf("session: %d %v %v", code, made, err)
	}
	code, term, err := webCall(st, "/api/workbench/terminal", map[string]any{"session": made["id"], "action": "start"},
		10*time.Second)
	if err != nil || code != 200 {
		t.Fatalf("terminal: %d %v %v", code, term, err)
	}
	if kept := background(t, bin, fh, cwd, "build-b", "600"); kept["stale"] != true || kept["url"] != first["url"] {
		t.Fatalf("busy old build: %v", kept)
	}
	_, _, _ = webCall(st, "/api/workbench/terminal", map[string]any{"session": made["id"], "action": "close",
		"id": term["id"]}, 10*time.Second)

	// idle and out of date: replaced by a server of the new build
	second := background(t, bin, fh, cwd, "build-b", "1")
	if second["reused"] != false || second["url"] == first["url"] {
		t.Fatalf("replacement: %v", second)
	}
	if webPing(st) != nil {
		t.Fatal("the old server still answers")
	}
	st2 := stateIn(t, fh)
	if st2 == nil || st2.Build != "build-b" {
		t.Fatalf("web.json after replacement: %+v", st2)
	}

	// nothing running and no page open: it ends by itself and takes web.json with it
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && webPing(st2) != nil {
		time.Sleep(2 * time.Second) // a request is activity: ask less often than the idle time
	}
	if webPing(st2) != nil {
		t.Fatal("the idle server is still running")
	}
	for time.Now().Before(deadline) {
		if _, err := os.Stat(home.WebPath()); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("web.json is left behind")
}

func TestWebJSONPrintsTheAddress(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the program")
	}
	bin := webBinary(t)
	cmd := exec.Command(bin, "web", "--json")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), home.EnvHome+"="+t.TempDir())
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	buf := make([]byte, 4096)
	n, _ := out.Read(buf)
	got := map[string]any{}
	if err := json.Unmarshal(bytes.TrimSpace(buf[:n]), &got); err != nil ||
		!strings.HasPrefix(got["url"].(string), "http://127.0.0.1:") {
		t.Fatalf("--json: %q", buf[:n])
	}
	st := &webState{URL: got["url"].(string), Token: strings.SplitN(got["url"].(string), "token=", 2)[1]}
	if ping := webPing(st); ping == nil || ping["busy"] != false {
		t.Fatalf("ping: %v", ping)
	}
}
