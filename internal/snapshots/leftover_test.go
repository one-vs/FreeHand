package snapshots

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

// The list of checkpoints is never read half-written while it is written
// again: whatever a reader manages to read is the whole list.
func TestTheCheckpointListIsNeverSeenHalfWritten(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	entries := make([]Entry, 50)
	for i := range entries {
		entries[i] = Entry{Commit: fmt.Sprintf("%040d", i), Label: "turn", Time: float64(i)}
	}
	if err := s.save(entries); err != nil {
		t.Fatal(err)
	}
	var done atomic.Bool
	var torn atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !done.Load() {
			raw, err := os.ReadFile(s.Index)
			if err != nil {
				continue // opening may be refused for a moment on Windows; that is not what is checked here
			}
			var got []Entry
			if json.Unmarshal(raw, &got) != nil || len(got) != len(entries) {
				torn.Add(1)
			}
		}
	}()
	for range 500 {
		_ = s.save(entries) // a write may be refused while the file is open for reading
	}
	done.Store(true)
	wg.Wait()
	if n := torn.Load(); n > 0 {
		t.Fatalf("the reader read a half-written list %d times", n)
	}
}

// TestTheCheckpointListIsNotLostWhileBeingReplaced: while the list is
// rewritten over and over, Entries never comes back empty and no rewrite is
// refused (on Windows, opening a file being replaced is refused for a moment,
// and a reader holding it open refuses its replacement).
func TestTheCheckpointListIsNotLostWhileBeingReplaced(t *testing.T) {
	s := New(t.TempDir(), t.TempDir())
	entries := make([]Entry, 50)
	for i := range entries {
		entries[i] = Entry{Commit: fmt.Sprintf("%040d", i), Label: "turn", Time: float64(i)}
	}
	if err := s.save(entries); err != nil {
		t.Fatal(err)
	}
	var done atomic.Bool
	var lost, reads atomic.Int64
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !done.Load() {
				reads.Add(1)
				if len(s.Entries()) != len(entries) {
					lost.Add(1)
				}
			}
		}()
	}
	refused := 0
	var last error
	for range 500 {
		if err := s.save(entries); err != nil {
			refused++
			last = err
		}
	}
	done.Store(true)
	wg.Wait()
	if lost.Load() > 0 || refused > 0 {
		t.Fatalf("%d of %d reads saw no checkpoints; %d of 500 writes refused (last: %v)", lost.Load(), reads.Load(), refused, last)
	}
}

// Rewinding again to a checkpoint already taken back leaves the files alone:
// the person's edits made since are kept.
func TestRestoringToACheckpointNoLongerKeptLeavesTheFilesAlone(t *testing.T) {
	s, w := setup(t)
	write(t, w, "f.txt", "1\n")
	s.Checkpoint("m1")
	write(t, w, "f.txt", "2\n")
	_ = s.FinishLast()
	c2 := s.Checkpoint("m2")
	write(t, w, "f.txt", "3\n")
	_ = s.FinishLast()
	if _, err := s.RestoreTo(c2, false, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "f.txt"); got != "2\n" {
		t.Fatalf("first rewind: f.txt = %q", got)
	}
	write(t, w, "f.txt", "mine\n") // the person's own edits afterwards
	write(t, w, "notes.txt", "mine too\n")
	_, err := s.RestoreTo(c2, false, false)
	if got, _ := read(t, w, "f.txt"); got != "mine\n" {
		t.Fatalf("second rewind (%v): f.txt = %q", err, got)
	}
	if _, ok := read(t, w, "notes.txt"); !ok {
		t.Fatalf("second rewind (%v): notes.txt is gone", err)
	}
	if err == nil {
		t.Fatal("a rewind to a checkpoint no longer kept said nothing")
	}
	if n := len(s.Entries()); n != 1 {
		t.Fatalf("%d checkpoints left, want 1", n)
	}
}
