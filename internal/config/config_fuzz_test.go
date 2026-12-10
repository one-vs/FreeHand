package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// FuzzLoadConfig: any bytes in config.json either fail to load with a
// readable message or give a JSON object; its unknown keys are listed without
// a panic and none of them is a known key; merged over the defaults, every
// key the person wrote keeps the value they wrote.
func FuzzLoadConfig(f *testing.F) {
	f.Add(DefaultConfigBytes())
	f.Add([]byte(`{"provider":"anthropic","vg":{"run":["vg-pult","run"],"addr":"a/b/c","x":1},"wsl.distro":"U"}`))
	f.Add([]byte(`{"modle":"gpt","worktree_root":"/w","mcp_servers":{"s":{"command":"x"}}}`))
	f.Add([]byte(`{"progress_updates":"yes"}`))
	f.Add([]byte(`["not", "an", "object"]`))
	f.Add([]byte("{\"k\":\"\xff\"}"))
	f.Add([]byte(`{"a.b":{"c":1},"#":2,"@this":3,"*":4,"x|y":5}`))
	for _, name := range []string{"settings.example.json", "config.example.json"} {
		if b, err := os.ReadFile(filepath.Join("..", "..", name)); err == nil {
			f.Add(b)
		}
	}
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, raw []byte) {
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		d, err := readSettings(path)
		if err != nil {
			if !strings.Contains(err.Error(), path) {
				t.Fatalf("message does not name the file: %v", err)
			}
			if _, perr := ParseDoc(raw); perr == nil && utf8.Valid(raw) {
				t.Fatalf("a usable object refused: %v", err)
			}
			return
		}
		if !json.Valid(d.Bytes()) || !gjson.ParseBytes(d.Bytes()).IsObject() {
			t.Fatalf("loaded settings are not an object: %q", d.Bytes())
		}
		for _, u := range UnknownKeys(d) {
			if _, known := LookupKey(u.Path); known && !u.Dotted {
				t.Fatalf("known key %q listed as unknown", u.Path)
			}
			if u.String() == "" {
				t.Fatal("empty warning")
			}
		}
		keys := d.Keys()
		seen := map[string]bool{}
		for _, k := range keys {
			if seen[k] {
				t.Fatalf("key %q listed twice in %s", k, d.Bytes())
			}
			seen[k] = true
		}
		merged, err := Merge(DefaultConfig(), d)
		if err != nil {
			t.Fatalf("Merge: %v", err)
		}
		if !json.Valid(merged.Bytes()) {
			t.Fatalf("merged config is not JSON: %q", merged.Bytes())
		}
		for _, k := range keys {
			if got, want := merged.Get(k).Raw, d.Get(k).Raw; got != want {
				t.Fatalf("key %q: merged %s, written %s", k, got, want)
			}
		}
	})
}

// FuzzDocSetGet: a value set under any key name is read back under that name,
// and the key is listed once.
func FuzzDocSetGet(f *testing.F) {
	for _, k := range []string{"model", "a.b", "#", "@this", "*", "x?", "k|v", `back\slash`, "", "日本"} {
		f.Add(k, "v")
	}
	f.Fuzz(func(t *testing.T, key, value string) {
		if !utf8.ValidString(key) || !utf8.ValidString(value) {
			t.Skip("JSON text is UTF-8")
		}
		d, err := ParseDoc([]byte(`{"model":"m","vg":{"run":["x"]}}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Set(key, value); err != nil {
			t.Skipf("key refused: %v", err)
		}
		if !json.Valid(d.Bytes()) {
			t.Fatalf("Set(%q) made invalid JSON: %q", key, d.Bytes())
		}
		if got := d.Get(key); got.Type != gjson.String || got.Str != value {
			t.Fatalf("Set(%q, %q) then Get = %s; doc %s", key, value, got.Raw, d.Bytes())
		}
		n := 0
		for _, k := range d.Keys() {
			if k == key {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("key %q listed %d times in %s", key, n, d.Bytes())
		}
		if key != "model" && d.String("model") != "m" {
			t.Fatalf("Set(%q) changed model: %s", key, d.Bytes())
		}
		d.Delete(key)
		if d.Has(key) {
			t.Fatalf("Delete(%q) left it in %s", key, d.Bytes())
		}
	})
}

// TestDuplicateKeyIsReadTheSameEverywhere: a key written twice in config.json
// has one value: the checks of the file and the merged config see the same one.
func TestDuplicateKeyIsReadTheSameEverywhere(t *testing.T) {
	user, err := ParseDoc([]byte(`{"progress_updates": true, "progress_updates": "sometimes"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateSessionConfig(user); err != nil {
		return // the file is refused: nothing reaches the merged config
	}
	merged, err := Merge(DefaultConfig(), user)
	if err != nil {
		t.Fatal(err)
	}
	if checked, used := user.Get("progress_updates").Raw, merged.Get("progress_updates").Raw; checked != used {
		t.Fatalf("a duplicate key is validated as %s but used as %s", checked, used)
	}
	nested, err := ParseDoc([]byte(`{"vg": {"addr": "a/b/c", "addr": "d/e/f"}}`))
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ VG struct{ Addr string } }
	if err := json.Unmarshal(nested.Bytes(), &v); err != nil || nested.GetPath("vg.addr").Str != v.VG.Addr {
		t.Fatalf("a nested duplicate is read as %s here and %q by encoding/json", nested.GetPath("vg.addr").Raw, v.VG.Addr)
	}
}

// TestAKeyStartingWithAColonIsKeptAsWritten: a key whose name starts with ':'
// (an MCP server or a model named so) is stored and read under that name and
// leaves the key without the colon alone.
func TestAKeyStartingWithAColonIsKeptAsWritten(t *testing.T) {
	d, err := ParseDoc([]byte(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Set(":model", "other"); err != nil {
		t.Fatal(err)
	}
	if d.String("model") != "m" || d.String(":model") != "other" {
		t.Fatalf("Set(\":model\") gives %s", d.Bytes())
	}
}
