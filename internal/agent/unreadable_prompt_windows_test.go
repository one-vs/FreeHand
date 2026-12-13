//go:build windows

package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// holdExclusive opens path sharing nothing with other handles, as an
// antivirus scan or another program might, until the test ends.
func holdExclusive(t *testing.T, path string) func() {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	release := func() {
		if !closed {
			closed = true
			_ = windows.CloseHandle(h)
		}
	}
	t.Cleanup(release)
	return release
}

// A prompt.md held by another handle past the wait of home.ReadFile stops Start
// and Run before any request, and is the same file once the handle is closed.
func testUnreadablePromptHeld(t *testing.T, static bool) {
	e := &engine{script: func(int, []byte) (int, string) { return 200, chatReply("hello", 10) }}
	a, session := unstartedSession(t, e, static)
	p := filepath.Join(session, "prompt.md")
	want := []byte("The session's own prompt.\n{transcript_path}\n")
	if err := os.WriteFile(p, want, 0o644); err != nil {
		t.Fatal(err)
	}
	release := holdExclusive(t, p)
	checkUnreadablePrompt(t, a, e, static)
	release()
	if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
		t.Errorf("prompt.md changed: %q %v", got, err)
	}
}

func TestUnreadablePromptHeldByAnotherHandle(t *testing.T) { testUnreadablePromptHeld(t, false) }

func TestUnreadablePromptHeldByAnotherHandleStaticProfile(t *testing.T) {
	testUnreadablePromptHeld(t, true)
}
