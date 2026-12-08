package control

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestNotes(t *testing.T) {
	for in, want := range map[string]string{
		`{"tokens_before":48213,"tokens_after_est":9600}`:                                      "48.2K → ≈9.6K tokens (-80%)",
		`{"tokens_before":0,"before":10,"after":4,"images_before":3,"images_after":1}`:         "10 → 4 items · -2 images",
		`{"tokens_before":1500000,"tokens_after_est":2500,"images_before":0,"images_after":1}`: "1.5M → ≈2.5K tokens (-100%) · +1 image",
		`{"tokens_before":999,"tokens_after_est":1000.5}`:                                      "999 → ≈1.0K tokens (+0%)",
	} {
		if got := editNote(gjson.Parse(in)); got != want {
			t.Errorf("editNote(%s) = %q, want %q", in, got, want)
		}
	}
	if got := viewedNote(gjson.Parse(`[{"w":1400,"h":954},{"kb":12.5},{"w":0,"kb":3},{"w":1,"h":2},{"w":5,"h":6}]`)); got != "5 images · 1400×954, 12.5 KB, 3 KB, +2" {
		t.Errorf("viewedNote = %q", got)
	}
	if got := viewedNote(gjson.Parse(`[{"w":1400,"h":954}]`)); got != "1 image · 1400×954" {
		t.Errorf("viewedNote one = %q", got)
	}
	if got := compactionNote(gjson.Parse(`{"tokens_before":48213,"estimated_tokens_after":9600}`)); got != "Context compacted: 48,213 → ~9,600 tokens; original transcript archived" {
		t.Errorf("compactionNote = %q", got)
	}
	if got := compactionNote(gjson.Parse(`{"error":"too small"}`)); got != "Context compaction skipped: too small" {
		t.Errorf("compactionNote error = %q", got)
	}
}
