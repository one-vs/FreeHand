package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/home"
)

type fullDisk struct{ w io.Writer }

func (f fullDisk) Write(p []byte) (int, error) {
	n, _ := f.w.Write(p[:len(p)/2])
	return n, syscall.ENOSPC
}

// TestDiskFullFailsTheTurnNotTheFiles (A33): while the disk is full a turn
// ends with an error that says so, transcript.json and meta.json stay as they
// were (valid JSON), the session's own files fail the same way, and once there
// is room again the session goes on.
func TestDiskFullFailsTheTurnNotTheFiles(t *testing.T) {
	t.Setenv(home.EnvHome, t.TempDir())
	t.Setenv("OPENAI_API_KEY", "")
	e := &controltest.Engine{Script: []controltest.Step{{Text: "first"}, {Text: "second"}, {Text: "third"}}}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	d, err := Create(t.TempDir(), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a, err := agent.New(d)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.Start(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Submit(context.Background(), "one", nil); err != nil {
		t.Fatal(err)
	}
	s := home.Session(d)
	transcript, _ := os.ReadFile(s.Transcript())
	meta, _ := os.ReadFile(s.Meta())
	home.FaultWriter = func(_ string, w io.Writer) io.Writer { return fullDisk{w} }
	defer func() { home.FaultWriter = nil }()

	_, _, err = a.Submit(context.Background(), "two", nil)
	if !errors.Is(err, home.ErrDiskFull) || !strings.Contains(err.Error(), "disk is full") {
		t.Fatalf("turn on a full disk: %v", err)
	}
	if now, _ := os.ReadFile(s.Transcript()); string(now) != string(transcript) || !json.Valid(now) {
		t.Fatalf("transcript.json changed on a full disk:\n%s", now)
	}
	if now, _ := os.ReadFile(s.Meta()); string(now) != string(meta) || !json.Valid(now) {
		t.Fatal("meta.json changed on a full disk")
	}
	if err := SaveMessages(d, []Message{{Text: "x"}}); !errors.Is(err, home.ErrDiskFull) {
		t.Fatalf("messages on a full disk: %v", err)
	}
	for _, dir := range []string{d, s.StateDir()} {
		ents, _ := os.ReadDir(dir)
		for _, en := range ents {
			if strings.HasSuffix(en.Name(), ".tmp") {
				t.Fatalf("temporary file left: %s", filepath.Join(dir, en.Name()))
			}
		}
	}

	home.FaultWriter = nil
	if _, _, err := a.Submit(context.Background(), "three", nil); err != nil {
		t.Fatalf("after room is made: %v", err)
	}
	now, _ := os.ReadFile(s.Transcript())
	if !json.Valid(now) || !strings.Contains(string(now), "three") {
		t.Fatalf("transcript after: %s", now)
	}
}
