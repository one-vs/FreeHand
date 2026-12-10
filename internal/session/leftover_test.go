package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
)

// A fork that fails half way leaves no session behind.
func TestAForkThatFailsLeavesNoSessionBehind(t *testing.T) {
	t.Setenv(home.EnvHome, t.TempDir())
	d, err := Create(t.TempDir(), CreateOptions{Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	// config.json that cannot be read as a file: copying it fails
	if err := os.Remove(filepath.Join(d, "config.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(d, "config.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := Fork(d, nil, nil, -1)
	if err == nil {
		t.Fatalf("the fork did not fail: %s", f)
	}
	if got := listDirs(Dir()); len(got) != 1 || got[0] != d {
		t.Fatalf("sessions after a failed fork: %v", got)
	}
}
