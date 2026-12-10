package swarm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FuzzParseTasks: a task file gives one task per "## " heading, in order and
// titled by the heading, each holding its own section and no other heading;
// without headings, one task per top-level "- " or "* " item.
func FuzzParseTasks(f *testing.F) {
	f.Add("# Tasks\n\n## One\nbody 1\n\n## Two\nbody 2\n")
	f.Add("- first\n  more\n- second\n")
	f.Add("* a\r\n\t* nested\r\n- b\r\n")
	f.Add("##\n## \n##x\n")
	f.Add("intro\n- not a task\n## Real\n- part of Real\n")
	f.Add("")
	for _, name := range []string{"README.md", filepath.Join("spec", "task.md")} {
		if b, err := os.ReadFile(filepath.Join("..", "..", name)); err == nil {
			f.Add(string(b))
		}
	}
	f.Fuzz(func(t *testing.T, text string) {
		tasks := ParseTasks(text)
		lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
		var heads, items []string
		for _, l := range lines {
			if strings.HasPrefix(l, "## ") {
				heads = append(heads, strings.TrimSpace(l[3:]))
			}
			if strings.HasPrefix(l, "- ") || strings.HasPrefix(l, "* ") {
				items = append(items, strings.TrimSpace(l[2:]))
			}
		}
		want := heads
		if len(heads) == 0 {
			want = items
		}
		if len(tasks) != len(want) {
			t.Fatalf("%d tasks, want %d", len(tasks), len(want))
		}
		for i, task := range tasks {
			if task.Title != want[i] {
				t.Fatalf("task %d titled %q, want %q", i, task.Title, want[i])
			}
			if strings.Contains(task.Text, "\r\n") && !strings.Contains(text, "\r\r") {
				t.Fatalf("task %d keeps CRLF: %q", i, task.Text)
			}
			if len(heads) > 0 {
				if task.Text != strings.TrimSpace(task.Text) {
					t.Fatalf("task %d text not trimmed: %q", i, task.Text)
				}
				if !strings.HasPrefix(task.Text, "##") {
					t.Fatalf("task %d does not start with its heading: %q", i, task.Text)
				}
				if strings.Contains(task.Text, "\n## ") {
					t.Fatalf("task %d holds another heading: %q", i, task.Text)
				}
			} else if !strings.HasPrefix(task.Text, task.Title) {
				t.Fatalf("item %d text %q does not start with its title %q", i, task.Text, task.Title)
			}
		}
	})
}

// FuzzRedact: no secret of four or more bytes survives Redact, whatever
// surrounds it or however two secrets overlap (a secret made of the letters of
// the "[secret]" marker could be spelled by the marker itself, so those are
// left out).
func FuzzRedact(f *testing.F) {
	f.Add("token=abcd1234 and abcd", "abcd1234", "abcd")
	f.Add("xx1234567xx", "12345", "4567")
	f.Add("short abc", "abc", "")
	f.Fuzz(func(t *testing.T, s, a, b string) {
		out := Redact(s, []string{a, b})
		for _, sec := range []string{a, b} {
			if len(sec) < 4 || strings.ContainsAny(sec, "[]secrt") {
				continue
			}
			if strings.Contains(out, sec) {
				t.Fatalf("Redact(%q, %q, %q) = %q keeps %q", s, a, b, out, sec)
			}
		}
	})
}
