package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var optName = regexp.MustCompile(`(?:^|[\s,])(--?[A-Za-z][\w-]*)`)
var choices = regexp.MustCompile(`\{([a-z,-]+)\}`)

// helpSurface is the option names and choice lists a --help text lists.
func helpSurface(text string) map[string]bool {
	out := map[string]bool{}
	section := ""
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, " ") && strings.HasSuffix(line, ":") {
			section = line
			continue
		}
		if section == "options:" && strings.HasPrefix(line, "  -") {
			head := strings.SplitN(strings.TrimSpace(line), "  ", 2)[0]
			for _, m := range optName.FindAllStringSubmatch(" "+head, -1) {
				out[m[1]] = true
			}
		}
		if section == "positional arguments:" {
			for _, m := range choices.FindAllStringSubmatch(line, -1) {
				for _, c := range strings.Split(m[1], ",") {
					out["choice "+c] = true
				}
			}
		}
	}
	return out
}

// knownDifferences are intended differences from the recorded command line.
var knownDifferences = map[string]bool{
	"root: only here: choice swarm": true, // the swarm command
	"root: only here: --workspace":  true, // the workspace of a headless run (worktree or vg)
}

func TestHelpMatchesRecordedSurface(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "testdata", "compat", "cli", "*.txt"))
	if len(files) == 0 {
		t.Skip("no recorded help texts")
	}
	t.Setenv("FREEHAND_HOME", t.TempDir())
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".txt")
		want, _ := os.ReadFile(f)
		argv := []string{}
		if name != "root" {
			argv = strings.Split(name, "_")
		}
		var out bytes.Buffer
		a := &app{stdin: strings.NewReader(""), stdout: &out, stderr: &out, cwd: t.TempDir()}
		a.main(append(argv, "--help"))
		got, exp := helpSurface(out.String()), helpSurface(string(want))
		var diffs []string
		for k := range got {
			if !exp[k] {
				diffs = append(diffs, name+": only here: "+k)
			}
		}
		for k := range exp {
			if !got[k] {
				diffs = append(diffs, name+": only there: "+k)
			}
		}
		sort.Strings(diffs)
		for _, d := range diffs {
			if knownDifferences[d] {
				t.Logf("known difference: %s", d)
			} else {
				t.Errorf("%s", d)
			}
		}
	}
}
