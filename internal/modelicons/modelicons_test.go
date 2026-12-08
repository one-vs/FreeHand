package modelicons

import (
	"encoding/json"
	"os"
	"testing"
)

func TestIconsMatchTheExpectedTable(t *testing.T) {
	raw, err := os.ReadFile("testdata/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) < 900 {
		t.Fatalf("expected table too small: %d", len(want))
	}
	x := Bundled()
	bad := 0
	for name, icon := range want {
		if got := x.IconFor(name); got != icon {
			bad++
			if bad < 20 {
				t.Errorf("IconFor(%q) = %q, want %q", name, got, icon)
			}
		}
	}
}

func TestSVG(t *testing.T) {
	if SVG("claude-color") == nil {
		t.Fatal("claude-color missing")
	}
	if SVG("../x") != nil || SVG("nope-nope") != nil {
		t.Fatal("unexpected svg")
	}
}
