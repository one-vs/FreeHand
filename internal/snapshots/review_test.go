package snapshots

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestUndoTouchesOnlyTheNamedFileWhenItsNameLooksLikeAPattern(t *testing.T) {
	s, w := setup(t)
	write(t, w, "a[1].txt", "x\n")
	write(t, w, "a1.txt", "v1\n")
	c := s.Checkpoint("first")
	if c == "" {
		t.Fatalf("checkpoint failed: %s", s.Disabled)
	}
	write(t, w, "a[1].txt", "y\n")
	if err := s.FinishLast(); err != nil {
		t.Fatal(err)
	}
	write(t, w, "a1.txt", "v2\n")
	if _, _, _, err := s.Undo(false, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "a[1].txt"); got != "x\n" {
		t.Fatalf("a[1].txt = %q", got)
	}
	if got, _ := read(t, w, "a1.txt"); got != "v2\n" {
		t.Fatalf("the person's edit of a1.txt was undone: %q", got)
	}
	if _, err := s.Restore(c); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "a1.txt"); got != "v1\n" {
		t.Fatalf("restore: a1.txt = %q", got)
	}
	write(t, w, "a1.txt", "v3\n")
	write(t, w, "a[1].txt", "z\n")
	if _, err := s.RestorePaths(c, []string{"a[1].txt"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, w, "a1.txt"); got != "v3\n" {
		t.Fatalf("restoring a[1].txt also restored a1.txt: %q", got)
	}
	d, err := s.Diff(c, "", 0, "a[1].txt")
	if err != nil || len(d.Files) != 0 {
		t.Fatalf("diff of a[1].txt: %+v %v", d.Files, err)
	}
}

func TestDiffIsCutBetweenCharacters(t *testing.T) {
	s, w := setup(t)
	write(t, w, "f.txt", strings.Repeat("é\n", 1000))
	c := s.Checkpoint("first")
	if c == "" {
		t.Fatalf("checkpoint failed: %s", s.Disabled)
	}
	write(t, w, "f.txt", strings.Repeat("ё\n", 1000))
	for n := 200; n < 220; n++ {
		d, err := s.Diff(c, "", n, "")
		if err != nil || !d.Cut {
			t.Fatalf("diff: %v %v", d.Cut, err)
		}
		if !utf8.ValidString(d.Patch) {
			t.Fatalf("cut at %d leaves a broken character: %q", n, d.Patch[len(d.Patch)-4:])
		}
	}
}
