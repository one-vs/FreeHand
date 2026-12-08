package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/workspace/vgstub"
	"github.com/tidwall/gjson"
)

// vgSettings writes config.json selecting the vg workspace with the stub.
func vgSettings(t *testing.T, st *vgstub.Stub, extra map[string]any) {
	t.Helper()
	s := map[string]any{"workspace": "vg", "vg": map[string]any{"run": []string{st.Wrap}, "bin": st.Bin,
		"drafts": st.Drafts, "addr": "shop/g1/t1"}}
	for k, v := range extra {
		s[k] = v
	}
	raw, _ := json.Marshal(s)
	if err := os.MkdirAll(filepath.Dir(config.SettingsPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.SettingsPath(), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return // vg runs through WSL there; the tests check that it does not run at all
	}
	// The workspace the commands will build from these settings must run the
	// stub and nothing else: a key that is not read would fall back to a vg
	// found on PATH.
	v, done, err := newVG(context.Background(), workspaceConfig(nil), "guard")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	st.Check(t, v)
}

func runApp(t *testing.T, cwd string, argv ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	a := &app{stdin: strings.NewReader(""), stdout: &out, stderr: &errb, cwd: cwd}
	rc := a.main(argv)
	return rc, out.String(), errb.String()
}

// V.5: doctor names the workspace: worktree by default; vg with the contract
// version through the wrapper, or the refusal of the local executor on
// Windows.
func TestWorkspaceDoctor(t *testing.T) {
	t.Setenv(home.EnvHome, t.TempDir())
	_, out, _ := runApp(t, t.TempDir(), "doctor")
	if !strings.Contains(out, "workspace") || !strings.Contains(out, "worktree (") {
		t.Fatalf("doctor:\n%s", out)
	}
	st := vgstub.New(t)
	st.Reply(t, "version", 0, 0, `{"contract_version":"1.4.0","go_version":"go1.26"}`, "")
	vgSettings(t, st, nil)
	_, out, _ = runApp(t, t.TempDir(), "doctor")
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, " workspace ") {
			line = l
		}
	}
	if runtime.GOOS == "windows" {
		if !strings.Contains(line, "✗") || !strings.Contains(line, `"executor": "wsl"`) {
			t.Fatalf("workspace row %q", line)
		}
		if len(st.Calls()) != 0 {
			t.Fatalf("vg ran with the local executor on Windows: %q", st.Calls())
		}
	} else if !strings.Contains(line, "✓") || !strings.Contains(line, "vg: contract 1.4.0, wrapper "+st.Wrap) {
		t.Fatalf("workspace row %q", line)
	}
	t.Logf("doctor: %s", strings.TrimSpace(line))
}

