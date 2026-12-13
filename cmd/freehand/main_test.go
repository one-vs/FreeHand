package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/proc"
)

// statsTestRoots holds the empty Codex and Claude Code roots every test of the
// package starts with, so that no test reads this machine's own logs.
var statsTestRoots string

// TestMain lets the test binary stand in for freehand as a command's group
// supervisor (`__group`), which the crash tests' child process uses.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == proc.GroupCommand {
		os.Exit(proc.Supervise(os.Args[2:]))
	}
	os.Exit(runWithTestLogRoots(m))
}

// runWithTestLogRoots runs the tests with the Codex and Claude Code roots in a
// temporary directory, and refuses to run them if the roots are still the real ones.
func runWithTestLogRoots(m *testing.M) int {
	dir, err := os.MkdirTemp("", "freehand-stats-roots-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "stats test roots:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	realCodex, realClaude := codexRoot, claudeRoot
	statsTestRoots = dir
	codexRoot, claudeRoot = filepath.Join(dir, "codex", "sessions"), filepath.Join(dir, "claude", "projects")
	for _, root := range []string{codexRoot, claudeRoot} {
		if err := os.MkdirAll(root, 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "stats test roots:", err)
			return 1
		}
		for _, real := range []string{realCodex, realClaude} {
			if real != "" && strings.EqualFold(filepath.Clean(root), filepath.Clean(real)) {
				fmt.Fprintln(os.Stderr, "stats test root is the real one:", root)
				return 1
			}
		}
	}
	return m.Run()
}
