package home

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fullDisk writes half of what it gets, then fails as a full disk does.
type fullDisk struct{ w io.Writer }

func (f fullDisk) Write(p []byte) (int, error) {
	n, _ := f.w.Write(p[:len(p)/2])
	return n, syscall.ENOSPC
}

// TestDiskFullKeepsThePreviousFile (A33): a write that fails as on a full disk
// says so, keeps the old file byte for byte and leaves no temporary file.
func TestDiskFullKeepsThePreviousFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.json")
	if err := WriteFile(path, []byte(`{"items": [1]}`), ModeFile); err != nil {
		t.Fatal(err)
	}
	FaultWriter = func(_ string, w io.Writer) io.Writer { return fullDisk{w} }
	defer func() { FaultWriter = nil }()
	err := WriteFile(path, []byte(`{"items": [1, 2, 3, 4, 5, 6]}`), ModeFile)
	var df *DiskFullError
	if !errors.Is(err, ErrDiskFull) || !errors.As(err, &df) || df.Path != path ||
		!strings.Contains(err.Error(), "freehand gc") {
		t.Fatalf("error: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != `{"items": [1]}` {
		t.Fatalf("the file changed: %s", b)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("left behind: %v", ents)
	}
	if _, err := WriteJSON(path, []byte(`{"a": 1}`), ModeFile); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("WriteJSON: %v", err)
	}
	if errors.Is(asDiskFull("x", errors.New("other")), ErrDiskFull) {
		t.Fatal("any error is a full disk")
	}
}

func makeFile(t *testing.T, path string, size int, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	_ = os.Chtimes(path, when, when)
	_ = os.Chtimes(filepath.Dir(path), when, when)
}

// TestDiskAutoGCByThreshold (A33): below the threshold nothing goes; above it
// old trash, idle traces and old command output go until what is left is under
// it, and what belongs to a session in use stays.
func TestDiskAutoGCByThreshold(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	day := 24 * time.Hour
	makeFile(t, filepath.Join(TrashPath(), "old", TrashedAtFile), 0, 40*day)
	makeFile(t, filepath.Join(TrashPath(), "old", "transcript.json"), 300_000, 40*day)
	makeFile(t, filepath.Join(TracePath(), "gone", "calls.jsonl"), 200_000, 2*day) // no such session
	idle, live := SessionPath("idle"), SessionPath("live")
	makeFile(t, filepath.Join(idle, "log", "outputs", "0001.txt"), 300_000, 10*day)
	makeFile(t, Session(idle).Meta(), 10, 10*day)
	makeFile(t, filepath.Join(TracePath(), "idle", "calls.jsonl"), 200_000, 10*day)
	makeFile(t, filepath.Join(live, "log", "outputs", "0001.txt"), 300_000, 0)
	makeFile(t, Session(live).Meta(), 10, 0)
	makeFile(t, filepath.Join(TracePath(), "live", "calls.jsonl"), 200_000, 0)
	total := Reclaimable()
	if total != 1_500_000 {
		t.Fatalf("reclaimable %d", total)
	}
	if _, ran := AutoGC(total); ran {
		t.Fatal("GC ran at the threshold")
	}
	rep, ran := AutoGC(600_000)
	if !ran || Reclaimable() > 600_000 {
		t.Fatalf("after GC: %d left, %+v", Reclaimable(), rep)
	}
	for _, gone := range []string{filepath.Join(TrashPath(), "old"), filepath.Join(TracePath(), "gone"),
		filepath.Join(TracePath(), "idle"), filepath.Join(idle, "log", "outputs")} {
		if _, err := os.Stat(gone); err == nil {
			t.Fatalf("%s is still there", gone)
		}
	}
	for _, kept := range []string{filepath.Join(live, "log", "outputs", "0001.txt"), filepath.Join(TracePath(), "live"),
		Session(idle).Meta()} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s is gone", kept)
		}
	}
	if rep.Freed != 1_000_000 {
		t.Fatalf("freed %d: %+v", rep.Freed, rep)
	}
}

// TestDiskGCRemovesUnfinishedWrites: a temporary file a killed process left
// next to a session file goes once it is an hour old; a fresh one stays.
func TestDiskGCRemovesUnfinishedWrites(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	d := SessionPath("s")
	old := filepath.Join(d, ".transcript.json.123.abcdef.tmp")
	fresh := filepath.Join(d, ".state", ".meta.json.124.abcdef.tmp")
	makeFile(t, old, 10, 2*time.Hour)
	makeFile(t, fresh, 10, 0)
	GC(GCOptions{Days: 30})
	if _, err := os.Stat(old); err == nil {
		t.Fatal("the old temporary file is still there")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("a write in progress was removed")
	}
}
