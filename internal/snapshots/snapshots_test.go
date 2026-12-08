package snapshots

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
)

func setup(t *testing.T) (*Snapshots, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv(home.EnvHome, t.TempDir())
	work := t.TempDir()
	c := exec.Command("git", "init", "-q")
	c.Dir = work
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	sess := t.TempDir()
	return New(sess, work), work
}

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, name)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, dir, name string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	return string(b), err == nil
}

func TestUndoRestoresTurn(t *testing.T) {
	s, w := setup(t)
	write(t, w, "a.txt", "one\n")
	write(t, w, "gone.txt", "keep me\n")
	c := s.Checkpoint("first message")
	if c == "" {
		t.Fatalf("checkpoint failed: %s", s.Disabled)
	}
	write(t, w, "a.txt", "two\n")
	write(t, w, "new.txt", "added\n")
	_ = os.Remove(filepath.Join(w, "gone.txt"))
	if err := s.FinishLast(); err != nil {
		t.Fatal(err)
	}
	ch, err := s.ChangesSince(c)
	if err != nil || len(ch) != 3 {
		t.Fatalf("changes %v %v", ch, err)
	}
	d, err := s.Diff(c, "", 100000, "")
	if err != nil || len(d.Files) != 3 || !strings.Contains(d.Patch, "+two") {
		t.Fatalf("diff %+v %v", d, err)
	}
	e, done, ok, err := s.Undo(false, false)
	if err != nil || !ok || e.Commit != c || len(done) != 3 {
		t.Fatalf("undo %v %v %v %v", e, done, ok, err)
	}
	if got, _ := read(t, w, "a.txt"); got != "one\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if got, _ := read(t, w, "gone.txt"); got != "keep me\n" {
		t.Fatalf("gone.txt = %q", got)
	}
	if _, ok := read(t, w, "new.txt"); ok {
		t.Fatal("new.txt still there")
	}
	if len(s.Entries()) != 0 {
		t.Fatalf("entries left: %v", s.Entries())
	}
}

func TestUndoKeepsLaterUserEditsMerged(t *testing.T) {
	s, w := setup(t)
	write(t, w, "f.txt", "a\nb\nc\nd\ne\nf\ng\n")
	s.Checkpoint("m1")
	write(t, w, "f.txt", "A\nb\nc\nd\ne\nf\ng\n") // the model's edit
	_ = s.FinishLast()
	write(t, w, "f.txt", "A\nb\nc\nd\ne\nf\nG\n") // the person's own edit afterwards
	if _, _, _, err := s.Undo(false, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "f.txt"); got != "a\nb\nc\nd\ne\nf\nG\n" {
		t.Fatalf("merged = %q", got)
	}
}

func TestUndoConflictNeedsForce(t *testing.T) {
	s, w := setup(t)
	write(t, w, "f.txt", "x\n")
	s.Checkpoint("m1")
	write(t, w, "f.txt", "y\n")
	_ = s.FinishLast()
	write(t, w, "f.txt", "z\n")
	_, _, _, err := s.Undo(false, false)
	var c *Conflict
	if !errors.As(err, &c) || len(c.Paths) != 1 {
		t.Fatalf("want conflict, got %v", err)
	}
	if got, _ := read(t, w, "f.txt"); got != "z\n" {
		t.Fatalf("file changed on conflict: %q", got)
	}
	if _, _, _, err := s.Undo(false, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "f.txt"); got != "x\n" {
		t.Fatalf("forced = %q", got)
	}
	if s.Overwritten == nil || len(s.Overwritten.Paths) != 1 {
		t.Fatalf("overwritten %+v", s.Overwritten)
	}
	if _, err := s.RestorePaths(s.Overwritten.Commit, s.Overwritten.Paths); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "f.txt"); got != "z\n" {
		t.Fatalf("put back = %q", got)
	}
}

func TestRestoreToEarlierCheckpoint(t *testing.T) {
	s, w := setup(t)
	write(t, w, "f.txt", "1\n")
	c1 := s.Checkpoint("m1")
	write(t, w, "f.txt", "2\n")
	_ = s.FinishLast()
	s.Checkpoint("m2")
	write(t, w, "f.txt", "3\n")
	write(t, w, "sub/g.txt", "g\n")
	_ = s.FinishLast()
	if _, err := s.RestoreTo(c1, false, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "f.txt"); got != "1\n" {
		t.Fatalf("f.txt = %q", got)
	}
	if _, ok := read(t, w, "sub/g.txt"); ok {
		t.Fatal("sub/g.txt still there")
	}
}

func TestIgnoredFilesUntouched(t *testing.T) {
	s, w := setup(t)
	write(t, w, ".gitignore", "build/\n")
	write(t, w, "build/out.bin", "old")
	s.Checkpoint("m1")
	write(t, w, "build/out.bin", "new")
	_ = s.FinishLast()
	ch, _ := s.ChangesSince(s.Entries()[0].Commit)
	if len(ch) != 0 {
		t.Fatalf("ignored file counted: %v", ch)
	}
	if got, _ := read(t, w, "build/out.bin"); got != "new" {
		t.Fatal("ignored file touched")
	}
}

func TestDisabledInHome(t *testing.T) {
	h, err := os.UserHomeDir()
	if err != nil {
		t.Skip()
	}
	s := New(t.TempDir(), h)
	if s.Disabled == "" || s.Checkpoint("x") != "" {
		t.Fatal("snapshots should be off in the home directory")
	}
}

// A directory that is not a git repository keeps its checkpoints in the
// private store all the same.
func TestPlainDirWithoutGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv(home.EnvHome, t.TempDir())
	w := t.TempDir()
	s := New(t.TempDir(), w)
	write(t, w, "a.txt", "one\n")
	c := s.Checkpoint("first")
	if c == "" {
		t.Fatalf("checkpoint failed: %s", s.Disabled)
	}
	write(t, w, "a.txt", "two\n")
	if err := s.FinishLast(); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := s.Undo(false, false); err != nil || !ok {
		t.Fatalf("undo: %v %v", ok, err)
	}
	if got, _ := read(t, w, "a.txt"); got != "one\n" {
		t.Fatalf("a.txt %q", got)
	}
	if _, err := os.Stat(filepath.Join(w, ".git")); err == nil {
		t.Fatal("a .git appeared in the directory")
	}
}

// In a Virtual Git draft session the checkpoints are off with a message, and
// no git command runs.
func TestDisabledInDraft(t *testing.T) {
	t.Setenv(home.EnvHome, t.TempDir())
	w := t.TempDir()
	sess := t.TempDir()
	write(t, sess, "config.json", `{"workspace": "vg", "workdir": "x"}`)
	s := New(sess, w)
	if s.Disabled != InDraft {
		t.Fatalf("disabled %q", s.Disabled)
	}
	write(t, w, "a.txt", "one\n")
	if c := s.Checkpoint("first"); c != "" {
		t.Fatalf("checkpoint %q", c)
	}
	if err := s.FinishLast(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Diff("HEAD", "", 100, ""); err == nil || !strings.Contains(err.Error(), "Virtual Git") {
		t.Fatalf("diff: %v", err)
	}
	if _, _, ok, err := s.Undo(false, false); ok || err != nil {
		t.Fatalf("undo: %v %v", ok, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(os.Getenv(home.EnvHome), "snapshots")); len(entries) > 0 {
		t.Fatalf("a snapshot store was made: %v", entries)
	}
}
