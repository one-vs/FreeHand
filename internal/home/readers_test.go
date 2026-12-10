package home_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/snapshots"
	"github.com/one-vs/freehand-go/internal/transcript"
)

// readerCase is one reader of a state file: the file, two versions the writer
// alternates between, and the reader itself, which reports what is wrong with
// what it read ("" when it read one of the versions whole).
type readerCase struct {
	name     string
	path     func(dir string) string
	versions [2]string
	read     func(dir string) string
}

func readerCases() []readerCase {
	entries := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf(`{"commit": "%040d", "label": "turn", "time": %d}`, i, i)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	items := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf(`{"role": "user", "content": "message %d"}`, i)
		}
		return `{"items": [` + strings.Join(parts, ", ") + `]}`
	}
	account := func(id string) string {
		return `{"active": "` + id + `", "accounts": {"` + id + `": {"id": "` + id + `", "kind": "api_key"}}}`
	}
	return []readerCase{
		{"snapshots.Entries", func(d string) string { return filepath.Join(d, "snapshots.json") },
			[2]string{entries(40), entries(60)},
			func(d string) string {
				if n := len(snapshots.New(d, d).Entries()); n != 40 && n != 60 {
					return fmt.Sprintf("%d checkpoints", n)
				}
				return ""
			}},
		{"session.ReadInfo/session.json", func(d string) string { return filepath.Join(d, "session.json") },
			[2]string{`{"id": "s1", "cwd": "/w", "title": "one"}`, `{"id": "s1", "cwd": "/w", "title": "two"}`},
			func(d string) string {
				if in, ok := session.ReadInfo(d); !ok || in.ID != "s1" {
					return "no session"
				}
				return ""
			}},
		{"session.ReadInfo/meta.json", func(d string) string { return home.Session(d).Meta() },
			[2]string{`{"turn": 3}`, `{"turn": 4}`},
			func(d string) string {
				if in, _ := session.ReadInfo(d); in.Turns != 3 && in.Turns != 4 {
					return fmt.Sprintf("%d turns", in.Turns)
				}
				return ""
			}},
		{"session.ReadInfo/messages.json", func(d string) string { return filepath.Join(d, "messages.json") },
			[2]string{`[{"text": "a", "at": 1}]`, `[{"text": "a", "at": 1}, {"text": "b", "at": 2}]`},
			func(d string) string {
				if in, _ := session.ReadInfo(d); !in.HasMessages {
					return "no messages"
				}
				return ""
			}},
		{"config.LoadSessionConfig", func(d string) string { return filepath.Join(d, "config.json") },
			[2]string{`{"model": "m-one"}`, `{"model": "m-two"}`},
			func(d string) string {
				cfg, _, err := config.LoadSessionConfig(filepath.Join(d, "config.json"))
				if err != nil {
					return err.Error()
				}
				if m := cfg.Get("model").String(); m != "m-one" && m != "m-two" {
					return "model " + m
				}
				return ""
			}},
		{"config.ReadSettings", func(string) string { return home.ConfigPath() },
			[2]string{`{"model": "m-one"}`, `{"model": "m-two"}`},
			func(string) string {
				d, err := config.ReadSettings()
				if err != nil {
					return err.Error()
				}
				if m := d.Get("model").String(); m != "m-one" && m != "m-two" {
					return "model " + m
				}
				return ""
			}},
		{"session.ModelsCache", func(string) string { return home.ModelsPath() },
			[2]string{`{"models": {"a": {}}}`, `{"models": {"a": {}, "b": {}}}`},
			func(string) string {
				if !session.ModelsCache().Get("models.a").Exists() {
					return "no models"
				}
				return ""
			}},
		{"transcript.File.Load", func(d string) string { return home.Session(d).Transcript() },
			[2]string{items(20), items(30)},
			func(d string) string {
				items, err := transcript.ForSession(home.Session(d)).Load()
				if err != nil {
					return err.Error()
				}
				if n := len(items); n != 20 && n != 30 {
					return fmt.Sprintf("%d items", n)
				}
				return ""
			}},
		{"transcript.File.CheckEdited", func(d string) string { return home.Session(d).Transcript() },
			[2]string{items(20), items(30)},
			func(d string) string {
				ed, err := transcript.ForSession(home.Session(d)).CheckEdited()
				if err != nil {
					return err.Error()
				}
				if ed == nil || (len(ed.Items) != 20 && len(ed.Items) != 30) {
					return "no edit seen"
				}
				return ""
			}},
		{"auth.Store.Active", func(d string) string { return (&auth.Store{Root: d}).Path() },
			[2]string{account("k1"), account("k1")},
			func(d string) string {
				a, err := (&auth.Store{Root: d}).Active()
				if err != nil {
					return err.Error()
				}
				if a == nil {
					return "no active account"
				}
				return ""
			}},
	}
}

// TestStateReadersNeverSeeAFileBeingReplacedAsMissing: while a writer replaces
// a state file over and over through home.WriteFile, the functions that read
// it always get one of the whole versions: never "no file", an empty value or
// an error; and none of the replacements is refused.
func TestStateReadersNeverSeeAFileBeingReplacedAsMissing(t *testing.T) {
	t.Setenv(home.EnvHome, t.TempDir())
	for _, c := range readerCases() {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := c.path(dir)
			if err := home.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"id": "s1", "cwd": "/w"}`), home.ModeFile); err != nil {
				t.Fatal(err)
			}
			if err := home.WriteFile(path, []byte(c.versions[0]), home.ModeFile); err != nil {
				t.Fatal(err)
			}
			var (
				done        atomic.Bool
				wrong, runs atomic.Int64
				first       atomic.Value
				wg          sync.WaitGroup
			)
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for !done.Load() {
						runs.Add(1)
						if bad := c.read(dir); bad != "" {
							wrong.Add(1)
							first.CompareAndSwap(nil, bad)
						}
					}
				}()
			}
			refused := 0
			var last error
			for i := range 300 {
				if err := home.WriteFile(path, []byte(c.versions[i%2]), home.ModeFile); err != nil {
					refused++
					last = err
				}
			}
			done.Store(true)
			wg.Wait()
			if wrong.Load() > 0 || refused > 0 {
				t.Fatalf("%d of %d reads wrong (first: %v); %d of 300 writes refused (last: %v)",
					wrong.Load(), runs.Load(), first.Load(), refused, last)
			}
		})
	}
}
