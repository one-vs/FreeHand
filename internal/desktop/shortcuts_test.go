package desktop

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/wailsapp/wails/v2/pkg/menu/keys"
)

func TestShortcutValidation(t *testing.T) {
	good := []map[string]string{
		{},
		{"new": "Mod+N", "switcher": "Mod+K", "files": "Alt+1", "panel": "Mod+Alt+Shift+/"},
		{"settings": "Mod+,", "sidebar": "Shift+`", "git": "Mod+Shift+="},
	}
	for _, set := range good {
		if err := ValidShortcuts(set); err != nil {
			t.Errorf("%v refused: %v", set, err)
		}
	}
	bad := []map[string]string{
		{"quit": "Mod+N"},                       // not an action
		{"new": "N"},                            // no modifier
		{"new": "Mod+n"},                        // lowercase
		{"new": "Mod+Enter"},                    // not a single key
		{"new": "Shift+Mod+N"},                  // modifiers out of order
		{"new": "Mod+Q"},                        // reserved
		{"new": "Mod+C"},                        // reserved
		{"new": "Mod+K", "switcher": "Mod+K"},   // twice
		{"new": "Ctrl+N"},                       // only Mod, Alt, Shift
		{"new": "Mod+N+K"},                      // two keys
		{"new": "Mod+Alt+Shift+Alt+N"},          // repeated modifier
		{"new": ""},                             // empty
		{"new": "Mod+N\n"},                      // trailing newline
		{"terminal": "Mod+Alt+Shift+Ä"},         // not a key the menu knows
		{"health": "Mod+Alt+Shift+F1"},          // a function key is not a single character
		{"tasks": "Mod+Alt+Shift+" + " "},       // a space of another kind
		{"git": "Mod+Alt+Shift+;", "files": ""}, // one empty among good ones
	}
	for _, set := range bad {
		if err := ValidShortcuts(set); err == nil {
			t.Errorf("%q accepted", set)
		}
	}
}

func TestShortcutBecomesTheMenusAccelerator(t *testing.T) {
	cases := map[string]*keys.Accelerator{
		"Mod+N":           {Key: "n", Modifiers: []keys.Modifier{keys.CmdOrCtrlKey}},
		"Alt+1":           {Key: "1", Modifiers: []keys.Modifier{keys.OptionOrAltKey}},
		"Mod+Shift+G":     {Key: "g", Modifiers: []keys.Modifier{keys.CmdOrCtrlKey, keys.ShiftKey}},
		"Mod+Alt+Shift+/": {Key: "/", Modifiers: []keys.Modifier{keys.CmdOrCtrlKey, keys.OptionOrAltKey, keys.ShiftKey}},
		"F11":             {Key: "f11"},
		"":                nil,
		"Hyper+N":         nil,
	}
	for in, want := range cases {
		if got := Accelerator(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %+v, want %+v", in, got, want)
		}
	}
}

func TestStateKeepsFolderBoundsAndShortcuts(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(filepath.Join(dir, "app"))
	if s.SelectedFolder() != "" || s.LastFolder() == "" {
		t.Fatal("first start")
	}
	s.RememberFolder(filepath.Join(dir, "gone"), false)
	if s.SelectedFolder() != "" {
		t.Fatal("a folder that is not there was kept")
	}
	s.RememberFolder(dir, false)
	s.Update(func(st *State) {
		st.Bounds = &Bounds{X: 10, Y: 20, Width: 900, Height: 700}
		st.Shortcuts = map[string]string{"new": "Mod+J"}
	})
	again := NewStore(filepath.Join(dir, "app"))
	if again.SelectedFolder() != dir || again.LastFolder() != dir {
		t.Fatalf("folder %q", again.SelectedFolder())
	}
	st := again.Read()
	if *st.Bounds != (Bounds{10, 20, 900, 700}) || st.Shortcuts["new"] != "Mod+J" {
		t.Fatalf("%+v", st)
	}
	again.RememberFolder("", true)
	if again.SelectedFolder() != "" {
		t.Fatal("not cleared")
	}
}

func TestRecoveryKeepsUntilAcknowledged(t *testing.T) {
	r := Recovery{Path: filepath.Join(t.TempDir(), "draft-recovery.json")}
	if err := r.Save(map[string]any{"freehand.drafts": map[string]any{"a": "one", "b": "two"}, "noside": true}); err != nil {
		t.Fatal(err)
	}
	if err := r.Save(map[string]any{"freehand.drafts": map[string]any{"b": "three"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Save(map[string]any{"token": "x"}); err == nil {
		t.Fatal("a key outside the page's own was kept")
	}
	got := r.Read()
	if !reflect.DeepEqual(got["freehand.drafts"], map[string]any{"a": "one", "b": "three"}) || got["noside"] != true {
		t.Fatalf("%v", got)
	}
	// the service took a and an older b: b stays
	if err := r.Ack(map[string]any{"freehand.drafts": map[string]any{"a": "one", "b": "two"}, "noside": true}); err != nil {
		t.Fatal(err)
	}
	if got := r.Read(); !reflect.DeepEqual(got, map[string]any{"freehand.drafts": map[string]any{"b": "three"}}) {
		t.Fatalf("%v", got)
	}
	if err := r.Ack(map[string]any{"freehand.drafts": map[string]any{"b": "three"}}); err != nil {
		t.Fatal(err)
	}
	if got := r.Read(); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}
