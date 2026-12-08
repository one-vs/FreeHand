package main

import (
	"os"
	"testing"

	"github.com/one-vs/freehand-go/internal/proc"
)

// TestMain lets the test binary stand in for freehand as a command's group
// supervisor (`__group`), which the crash tests' child process uses.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == proc.GroupCommand {
		os.Exit(proc.Supervise(os.Args[2:]))
	}
	os.Exit(m.Run())
}
