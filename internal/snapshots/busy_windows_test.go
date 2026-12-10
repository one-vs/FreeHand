//go:build windows

package snapshots

import (
	"fmt"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestAListHeldOpenIsNotSavedOverAsEmpty: while another program holds the
// list of checkpoints open without sharing it, longer than a read waits but
// not as long as a write waits, changing the list fails instead of saving an
// empty list over it.
func TestAListHeldOpenIsNotSavedOverAsEmpty(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	entries := make([]Entry, 5)
	for i := range entries {
		entries[i] = Entry{Commit: fmt.Sprintf("%040d", i), Label: "turn", Time: float64(i)}
	}
	if err := s.save(entries); err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(s.Index)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(1300 * time.Millisecond)
		_ = windows.CloseHandle(h)
		close(released)
	}()
	dropErr := s.Drop(len(entries))
	<-released
	if n := len(s.Entries()); n != len(entries) {
		t.Fatalf("Drop(%d) while the list was held (error: %v): %d checkpoints left, want %d", len(entries), dropErr, n, len(entries))
	}
	if dropErr == nil {
		t.Fatal("Drop while the list could not be read reported no error")
	}
}
