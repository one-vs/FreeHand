package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

func TestREPLCommandsThatNeedNoModel(t *testing.T) {
	e := newEnv(t)
	script := strings.Join([]string{
		"/help", "/status", "/usage", "/model", "/effort", "/effort sideways", "/effort low", "/skills", "/mcp",
		"/rename", "/rename Named here", "/theme", "/copy x", "/copy", "/fork", "/rewind", "/resume", "/quit",
	}, "\n") + "\n"
	rc, out, errs := e.run(t, script)
	if rc != 0 {
		t.Fatalf("rc=%d %s", rc, errs)
	}
	wantIn(t, out,
		"/undo", // the help lists the commands
		"Model        ", "Credentials  OPENAI_API_KEY in the environment (in use)", "Session      ",
		"This session: 0 model calls",
		"(/model NAME switches to another model)",
		"Reasoning effort: ",
		"takes the effort ",
		"Reasoning effort: low (offered: ",
		"No skills: `freehand skills` says where they go.",
		"No MCP servers.",
		"Usage: /rename <title>", "Renamed: Named here",
		"/theme belongs to the full-screen interface",
		"Use /copy or /copy N",
		"No reply to show yet.",
		"Nothing to fork yet: send a message first.",
		"Nothing to rewind yet.",
		"No other session in this directory.",
	)
	dirs, _ := filepath.Glob(filepath.Join(e.home, "sessions", "*"))
	if len(dirs) != 1 {
		t.Fatalf("sessions %v", dirs)
	}
	if in, _ := session.ReadInfo(dirs[0]); in.Title != "Named here" {
		t.Fatalf("title %q", in.Title)
	}
	cfg, _ := os.ReadFile(filepath.Join(dirs[0], "config.json"))
	if gjson.GetBytes(cfg, "reasoning_effort").String() != "low" {
		t.Fatalf("config.json after /effort low: %s", cfg)
	}
}

func TestREPLModelSwitchIsSavedForTheSession(t *testing.T) {
	e := newEnv(t)
	rc, out, errs := e.run(t, "/model gpt-6-luna\n/model\n/quit\n")
	if rc != 0 {
		t.Fatalf("rc=%d %s", rc, errs)
	}
	wantIn(t, out, "Model: gpt-6-luna")
	dirs, _ := filepath.Glob(filepath.Join(e.home, "sessions", "*"))
	cfg, _ := os.ReadFile(filepath.Join(dirs[0], "config.json"))
	if gjson.GetBytes(cfg, "model").String() != "gpt-6-luna" || gjson.GetBytes(cfg, "context_window").Int() != 272000 {
		t.Fatalf("config.json after /model: %s", cfg)
	}
}

