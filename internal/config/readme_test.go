package config

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var updateReadme = flag.Bool("update-readme", false, "rewrite the key table of README.md from config.Keys")

const (
	readmeKeysBegin = "<!-- keys:begin (generated from internal/config/keys.go: go test ./internal/config -run Readme -update-readme) -->"
	readmeKeysEnd   = "<!-- keys:end -->"
)

// readmeKeyTable is the table of every known key, as README.md holds it.
func readmeKeyTable() string {
	cell := func(s string) string { return strings.ReplaceAll(s, "|", `\|`) }
	var b strings.Builder
	b.WriteString("| Key | Type | Default | Set in | Description |\n|---|---|---|---|---|\n")
	for _, k := range Keys {
		doc := k.Doc
		if k.Open {
			doc += " (free-form fields)"
		}
		def := k.Default
		if def == "" {
			def = "—"
		}
		b.WriteString("| `" + k.Path + "` | " + cell(strings.ReplaceAll(k.Type, "|", " or ")) + " | " + cell(def) +
			" | " + k.Where + " | " + cell(doc) + " |\n")
	}
	return b.String()
}

// README.md describes every known key: its table is the one config.Keys
// makes, and each key is named in it.
func TestReadmeDescribesEveryKey(t *testing.T) {
	path := filepath.Join(moduleRoot(t), "README.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	before, rest, ok1 := strings.Cut(text, readmeKeysBegin+"\n")
	table, after, ok2 := strings.Cut(rest, readmeKeysEnd)
	if !ok1 || !ok2 {
		t.Fatalf("README.md lacks the key table markers %q ... %q", readmeKeysBegin, readmeKeysEnd)
	}
	want := readmeKeyTable()
	if *updateReadme {
		if err := os.WriteFile(path, []byte(before+readmeKeysBegin+"\n"+want+readmeKeysEnd+after), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, k := range Keys {
		if !strings.Contains(table, "| `"+k.Path+"` |") {
			t.Errorf("README.md does not describe the key %q", k.Path)
		}
	}
	if table != want {
		t.Errorf("the key table of README.md is not the one config.Keys makes; run go test ./internal/config -run Readme -update-readme")
	}
}
