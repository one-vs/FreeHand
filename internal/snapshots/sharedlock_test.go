package snapshots

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
)

// Two sessions of one folder: a checkpoint takes the store's lock shared
// (it goes on while another session holds it shared), what restores files
// takes it alone (it waits); each session commits on its own index and ref,
// and the store's HEAD does not move (F-3d).
func TestCheckpointsShareTheStoreLock(t *testing.T) {
	s1, w := setup(t)
	s2 := New(t.TempDir(), w)
	write(t, w, "a.txt", "one\n")
	c1 := s1.Checkpoint("first")
	if c1 == "" {
		t.Fatal(s1.Disabled)
	}
	write(t, w, "a.txt", "two\n")
	if err := s1.FinishLast(); err != nil {
		t.Fatal(err)
	}
	headBefore, _ := s1.gitCheck(false, "rev-parse", "--verify", "-q", "HEAD")

	hold, err := home.SharedLock(s1.lockPath())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- s2.Checkpoint("second") }()
	var c2 string
	select {
	case c2 = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("a checkpoint waited for another session's shared lock")
	}
	if c2 == "" {
		t.Fatal(s2.Disabled)
	}
	undone := make(chan error, 1)
	go func() {
		_, _, _, err := s1.Undo(true, false)
		undone <- err
	}()
	select {
	case err := <-undone:
		t.Fatalf("undo ran while the store was held shared: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	_ = hold.Unlock()
	if err := <-undone; err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "a.txt"); got != "one\n" {
		t.Fatalf("after undo: %q", got)
	}

	for _, s := range []*Snapshots{s1, s2} {
		if _, err := os.Stat(s.indexFile); err != nil {
			t.Errorf("no own index: %v", err)
		}
		if out, _ := s.gitCheck(false, "rev-parse", "--verify", "-q", s.ref()); !isOID(strings.TrimSpace(out)) {
			t.Errorf("no own ref %s", s.ref())
		}
	}
	if s1.ref() == s2.ref() {
		t.Fatalf("one ref for two sessions: %s", s1.ref())
	}
	if headAfter, _ := s1.gitCheck(false, "rev-parse", "--verify", "-q", "HEAD"); headAfter != headBefore {
		t.Fatalf("the store's HEAD moved: %q -> %q", headBefore, headAfter)
	}
	// the chain of the first session: its later commit has its checkpoint as parent
	if out, _ := s1.gitCheck(false, "rev-list", s1.ref()); !strings.Contains(out, c1) {
		t.Fatalf("checkpoint %s not on %s:\n%s", c1, s1.ref(), out)
	}
	// a new session of the folder starts from the index the last checkpoint left
	s3 := New(t.TempDir(), w)
	s3.seedIndex()
	seed, err := os.ReadFile(s3.indexFile)
	if err != nil || len(seed) == 0 {
		t.Fatalf("seed: %v", err)
	}
	if store, _ := os.ReadFile(filepath.Join(s1.GitDir, "index")); string(store) != string(seed) {
		t.Fatal("the new session's index is not the store's")
	}
}

// A store an earlier version made (one index, commits on HEAD) keeps working:
// a new session starts its own index from the store's and sees the old
// commits.
func TestStoreOfAnEarlierVersion(t *testing.T) {
	s, w := setup(t)
	write(t, w, "a.txt", "old\n")
	if err := os.MkdirAll(s.GitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.makeStore(); err != nil {
		t.Fatal(err)
	}
	legacy := &Snapshots{GitDir: s.GitDir, Workdir: w} // no index of its own: the store's
	if _, err := legacy.git("add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.git("commit", "-q", "-m", "old"); err != nil {
		t.Fatal(err)
	}
	old, err := legacy.git("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	old = strings.TrimSpace(old)
	write(t, w, "a.txt", "new\n")
	if c := s.Checkpoint("now"); c == "" {
		t.Fatal(s.Disabled)
	}
	if _, err := os.Stat(s.indexFile); err != nil {
		t.Fatal("no own index:", err)
	}
	ch, err := s.ChangesSince(old)
	if err != nil || len(ch) != 1 || ch[0].Path != "a.txt" || ch[0].Status != "M" {
		t.Fatalf("changes since the old commit: %v %v", ch, err)
	}
	if head, _ := legacy.git("rev-parse", "HEAD"); strings.TrimSpace(head) != old {
		t.Fatal("HEAD moved")
	}
}