func TestREPLRewindPutsBackFilesAndConversation(t *testing.T) {
	e := newEnv(t, sseBash("echo changed > f.txt"), sseText("edited"), sseText("again"))
	f := filepath.Join(e.cwd, "f.txt")
	if err := os.WriteFile(f, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	export := filepath.Join(t.TempDir(), "out.md") // outside the folder: a file there would be rewound too
	script := "edit f.txt\n/export " + export + "\n/copy\n/rewind\n1\n1\n/rewind\nonce more\n/quit\n"
	rc, out, errs := e.run(t, script)
	if rc != 0 {
		t.Fatalf("rc=%d %s", rc, errs)
	}
	wantIn(t, out, "Saved "+export, "edited",
		"Rewind to before “edit f.txt”:", "1  Restore code and conversation",
		"Your message was: edit f.txt", "Rewound to before “edit f.txt”: the conversation and 1 file.")
	if b, _ := os.ReadFile(f); strings.ReplaceAll(string(b), "\r", "") != "original\n" {
		t.Fatalf("f.txt after the rewind %q", b)
	}
	if b, _ := os.ReadFile(export); !strings.Contains(string(b), "## You") || !strings.Contains(string(b), "edit f.txt") {
		t.Fatalf("export %q", b)
	}
	got := e.srv.Received()
	last := string(got[len(got)-1].Body)
	if strings.Contains(last, "edit f.txt") || !strings.Contains(last, "once more") || !strings.Contains(last, "<context>") {
		t.Fatalf("the request after rewinding everything: %s", last)
	}
}

func TestREPLRewindOfTheConversationOnlyKeepsTheFiles(t *testing.T) {
	e := newEnv(t, sseBash("echo changed > f.txt"), sseText("edited"), sseText("noted"))
	f := filepath.Join(e.cwd, "f.txt")
	if err := os.WriteFile(f, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out, errs := e.run(t, "edit f.txt\n/rewind 1\n2\nnext\n/quit\n")
	if rc != 0 {
		t.Fatalf("rc=%d %s", rc, errs)
	}
	wantIn(t, out, "2  Restore conversation — keep the files as they are",
		"Rewound to before “edit f.txt”: the conversation; the files stay as they are.")
	if b, _ := os.ReadFile(f); strings.ReplaceAll(string(b), "\r", "") != "changed\n" {
		t.Fatalf("f.txt %q", b)
	}
	got := e.srv.Received()
	if last := string(got[len(got)-1].Body); !strings.Contains(last, "the files kept the changes made after it: f.txt") {
		t.Fatalf("the model is not told the files stayed: %s", last)
	}
}

func TestREPLForkNewAndResume(t *testing.T) {
	e := newEnv(t, sseText("first reply"))
	rc, out, errs := e.run(t, "hello\n/fork\n/resume\n1\n/new\n/quit\n")
	if rc != 0 {
		t.Fatalf("rc=%d %s", rc, errs)
	}
	wantIn(t, out, "first reply", "Forked into ", "Switch to which session? (number)", "Resumed ", "New session ")
	dirs, _ := filepath.Glob(filepath.Join(e.home, "sessions", "*"))
	if len(dirs) != 3 {
		t.Fatalf("sessions %v", dirs)
	}
	forks := 0
	for _, d := range dirs {
		if in, _ := session.ReadInfo(d); strings.HasSuffix(in.Title, "(branch)") {
			forks++
		}
	}
	if forks != 1 {
		t.Fatalf("%d forks among %v", forks, dirs)
	}
}

func TestREPLDiffAllAndAnUndoThatIsDeclined(t *testing.T) {
	e := newEnv(t, sseBash("echo changed > f.txt"), sseText("edited"))
	f := filepath.Join(e.cwd, "f.txt")
	if err := os.WriteFile(f, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out, errs := e.run(t, "/diff\n/undo\nedit f.txt\n/diff all\n/undo\nn\n/quit\n")
	if rc != 0 {
		t.Fatalf("rc=%d %s", rc, errs)
	}
	wantIn(t, out, "Nothing to compare with yet", "Nothing to undo in this session.", "+changed",
		"Restore the files to how they were before “edit f.txt”:", "Kept.")
	if b, _ := os.ReadFile(f); strings.ReplaceAll(string(b), "\r", "") != "changed\n" {
		t.Fatalf("f.txt after a declined undo %q", b)
	}
}

func TestGroupIntAndCostText(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -1234: "-1,234"} {
		if got := groupInt(n); got != want {
			t.Errorf("groupInt(%d) = %q, want %q", n, got, want)
		}
	}
	if got := costText(gjson.Parse(`{"cost_known":false}`)); got != "cost unknown" {
		t.Fatalf("costText %q", got)
	}
	if got := costText(gjson.Parse(`{"cost_usd":1.234}`)); got != "$1.23 at API prices" {
		t.Fatalf("costText %q", got)
	}
	if orRaw(gjson.Parse(`{}`).Get("x"), "d") != "d" || orRaw(gjson.Parse(`{"x":[1]}`).Get("x"), "d") != "[1]" {
		t.Fatal("orRaw")
	}
}