// The vg workspace hands a draft in at the end of a headless run: an
// interactive session and a resumed one are refused; on Windows the local
// executor is refused before anything runs.
func TestWorkspaceVGRefusals(t *testing.T) {
	t.Setenv(home.EnvHome, t.TempDir())
	st := vgstub.New(t)
	cwd := t.TempDir()
	rc, _, errs := runApp(t, cwd, "--workspace", "vg")
	if rc != 2 || !strings.Contains(errs, "headless run") {
		t.Fatalf("interactive: rc=%d %q", rc, errs)
	}
	rc, _, errs = runApp(t, cwd, "--workspace", "vg", "-c", "-p", "go on")
	if rc != 2 || !strings.Contains(errs, "headless run") {
		t.Fatalf("continue: rc=%d %q", rc, errs)
	}
	if runtime.GOOS != "windows" {
		return
	}
	vgSettings(t, st, nil)
	t.Setenv("FH_TEST_KEY", "sk-test-not-real")
	rc, _, errs = runApp(t, cwd, "--provider", "openai-chat", "--api-base", "http://127.0.0.1:9/v1", "--model", "fake",
		"--api-key-env", "FH_TEST_KEY", "-p", "do it")
	if rc != 2 || !strings.Contains(errs, `"executor": "wsl"`) {
		t.Fatalf("-p on Windows with the local executor: rc=%d %q", rc, errs)
	}
	repo := t.TempDir()
	for name, body := range map[string]string{"plan.md": "Plan.\n", "tasks.md": "## shop/g1/t1\nDo it.\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rc, _, errs = runApp(t, repo, "swarm", "--plan", "plan.md", "--tasks", "tasks.md")
	if rc != 2 || !strings.Contains(errs, `"executor": "wsl"`) {
		t.Fatalf("swarm on Windows with the local executor: rc=%d %q", rc, errs)
	}
	if len(st.Calls()) != 0 {
		t.Fatalf("vg ran: %q", st.Calls())
	}
}

// `freehand -p --workspace vg` leases vg.addr, works in its draft and hands
// it in; `freehand swarm --workspace vg` does so per task (POSIX: the stub
// runs through bash with the local executor).
func TestWorkspaceVGCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the vg workspace on Windows needs the wsl executor; see TestWorkspaceVGRefusals")
	}
	eng := &chatEngine{}
	srv := httptest.NewServer(eng)
	defer srv.Close()
	t.Setenv(home.EnvHome, t.TempDir())
	t.Setenv("FH_TEST_KEY", "sk-test-not-real")
	st := vgstub.New(t)
	st.Reply(t, "next", 0, 0, vgstub.Next("shop/g1/t1", 4, "vg1-aaa", "Rename Foo"), "")
	st.Reply(t, "submit", 0, 0, vgstub.SubmitDone("shop/g1/t1", 4, "rev-3"), "")
	vgSettings(t, st, nil)
	common := []string{"--provider", "openai-chat", "--api-base", srv.URL + "/v1", "--model", "fake", "--api-key-env", "FH_TEST_KEY"}
	cwd := t.TempDir()
	rc, out, errs := runApp(t, cwd, append(common, "-p", "Rename it")...)
	if rc != 0 || !strings.Contains(out, "all checks passed") || !strings.Contains(out, "rev-3") {
		t.Fatalf("-p: rc=%d out=%q err=%q", rc, out, errs)
	}
	if len(eng.bodies) != 1 {
		t.Fatalf("%d requests", len(eng.bodies))
	}
	body := eng.bodies[0]
	if !strings.Contains(gjson.GetBytes(body, "tools.0.function.description").String(), "Virtual Git draft") {
		t.Errorf("tool description without the note")
	}
	if u := gjson.GetBytes(body, "messages.1.content").String(); !strings.Contains(u, "Rename it") || !strings.Contains(u, "Rename Foo") {
		t.Errorf("task message %q", u)
	}
	calls := st.Calls()
	if len(calls) != 3 || !strings.HasPrefix(calls[0], "task next --addr shop/g1/t1") ||
		!strings.HasPrefix(calls[2], "task submit") || !hasWords(calls[2], "--generation", "4") {
		t.Fatalf("calls %q", calls)
	}
	if _, err := os.Stat(filepath.Join(cwd, ".git")); err == nil {
		t.Error("git ran in the cwd")
	}

	repo := t.TempDir()
	for name, body := range map[string]string{"plan.md": "Plan.\n", "tasks.md": "## shop/g1/t1\nDo one.\n\n## shop/g1/t2\nDo two.\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rc, out, errs = runApp(t, repo, append(common, "swarm", "--plan", "plan.md", "--tasks", "tasks.md")...)
	if rc != 0 || !strings.Contains(out, "task shop/g1/t1") || !strings.Contains(out, "Drafts were handed in") {
		t.Fatalf("swarm: rc=%d out=%q err=%q", rc, out, errs)
	}
	n := 0
	for _, c := range st.Calls() {
		if strings.HasPrefix(c, "task next --addr shop/g1/t2") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the second task was not leased by its address: %q", st.Calls())
	}
}

func hasWords(s string, words ...string) bool {
	return strings.Contains(" "+s+" ", " "+strings.Join(words, " ")+" ")
}
