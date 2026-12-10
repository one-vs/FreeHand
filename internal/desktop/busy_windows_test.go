//go:build windows

package desktop

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// holdFor opens path sharing nothing with other handles, as another program
// might, and closes it after d; the returned channel closes with it.
func holdFor(t *testing.T, path string, d time.Duration) <-chan struct{} {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(d)
		_ = windows.CloseHandle(h)
		close(released)
	}()
	return released
}

// TestKeptDraftsSurviveAFileHeldOpen: saving one draft while another program
// holds the recovery file longer than a read waits fails, instead of writing
// that draft alone over the others.
func TestKeptDraftsSurviveAFileHeldOpen(t *testing.T) {
	r := Recovery{Path: filepath.Join(t.TempDir(), "draft-recovery.json")}
	if err := r.Save(map[string]any{"freehand.a": "first draft", "freehand.b": "second draft"}); err != nil {
		t.Fatal(err)
	}
	released := holdFor(t, r.Path, 1300*time.Millisecond)
	err := r.Save(map[string]any{"freehand.a": "first draft, edited"})
	<-released
	if got := r.Read(); got["freehand.b"] != "second draft" {
		t.Fatalf("Save while held (error: %v) left %v", err, got)
	}
	if err == nil {
		t.Fatal("Save while the file could not be read reported no error")
	}
}

// TestKeptShortcutsSurviveAFileHeldOpen: changing the window state while
// another program holds state.json longer than a read waits keeps the
// person's own shortcuts.
func TestKeptShortcutsSurviveAFileHeldOpen(t *testing.T) {
	s := NewStore(t.TempDir())
	s.Update(func(st *State) { st.Shortcuts = map[string]string{"new": "Ctrl+N"}; st.Session = "s1" })
	if _, err := os.Stat(s.path()); err != nil {
		t.Fatal(err)
	}
	released := holdFor(t, s.path(), 1300*time.Millisecond)
	s.Update(func(st *State) { st.Session = "s2" })
	<-released
	if got := s.Read(); got.Shortcuts["new"] != "Ctrl+N" {
		t.Fatalf("Update while held left %+v", got)
	}
}
