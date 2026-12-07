package transcript

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
)

var fixtures = filepath.Join("..", "..", "testdata", "compat", "transcript")

var formats = []string{FormatResponses, FormatChat, FormatAnthropic}

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtures, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A transcript fixture loads and saves back byte for byte,
// so its sha256 is unchanged and no edit is detected.
func TestRoundTripByteForByte(t *testing.T) {
	for _, f := range formats {
		for _, name := range []string{f + ".json", f + ".repaired.json"} {
			src := read(t, name)
			dir := t.TempDir()
			p := filepath.Join(dir, "transcript.json")
			if err := os.WriteFile(p, src, 0o644); err != nil {
				t.Fatal(err)
			}
			items, sha, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if sha != SHA(src) {
				t.Fatal("Load sha differs from sha of the file")
			}
			out := filepath.Join(dir, "out.json")
			sha2, n, err := Save(out, items)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(out)
			if !bytes.Equal(got, src) || sha2 != sha || n != len(src) {
				t.Errorf("%s: round trip differs:\n%s", name, got)
			}
		}
	}
}

func TestRepairMatchesFixtures(t *testing.T) {
	text := string(read(t, "no_result.txt"))
	if text != NoResult {
		t.Fatalf("NoResult differs from fixture: %q", text)
	}
	for _, f := range formats {
		items, err := Parse(read(t, f+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var want struct {
			Open  []json.RawMessage `json:"open"`
			Added int               `json:"added"`
		}
		if err := json.Unmarshal(read(t, f+".open_calls.json"), &want); err != nil {
			t.Fatal(err)
		}
		open := OpenCalls(f, items)
		if len(open) != len(want.Open) {
			t.Fatalf("%s: open %s, want %s", f, open, want.Open)
		}
		for i := range open {
			if string(open[i]) != string(want.Open[i]) {
				t.Errorf("%s: open[%d] %s, want %s", f, i, open[i], want.Open[i])
			}
		}
		before := make(Items, len(items))
		copy(before, items)
		repaired, added := PairCalls(f, items, NoResult)
		if added != want.Added {
			t.Errorf("%s: added %d, want %d", f, added, want.Added)
		}
		got, err := Encode(repaired)
		if err != nil {
			t.Fatal(err)
		}
		if w := read(t, f+".repaired.json"); !bytes.Equal(got, w) {
			t.Errorf("%s repaired:\n%s\nwant\n%s", f, got, w)
		}
		if len(OpenCalls(f, repaired)) != 0 {
			t.Errorf("%s: calls still open after repair", f)
		}
		if again, n := PairCalls(f, repaired, NoResult); n != 0 || len(again) != len(repaired) {
			t.Errorf("%s: repair is not idempotent", f)
		}
		for i := range before {
			if !bytes.Equal(before[i], items[i]) {
				t.Errorf("%s: input item %d modified", f, i)
			}
		}
	}
}

// Unknown fields, key order, number literals and escapes in items survive (I5).
func TestUnknownFieldsPreserved(t *testing.T) {
	item := `{"type":"reasoning","zeta":1,"encrypted_content":"gAAA<=","alpha":{"n":1.0,"big":123456789012345678901234567890,"e":1E+2},"id":"rs"}`
	p := filepath.Join(t.TempDir(), "t.json")
	if _, _, err := Save(p, Items{json.RawMessage(item)}); err != nil {
		t.Fatal(err)
	}
	items, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	_ = json.Unmarshal([]byte(item), &a)
	_ = json.Unmarshal(items[0], &b)
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if !bytes.Equal(ja, jb) {
		t.Fatalf("item changed:\n%s\n%s", item, items[0])
	}
	s := string(items[0])
	for _, lit := range []string{"1.0", "123456789012345678901234567890", "1E+2", `"gAAA<="`} {
		if !strings.Contains(s, lit) {
			t.Errorf("literal %s lost: %s", lit, s)
		}
	}
	if strings.Index(s, "zeta") > strings.Index(s, "alpha") {
		t.Error("key order changed")
	}
}

func TestParseShapes(t *testing.T) {
	if items, err := Parse([]byte(`[{"a":1}]`)); err != nil || len(items) != 1 {
		t.Fatalf("bare array: %v", err)
	}
	if items, err := Parse([]byte(`{"items":[]}`)); err != nil || items == nil || len(items) != 0 {
		t.Fatalf("empty: %v", err)
	}
	for _, bad := range []string{`{"items":[1]}`, `{"x":[]}`, `{"items":[{}]`, `"s"`} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("Parse(%s) accepted", bad)
		}
	}
	if _, err := Encode(Items{json.RawMessage(`[1]`)}); err == nil {
		t.Error("Encode accepted a non-object item")
	}
}

func TestFileEditAndLastGood(t *testing.T) {
	s := home.Session(t.TempDir())
	f := ForSession(s)
	items := Items{json.RawMessage(`{"role":"user","content":"a"}`)}
	if err := f.Save(items, true); err != nil {
		t.Fatal(err)
	}
	if e, err := f.CheckEdited(); e != nil || err != nil {
		t.Fatalf("own write reported as edit: %v %v", e, err)
	}
	good, _ := os.ReadFile(s.LastGood())
	disk, _ := os.ReadFile(s.Transcript())
	if !bytes.Equal(good, disk) || SHA(disk) != f.SHA {
		t.Fatal("last good / sha mismatch")
	}
	// Saved without good: last good keeps the previous version.
	if err := f.Save(append(items, json.RawMessage(`{"role":"user","content":"b"}`)), false); err != nil {
		t.Fatal(err)
	}
	if lg, _ := f.LoadLastGood(); len(lg) != 1 {
		t.Fatalf("last good has %d items", len(lg))
	}
	// An outside edit is detected once.
	if err := os.WriteFile(s.Transcript(), []byte(`{"items": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	e, err := f.CheckEdited()
	if err != nil || e == nil || e.Err != nil || len(e.Items) != 0 {
		t.Fatalf("edit: %+v %v", e, err)
	}
	if e, _ := f.CheckEdited(); e != nil {
		t.Fatal("edit reported twice")
	}
	// A broken edit is reported with its error, and Load falls back to last good.
	_ = os.WriteFile(s.Transcript(), []byte(`{"items": [`), 0o644)
	if e, _ := f.CheckEdited(); e == nil || e.Err == nil {
		t.Fatal("broken edit not reported")
	}
	f2 := ForSession(s)
	got, err := f2.Load()
	if err != nil || len(got) != 1 || f2.SHA != "" {
		t.Fatalf("fallback: %d items, sha %q, %v", len(got), f2.SHA, err)
	}
}

func TestToolResultShapes(t *testing.T) {
	cases := map[string]string{
		FormatResponses: `{"type":"function_call_output","call_id":"c<1>","output":"x & y"}`,
		FormatChat:      `{"role":"tool","tool_call_id":"c<1>","content":"x & y"}`,
		FormatCopilot:   `{"role":"tool","tool_call_id":"c<1>","content":"x & y"}`,
		FormatAnthropic: `{"role":"user","content":[{"type":"tool_result","tool_use_id":"c<1>","content":"x & y"}]}`,
	}
	for f, want := range cases {
		if got := ToolResult(f, json.RawMessage(`"c<1>"`), "x & y"); string(got) != want {
			t.Errorf("%s: %s", f, got)
		}
	}
}
