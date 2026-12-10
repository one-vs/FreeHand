package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
)

const (
	editHelperDir   = "FREEHAND_TEST_EDITINFO_DIR"
	editHelperField = "FREEHAND_TEST_EDITINFO_FIELD"
	editRounds      = 200
)

// TestHelperEditsSessionInfo is the child of TestEditInfoAcrossProcesses: it
// adds one to its field of session.json editRounds times.
func TestHelperEditsSessionInfo(t *testing.T) {
	dir, field := os.Getenv(editHelperDir), os.Getenv(editHelperField)
	if dir == "" {
		t.Skip("run by TestEditInfoAcrossProcesses")
	}
	for range editRounds {
		err := EditInfo(dir, true, func(doc *config.Doc) error {
			return doc.Set(field, doc.Get(field).Int()+1)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestEditInfoOfASessionThatIsGoneMakesNoFolder: the lock between processes
// does not bring back the folder of a deleted session.
func TestEditInfoOfASessionThatIsGoneMakesNoFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	if err := EditInfo(dir, true, func(*config.Doc) error { return nil }); err == nil {
		t.Fatal("edited a session that is gone")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the folder is back: %v", err)
	}
}

// TestEditInfoAcrossProcesses: two processes (as the command line and the web
// server are) editing different fields of one session.json at the same time
// lose neither's edits.
func TestEditInfoAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"title":"t"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var cmds []*exec.Cmd
	for _, field := range []string{"a", "b"} {
		c := exec.Command(os.Args[0], "-test.run=^TestHelperEditsSessionInfo$", "-test.count=1")
		c.Env = append(os.Environ(), editHelperDir+"="+dir, editHelperField+"="+field)
		cmds = append(cmds, c)
	}
	outs := make([][]byte, len(cmds))
	errs := make(chan error, len(cmds))
	for i, c := range cmds {
		go func() {
			out, err := c.CombinedOutput()
			outs[i] = out
			errs <- err
		}()
	}
	for range cmds {
		if err := <-errs; err != nil {
			t.Errorf("helper: %v", err)
		}
	}
	for i := range outs {
		if t.Failed() {
			t.Logf("helper %d:\n%s", i, outs[i])
		}
	}
	info, ok := ReadInfo(dir)
	if !ok {
		t.Fatal("session.json unreadable")
	}
	a, b := info.Raw.Get("a").Int(), info.Raw.Get("b").Int()
	if a != editRounds || b != editRounds || info.Raw.Get("title").String() != "t" {
		t.Fatalf("after %d edits each: a=%d b=%d title=%s", editRounds, a, b,
			strconv.Quote(info.Raw.Get("title").String()))
	}
}
