package workbench

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/config"
)

func listFiles(s Session, cwd string, data map[string]any) any {
	base := cwd
	if str(data, "root") == "session" {
		base = resolve(s.Dir)
	}
	folder := inside(base, orDot(str(data, "path")), true)
	st, err := os.Stat(folder)
	require(err == nil && st.IsDir(), "Select a directory.")
	entries, err := os.ReadDir(folder)
	must(err)
	type entry struct {
		name string
		dir  bool
	}
	list := make([]entry, 0, len(entries))
	for _, e := range entries {
		dir := false
		if fi, err := os.Stat(filepath.Join(folder, e.Name())); err == nil {
			dir = fi.IsDir()
		}
		list = append(list, entry{e.Name(), dir})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].dir != list[j].dir {
			return list[i].dir
		}
		return strings.ToLower(list[i].name) < strings.ToLower(list[j].name)
	})
	rows := []any{}
	for _, e := range list {
		if len(rows) >= 2000 {
			break
		}
		path := filepath.Join(folder, e.name)
		if e.name == ".git" || !within(base, resolve(path)) {
			continue
		}
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		link := false
		if li, err := os.Lstat(path); err == nil {
			link = li.Mode()&os.ModeSymlink != 0
		}
		rows = append(rows, map[string]any{"name": e.name, "path": path, "directory": fi.IsDir(),
			"bytes": fi.Size(), "modified": float64(fi.ModTime().UnixNano()) / 1e9, "symlink": link})
	}
	return map[string]any{"root": base, "folder": folder, "items": rows, "cut": len(rows) == 2000}
}

func csvPreview(cwd string, data map[string]any) any {
	path := inside(cwd, str(data, "path"), true)
	st, err := os.Stat(path)
	require(err == nil && !st.IsDir() && st.Size() <= 2_000_000, "CSV preview is limited to 2 MB.")
	raw, err := os.ReadFile(path)
	must(err)
	require(utf8.Valid(raw), "CSV must be UTF-8 encoded.")
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	r := csv.NewReader(bytes.NewReader(raw))
	if strings.ToLower(filepath.Ext(path)) == ".tsv" {
		r.Comma = '\t'
	}
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	rows := [][]string{}
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			if row == nil {
				break
			}
		}
		if len(row) > 100 {
			row = row[:100]
		}
		rows = append(rows, row)
		if len(rows) > 1000 {
			break
		}
	}
	cut := len(rows) > 1000
	if cut {
		rows = rows[:1000]
	}
	return map[string]any{"rows": rows, "cut": cut, "path": path}
}

// scripts are the person's own commands for a project, from their settings,
// never from the repository: opening a folder runs nothing from it.
func scripts(project string) []any {
	out := []any{}
	if project == "" {
		return out
	}
	saved := config.LoadSettings().Get("project_scripts")
	if !saved.IsObject() {
		return out
	}
	items := saved.Get(config.Path(project))
	if !items.IsArray() {
		return out
	}
	for _, it := range items.Array() {
		if it.IsObject() {
			out = append(out, it.Value())
		}
	}
	return out
}

func saveScripts(project string, raw any) []any {
	items, ok := raw.([]any)
	require(ok && len(items) <= 30, "Save up to 30 scripts.")
	clean := []any{}
	for _, it := range items {
		m, ok := it.(map[string]any)
		require(ok, "Invalid script.")
		name, command := "", ""
		if truthy(m["name"]) {
			name = strings.TrimSpace(pyStr(m["name"]))
		}
		if truthy(m["command"]) {
			command = strings.TrimSpace(pyStr(m["command"]))
		}
		require(name != "" && command != "" && utf8.RuneCountInString(name) <= 60 &&
			utf8.RuneCountInString(command) <= 4000 && !strings.Contains(command, "\n"),
			"Each script needs a name (up to 60 characters) and one command line.")
		clean = append(clean, script{name, command, truthy(m["setup"])})
	}
	must(config.UpdateSettings(func(d *config.Doc) error {
		key := config.Path("project_scripts")
		saved := d.GetPath(key)
		if !saved.IsObject() {
			if err := d.SetRawPath(key, []byte("{}")); err != nil {
				return err
			}
		}
		p := key + "." + config.Path(project)
		if len(clean) > 0 {
			return d.SetPath(p, clean)
		}
		d.DeletePath(p)
		return nil
	}))
	return clean
}

func pyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

type script struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	Setup   bool   `json:"setup"`
}

func openFolder(cwd string) {
	var args []string
	switch runtime.GOOS {
	case "darwin":
		args = []string{"/usr/bin/open", cwd}
	case "windows":
		args = []string{"explorer.exe", cwd}
	default:
		args = []string{"xdg-open", cwd}
	}
	if runtime.GOOS == "windows" {
		// explorer.exe exits with 1 even when it opened the folder.
		defer func() {
			if p := recover(); p != nil {
				if e, ok := p.(*Error); !ok || strings.HasPrefix(e.Msg, "Could not start") {
					panic(p)
				}
			}
		}()
	}
	runCmd(cwd, args, 20*time.Second)
}
