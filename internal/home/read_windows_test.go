//go:build windows

package home

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// holdExclusive opens path sharing nothing with other handles, as an
// antivirus scan or another program might, and returns the handle.
func holdExclusive(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestReadFileMissingIsReportedAtOnce: a file that is not there is reported
// as missing without waiting.
func TestReadFileMissingIsReportedAtOnce(t *testing.T) {
	start := time.Now()
	_, err := ReadFile(filepath.Join(t.TempDir(), "absent.json"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error: %v", err)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("a missing file took %v to report", d)
	}
}

// TestReadFileWaitsOutAHandleInTheWay: a file another handle holds without
// sharing for a moment is read whole once that handle is closed.
func TestReadFileWaitsOutAHandleInTheWay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := WriteFile(path, []byte(`{"a": 1}`), ModeFile); err != nil {
		t.Fatal(err)
	}
	h := holdExclusive(t, path)
	released := make(chan struct{})
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = windows.CloseHandle(h)
		close(released)
	}()
	raw, err := ReadFile(path)
	<-released
	if err != nil || string(raw) != `{"a": 1}` {
		t.Fatalf("read %q, %v", raw, err)
	}
}

// TestReadFileHeldTooLongIsNotMissing: a file held past the wait is reported
// as busy, never as missing or empty.
func TestReadFileHeldTooLongIsNotMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := WriteFile(path, []byte(`{"a": 1}`), ModeFile); err != nil {
		t.Fatal(err)
	}
	h := holdExclusive(t, path)
	defer func() { _ = windows.CloseHandle(h) }()
	start := time.Now()
	raw, err := ReadFile(path)
	d := time.Since(start)
	if err == nil || errors.Is(err, fs.ErrNotExist) || !busy(err) || raw != nil {
		t.Fatalf("read %q, %v", raw, err)
	}
	if d < busyFor || d > busyFor+time.Second {
		t.Fatalf("gave up after %v, want about %v", d, busyFor)
	}
}
