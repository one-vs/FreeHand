package snapshots

import "testing"

func TestPreviewRestoreToSaysKeptAndConflictWithoutChangingFiles(t *testing.T) {
	s, w := setup(t)
	write(t, w, "kept.txt", "a\nb\nc\nd\ne\nf\ng\n")
	write(t, w, "clash.txt", "x\n")
	write(t, w, "mine.txt", "one\n")
	c := s.Checkpoint("m1")
	write(t, w, "kept.txt", "A\nb\nc\nd\ne\nf\ng\n") // the turn's edits
	write(t, w, "clash.txt", "y\n")
	write(t, w, "mine.txt", "one\ntwo\nthree\n")
	write(t, w, "new.txt", "n\n")
	if err := s.FinishLast(); err != nil {
		t.Fatal(err)
	}
	write(t, w, "kept.txt", "A\nb\nc\nd\ne\nf\nG\n") // someone else's, afterwards
	write(t, w, "clash.txt", "z\n")
	rows, err := s.PreviewRestoreTo(c)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]PreviewRow{}
	for _, r := range rows {
		got[r.Path] = r
	}
	want := map[string]PreviewRow{
		"clash.txt": {Path: "clash.txt", Status: "M", Conflict: true, Added: 1, Deleted: 1},
		"kept.txt":  {Path: "kept.txt", Status: "M", Kept: true, Added: 1, Deleted: 1},
		"mine.txt":  {Path: "mine.txt", Status: "M", Added: 0, Deleted: 2},
		"new.txt":   {Path: "new.txt", Status: "A", Added: 0, Deleted: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("rows %+v", rows)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %+v, want %+v", k, got[k], v)
		}
	}
	if text, _ := read(t, w, "clash.txt"); text != "z\n" {
		t.Fatalf("preview changed a file: %q", text)
	}
	if len(s.Entries()) != 1 {
		t.Fatalf("preview dropped checkpoints: %v", s.Entries())
	}
}

func TestLineCounts(t *testing.T) {
	for _, c := range []struct {
		old, new string
		a, d     int
	}{{"", "a\nb\n", 2, 0}, {"a\nb\n", "", 0, 2}, {"a\nb\nc\n", "a\nX\nc\n", 1, 1}, {"a\r\nb\r\n", "a\nb\n", 0, 0},
		{"a\nb\nc\nd\n", "b\nc\nd\ne\n", 1, 1}} {
		if a, d := lineCounts([]byte(c.old), []byte(c.new)); a != c.a || d != c.d {
			t.Errorf("%q→%q: %d,%d want %d,%d", c.old, c.new, a, d, c.a, c.d)
		}
	}
}
