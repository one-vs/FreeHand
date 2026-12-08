package calltrace

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
)

func body(items ...string) []byte {
	b, _ := json.Marshal(map[string]any{"model": "m", "input": json.RawMessage("[" + join(items) + "]")})
	return b
}

func join(s []string) string {
	var b bytes.Buffer
	for i, x := range s {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(x)
	}
	return b.String()
}

func TestRebuildAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := `{"type": "message", "text": "a"}`, `{"type": "message", "text": "b"}`, `{"type": "message", "text": "c"}`
	bodies := [][]byte{body(a), body(a, b)}
	for i, x := range bodies {
		if n := tr.Request(x, "input", 1, nil); n != i+1 {
			t.Fatalf("request %d numbered %d", i+1, n)
		}
	}
	tr.Response(2, true, Field{"output", json.RawMessage("[" + c + "]")})
	// A reopened trace continues the numbering and the shared prefix.
	tr, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	edited := body(b, c)
	bodies = append(bodies, edited)
	if n := tr.Request(edited, "input", 2, nil); n != 3 {
		t.Fatalf("after reopen numbered %d", n)
	}
	r, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range bodies {
		got, err := r.Body(i + 1)
		if err != nil {
			t.Fatal(err)
		}
		var w bytes.Buffer
		_ = json.Compact(&w, want)
		if !bytes.Equal(got, w.Bytes()) || !r.Check(i+1) {
			t.Errorf("request %d: %s != %s", i+1, got, w.Bytes())
		}
	}
	if out := r.Output(2); len(out) != 1 || !bytes.Contains(out[0], []byte(`"c"`)) {
		t.Errorf("output: %s", out)
	}
	// Item blobs are stored once.
	if len(r.Blobs) != 4 { // a, b, c and one frame
		t.Errorf("%d blobs", len(r.Blobs))
	}
}

func TestDirBesideSession(t *testing.T) {
	if got := Dir(filepath.Join("h", "sessions", "x")); got != filepath.Join("h", "trace", "x") {
		t.Error(got)
	}
	if got := Dir(filepath.Join("w", "s")); got != filepath.Join("w", ".s.trace") {
		t.Error(got)
	}
}
