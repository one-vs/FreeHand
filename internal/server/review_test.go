package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/control/controltest"
)

func TestFilePreviewDropsTheByteOrderMarkAndKeepsText(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "a.txt")
	_ = os.WriteFile(plain, []byte("Feffer notes\n"), 0o644)
	info, err := filePreview(plain)
	if err != nil || info["text"] != "Feffer notes\n" {
		t.Fatalf("text starting with Feff: %v %v", info["text"], err)
	}
	bom := filepath.Join(dir, "b.txt")
	_ = os.WriteFile(bom, []byte("\xef\xbb\xbfhello\n"), 0o644)
	info, err = filePreview(bom)
	if err != nil || info["text"] != "hello\n" {
		t.Fatalf("byte order mark: %q %v", info["text"], err)
	}
}

func TestSearchSurvivesLettersWhoseLowerCaseIsLonger(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t, controltest.Step{Text: "ok"})
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	ev := c.events(sid, "")
	text := strings.Repeat("Ⱥ", 50) + " needle"
	c.request("/api/sessions/"+sid+"/message", map[string]any{"text": text})
	ev.wait(t, "idle")
	c.request("/api/sessions/"+sid+"/title", map[string]any{"title": "plain"})
	st, found := c.request("/api/search?q=needle", nil)
	if st != 200 {
		t.Fatalf("search: %d %v", st, found)
	}
	hits, _ := found["hits"].([]any)
	if len(hits) != 1 || !strings.Contains(hits[0].(map[string]any)["line"].(string), "needle") {
		t.Fatalf("hits: %v", hits)
	}
}

func TestSaveAsRefusesADestinationInsideTheSourceNamedWithDots(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t, controltest.Step{Text: "ok"})
	trust(t, c.cwd)
	_ = os.WriteFile(filepath.Join(c.cwd, "f.txt"), []byte("x"), 0o644)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	dest := filepath.Join(c.cwd, "..copy")
	st, out := c.request("/api/workbench/save-as", map[string]any{"session": sid, "path": ".", "destination": dest})
	if st != 400 {
		t.Fatalf("save-as into the source: %d %v", st, out)
	}
	if _, err := os.Lstat(dest); err == nil {
		t.Fatal("the copy was made inside the source")
	}
}
