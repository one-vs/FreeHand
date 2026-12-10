package config

import (
	"go/types"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// readsNotConfig are reads the scan sees on a Doc that is not a config file,
// by file (relative to the module, forward slashes) and key, with the reason.
var readsNotConfig = map[string]string{
	"internal/control/commands.go turn_id": "workbench.json, the page's state of a session",
	"internal/server/bench.go models":      "reads the key models of the built-in defaults, which hold no such key: the value is always null",
}

// readElsewhere are keys read in a way the scan does not follow, with the
// file that reads them (it must name the key in quotes) and how.
var readElsewhere = map[string][2]string{
	"next_question": {"internal/control/session.go", "read from the session's config held as a gjson.Result"},
	"notify":        {"web/static/app.js", "read by the web page from /api/settings"},
}

// unreadKeys are known keys nothing reads, with the reason they are known.
var unreadKeys = map[string]string{
	"_doc":            "descriptions written to new session configs for the person",
	"image_max_bytes": "written to new session configs by the defaults; the image limit is fixed in the server",
}

// decodedInto are objects read whole and decoded into a Go struct: their
// known fields must be the struct's JSON fields.
var decodedInto = map[string]string{
	"shell_environment_policy": "github.com/one-vs/freehand-go/internal/tool.EnvPolicy",
	"output_filter":            "github.com/one-vs/freehand-go/internal/tool.FilterConfig",
}

// The list of known keys is the list of keys the code reads: every key a
// non-test source reads (Doc.Get/Has/String/GetPath, a function passing its
// parameter on as a key, gjson's Get on a read value) is known, and every
// known key is read.
func TestKnownKeysMatchReads(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks the whole module")
	}
	root := moduleRoot(t)
	reads, pkgs, err := scanKeyReads(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(reads) < 200 {
		t.Fatalf("only %d reads seen: the scan does not see the module", len(reads))
	}
	read := map[string]bool{}
	for _, r := range reads {
		file, _, _ := strings.Cut(r.pos, ":")
		path := strings.Join(r.key, ".")
		if _, ok := readsNotConfig[file+" "+path]; ok {
			continue
		}
		known := ""
		for i := 1; i <= len(r.key); i++ {
			p := strings.Join(r.key[:i], ".")
			k, ok := LookupKey(p)
			if !ok {
				break
			}
			known = p
			if k.Open {
				break
			}
		}
		if k, _ := LookupKey(known); known == "" || (known != path && !k.Open) {
			t.Errorf("%s reads the config key %q, which is not in config.Keys", r.pos, path)
			continue
		}
		for i := 1; i <= strings.Count(known, ".")+1; i++ {
			read[strings.Join(strings.Split(known, ".")[:i], ".")] = true
		}
	}
	for key, at := range readElsewhere {
		b, err := os.ReadFile(filepath.Join(root, at[0]))
		if err != nil || !strings.Contains(string(b), `"`+key+`"`) {
			t.Errorf("readElsewhere: %s no longer names %q", at[0], key)
		}
		if read[key] {
			t.Errorf("readElsewhere: the scan now sees %q read; take it off the list", key)
		}
		read[key] = true
	}
	for parent, typ := range decodedInto {
		fields := structJSONFields(t, pkgs, typ)
		var known []string
		for _, k := range Keys {
			if strings.HasPrefix(k.Path, parent+".") {
				known = append(known, strings.TrimPrefix(k.Path, parent+"."))
				if read[parent] {
					read[k.Path] = true
				}
			}
		}
		sort.Strings(known)
		if !reflect.DeepEqual(fields, known) {
			t.Errorf("%s is decoded into %s with fields %q, but the known keys under it are %q", parent, typ, fields, known)
		}
	}
	for _, k := range Keys {
		_, unread := unreadKeys[k.Path]
		switch {
		case read[k.Path] && unread:
			t.Errorf("%q is read now: take it off unreadKeys", k.Path)
		case !read[k.Path] && !unread:
			t.Errorf("config.Keys has %q, but no code reads it", k.Path)
		}
	}
	t.Logf("%d reads, %d known keys", len(reads), len(Keys))
}

// structJSONFields are the JSON names of the fields of the named struct
// ("import/path.Type"), sorted.
func structJSONFields(t *testing.T, pkgs []scannedPkg, typ string) []string {
	t.Helper()
	i := strings.LastIndexByte(typ, '.')
	for _, sp := range pkgs {
		if sp.pkg == nil || sp.pkg.Path() != typ[:i] {
			continue
		}
		obj := sp.pkg.Scope().Lookup(typ[i+1:])
		if obj == nil {
			break
		}
		st, ok := obj.Type().Underlying().(*types.Struct)
		if !ok {
			break
		}
		var out []string
		for j := 0; j < st.NumFields(); j++ {
			name, _, _ := strings.Cut(reflect.StructTag(st.Tag(j)).Get("json"), ",")
			if name != "" && name != "-" && st.Field(j).Exported() {
				out = append(out, name)
			}
		}
		sort.Strings(out)
		return out
	}
	t.Fatalf("no struct %s in the module", typ)
	return nil
}

// Every key of the built-in session defaults is known, and the registry has
// no key twice, each with a type, a place and a description.
func TestKnownKeysCoverDefaults(t *testing.T) {
	seen := map[string]bool{}
	for _, k := range Keys {
		if seen[k.Path] {
			t.Errorf("%q is listed twice", k.Path)
		}
		seen[k.Path] = true
		if k.Type == "" || k.Doc == "" || (k.Where != InSettings && k.Where != InSession && k.Where != InBoth) {
			t.Errorf("%q lacks a type, a description or a place: %+v", k.Path, k)
		}
		if i := strings.LastIndexByte(k.Path, '.'); i >= 0 && !seen[k.Path[:i]] {
			t.Errorf("%q is listed before (or without) its object %q", k.Path, k.Path[:i])
		}
	}
	if u := UnknownKeys(DefaultConfig()); len(u) > 0 {
		t.Errorf("the defaults hold unknown keys: %v", u)
	}
	gjson.ParseBytes(defaultConfig).ForEach(func(k, _ gjson.Result) bool {
		if !seen[k.String()] {
			t.Errorf("default key %q is not known", k.String())
		}
		return true
	})
}

// Unknown keys are found at the top and inside known objects, never inside
// open ones, with the closest known key suggested.
func TestKnownKeysUnknown(t *testing.T) {
	d, err := ParseDoc([]byte(`{
		"model": "m", "modle": "x", "executer": "wsl", "worktree_root": true, "zzzz": 1,
		"vg": {"run": ["vg-pult", "run"], "session_evn": "S", "rnu": 1},
		"wsl": {"distro": "U", "worktree_roots": true, "colour": 1},
		"vg.addr": "a/b",
		"mcp_servers": {"anything": {"command": "x", "whatever": 1}},
		"projects": {"/home/x": "trusted"},
		"compaction": {"enabled": true, "model_overrides": {"p/m": {"anything": 1}}, "enabeld": true},
		"request_extra": {"reasoning": {"effort": "high"}},
		"model_defaults": {"context_window": 1},
		"shell_environment_policy": {"inherit": "core", "exclud": ["X"]}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, u := range UnknownKeys(d) {
		got = append(got, u.String())
	}
	want := []string{
		`unknown key "modle" (did you mean "model"?)`,
		`unknown key "executer" (did you mean "executor"?)`,
		`unknown key "worktree_root" (did you mean "wsl.worktree_root"?)`,
		`unknown key "zzzz"`,
		`unknown key "vg.session_evn" (did you mean "vg.session_env"?)`,
		`unknown key "vg.rnu" (did you mean "vg.run"?)`,
		`unknown key "wsl.worktree_roots" (did you mean "wsl.worktree_root"?)`,
		`unknown key "wsl.colour"`,
		`unknown key "vg.addr": a dot does not nest; write "vg": {"addr": ...}`,
		`unknown key "compaction.enabeld" (did you mean "compaction.enabled"?)`,
		`unknown key "shell_environment_policy.exclud" (did you mean "shell_environment_policy.exclude"?)`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unknown keys:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if u := UnknownKeys(NewDoc()); len(u) != 0 {
		t.Fatalf("empty doc: %v", u)
	}
}

func TestKnownKeysEditDistance(t *testing.T) {
	for _, c := range []struct {
		a, b string
		n    int
	}{{"", "", 0}, {"abc", "", 3}, {"kitten", "sitting", 3}, {"vg.rnu", "vg.run", 2}, {"wsl", "wsl", 0}, {"ключ", "клюв", 1}} {
		if got := editDistance(c.a, c.b); got != c.n {
			t.Errorf("editDistance(%q, %q) = %d, want %d", c.a, c.b, got, c.n)
		}
	}
}

// The scan follows each way the code reads a key: direct calls, paths,
// wrappers with the key as a parameter (closures too), gjson's Get on a read
// value held in a variable or passed to a function.
func TestKnownKeysScanFindsSamples(t *testing.T) {
	src := `package sample

import (
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/tidwall/gjson"
)

type s struct{ d *config.Doc }

func (x s) get(key string) gjson.Result { return x.d.Get(key) }
func (x s) str(key string) string     { return x.get(key).String() }
func vg(d *config.Doc, key string) gjson.Result { return d.GetPath(config.Path("vg", key)) }

func apply(o gjson.Result) { _ = o.Get("enabled") }

func f(d *config.Doc, k string) {
	_ = d.Has("a")
	_ = d.String("b")
	_ = d.GetPath(config.Path("wsl", "distro"))
	_ = s{d}.str("c")
	_ = vg(d, "run")
	positive := func(key string) bool { return d.Get(key).Int() > 0 }
	_ = positive("max_x")
	c := d.Get("compaction")
	apply(c)
	_ = d.Get("gateway").Get("api_base")
	_ = d.Get(k)
	var r gjson.Result
	_ = r.Get("not_config")
}
`
	sp, err := typeCheck(map[string]string{"sample.go": src}, "sample", func(path string) (io.ReadCloser, error) {
		return exportOf(t, path)
	})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, r := range keyReads([]scannedPkg{sp}) {
		seen[strings.Join(r.key, ".")] = true
	}
	var got []string
	for k := range seen {
		got = append(got, k)
	}
	sort.Strings(got)
	want := "a b c compaction compaction.enabled gateway gateway.api_base max_x vg.run wsl.distro"
	if strings.Join(got, " ") != want {
		t.Fatalf("keys %q\nwant  %q", strings.Join(got, " "), want)
	}
}
