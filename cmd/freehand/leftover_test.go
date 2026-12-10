package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/session"
)

// -c --fork -p goes on in a copy of the session; the session continued is
// left as it was.
func TestAHeadlessRunWithForkGoesOnInACopy(t *testing.T) {
	e := newEnv(t, sseText("first"), sseText("second"))
	if rc, _, errs := e.run(t, "", "-p", "one"); rc != 0 {
		t.Fatal(errs)
	}
	before := session.Matches("")
	if len(before) != 1 {
		t.Fatalf("sessions %v", before)
	}
	rc, out, errs := e.run(t, "", "-c", "--fork", "-p", "two")
	if rc != 0 || !strings.Contains(out, "second") {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
	raw, _ := os.ReadFile(filepath.Join(before[0], "transcript.json"))
	if strings.Contains(string(raw), "two") {
		t.Fatal("the message went to the session continued, not to a copy")
	}
	after := session.Matches("")
	if len(after) != 2 {
		t.Fatalf("sessions after the fork: %v", after)
	}
	if !strings.Contains(errs, "Forked") {
		t.Fatalf("stderr %q", errs)
	}
}

// The Markdown export of a headless run has its task as the person's first
// message.
func TestTheExportOfAHeadlessRunHasItsTask(t *testing.T) {
	e := newEnv(t, sseText("done it"))
	if rc, _, errs := e.run(t, "", "-p", "rename the widget"); rc != 0 {
		t.Fatal(errs)
	}
	found := session.Matches("")
	if len(found) != 1 {
		t.Fatalf("sessions %v", found)
	}
	md := session.ExportMarkdown(found[0], 0)
	you := strings.Index(md, "## You")
	if you < 0 || !strings.Contains(md[you:], "rename the widget") {
		raw, _ := os.ReadFile(filepath.Join(found[0], "log", "journal.jsonl"))
		t.Fatalf("export:\n%s\njournal:\n%s", md, raw)
	}
}

// doctor's executor row reports the executor config.json selects.
func TestDoctorReportsTheExecutorOfTheSettings(t *testing.T) {
	e := newEnv(t)
	if err := config.SaveSetting("executor", "nonsense"); err != nil {
		t.Fatal(err)
	}
	_, out, errs := e.run(t, "", "doctor")
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, " executor ") {
			line = l
		}
	}
	if !strings.Contains(line, `unknown "executor" "nonsense"`) {
		t.Fatalf("executor row %q\n%s%s", line, out, errs)
	}
}
