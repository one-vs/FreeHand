package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// singleKey are the functions of this package whose key argument names one
// top-level key: a dot in it is part of the key, not a step into an object
// (that is GetPath(Path("a", "b"))).
var singleKey = map[string]bool{
	"Doc.Get": true, "Doc.Has": true, "Doc.String": true, "Doc.Set": true, "Doc.SetRaw": true,
	"Doc.Delete": true, "Doc.SetDefault": true, "Path": true, "SaveSetting": true,
}

// dottedKeyAllowed are the calls that mean a key with a dot in it, by file
// (relative to the module, forward slashes) and key, each with its reason.
var dottedKeyAllowed = map[string]string{
	"internal/config/config_test.go a.b": "tests that a key holding a dot is one top-level key",
}

// listedPackage is the part of `go list -json` the scan needs.
type listedPackage struct {
	ImportPath string
	Name       string
	Dir        string
	Export     string
	GoFiles    []string
	ImportMap  map[string]string
	DepOnly    bool
	Module     *struct{ Main bool }
	Error      *struct{ Err string }
}

// A config key with a dot passed to a single-key function reads or writes a
// top-level key named "a.b", never the field b of the object a; the mistake
// slipped in more than once (vg.*, wsl.*, swarm.max_parallel). Every Go file
// of the module (tests included, as built for this platform) is type-checked
// and each call of those functions with a constant key containing a dot
// fails the test unless dottedKeyAllowed names it with a reason.
func TestNoDottedSingleKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks the whole module")
	}
	hits, calls, err := scanDottedKeys(moduleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if calls < 50 {
		t.Fatalf("only %d single-key calls seen: the scan does not see the module", calls)
	}
	for _, h := range hits {
		t.Errorf("%s: a dot in a single key reads or writes the top-level key %q; "+
			"use GetPath/SetPath(config.Path(...)) for a nested field, or add it to dottedKeyAllowed with a reason", h.pos, h.key)
	}
	t.Logf("%d single-key calls checked, %d allowed by name", calls, len(dottedKeyAllowed))
}

// The scanner finds a dotted key in each single-key function, through a
// constant too, and leaves paths and other keys alone.
func TestScanDottedKeysFindsSamples(t *testing.T) {
	src := `package sample

import "github.com/one-vs/freehand-go/internal/config"

const nested = "vg.bin"

func f(d *config.Doc, k string) {
	d.Get("vg.run")
	d.Get(nested)
	_ = d.Has("plain")
	_ = d.Set("a.b" + "", 1)
	_ = config.Path("wsl", "net.work")
	d.GetPath(config.Path("vg", "run"))
	d.Get(k + ".x")
}
`
	hits, calls, err := checkFiles(map[string]string{"sample.go": src}, "sample", func(path string) (io.ReadCloser, error) {
		return exportOf(t, path)
	})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, h := range hits {
		keys = append(keys, h.key)
	}
	sort.Strings(keys)
	if strings.Join(keys, " ") != "a.b net.work vg.bin vg.run" || calls != 7 {
		t.Fatalf("hits %q, %d calls", keys, calls)
	}
}

type dottedHit struct{ pos, file, key string }

func moduleRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("go env GOMOD: %v", err)
	}
	return filepath.Dir(strings.TrimSpace(string(out)))
}

func goList(dir string, args ...string) ([]listedPackage, error) {
	cmd := exec.Command("go", append([]string{"list", "-e", "-export", "-deps", "-test",
		"-json=ImportPath,Name,Dir,Export,GoFiles,ImportMap,DepOnly,Module,Error"}, args...)...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v\n%s", err, stderr.String())
	}
	var pkgs []listedPackage
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return pkgs, nil
		} else if err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
}

// exportOf opens the export data of an import path, for the sample check.
func exportOf(t *testing.T, path string) (io.ReadCloser, error) {
	pkgs, err := goList(moduleRoot(t), path)
	if err != nil {
		return nil, err
	}
	for _, p := range pkgs {
		if p.ImportPath == path && p.Export != "" {
			return os.Open(p.Export)
		}
	}
	return nil, fmt.Errorf("no export data for %s", path)
}

func scanDottedKeys(root string) ([]dottedHit, int, error) {
	pkgs, err := goList(root, "./...")
	if err != nil {
		return nil, 0, err
	}
	exports := map[string]string{}
	withTests := map[string]bool{}
	for _, p := range pkgs {
		if p.Export != "" {
			exports[p.ImportPath] = p.Export
		}
		if base, _, ok := strings.Cut(p.ImportPath, " ["); ok && p.Module != nil && p.Module.Main {
			withTests[base] = true
		}
	}
	var hits []dottedHit
	calls := 0
	for _, p := range pkgs {
		if p.Module == nil || !p.Module.Main || p.DepOnly || strings.HasSuffix(p.ImportPath, ".test") {
			continue
		}
		if withTests[p.ImportPath] {
			continue // its test variant holds the same files and the tests
		}
		if p.Error != nil {
			return nil, 0, fmt.Errorf("%s: %s", p.ImportPath, p.Error.Err)
		}
		files := map[string]string{}
		for _, f := range p.GoFiles {
			b, err := os.ReadFile(filepath.Join(p.Dir, f))
			if err != nil {
				return nil, 0, err
			}
			rel, _ := filepath.Rel(root, filepath.Join(p.Dir, f))
			files[filepath.ToSlash(rel)] = string(b)
		}
		lookup := func(path string) (io.ReadCloser, error) {
			if m, ok := p.ImportMap[path]; ok {
				path = m
			}
			if e := exports[path]; e != "" {
				return os.Open(e)
			}
			return nil, fmt.Errorf("no export data for %s", path)
		}
		h, n, err := checkFiles(files, p.ImportPath, lookup)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %v", p.ImportPath, err)
		}
		calls += n
		for _, x := range h {
			if _, ok := dottedKeyAllowed[x.file+" "+x.key]; !ok {
				hits = append(hits, x)
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].pos < hits[j].pos })
	return hits, calls, nil
}

// checkFiles type-checks one package made of files (name → source) and
// returns the single-key calls with a dotted constant key, and how many
// single-key calls it saw.
func checkFiles(files map[string]string, path string, lookup importer.Lookup) ([]dottedHit, int, error) {
	fset := token.NewFileSet()
	var parsed []*ast.File
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, files[name], parser.SkipObjectResolution)
		if err != nil {
			return nil, 0, err
		}
		parsed = append(parsed, f)
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	var typeErrs []string
	conf := types.Config{Importer: importer.ForCompiler(fset, "gc", lookup),
		Error: func(err error) { typeErrs = append(typeErrs, err.Error()) }}
	_, _ = conf.Check(path, fset, parsed, info)
	if len(typeErrs) > 0 {
		return nil, 0, fmt.Errorf("type errors: %s", strings.Join(typeErrs[:min(5, len(typeErrs))], "; "))
	}
	var hits []dottedHit
	calls := 0
	for _, f := range parsed {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := singleKeyFunc(call.Fun, info)
			if name == "" || len(call.Args) == 0 {
				return true
			}
			calls++
			args := call.Args[:1]
			if name == "Path" {
				args = call.Args
			}
			for _, a := range args {
				tv := info.Types[a]
				if tv.Value == nil || tv.Value.Kind() != constant.String {
					continue
				}
				if key := constant.StringVal(tv.Value); strings.Contains(key, ".") {
					p := fset.Position(a.Pos())
					hits = append(hits, dottedHit{pos: fmt.Sprintf("%s:%d (%s)", p.Filename, p.Line, name), file: p.Filename, key: key})
				}
			}
			return true
		})
	}
	return hits, calls, nil
}

// singleKeyFunc names the single-key function fun calls ("Doc.Get", "Path"),
// or is "".
func singleKeyFunc(fun ast.Expr, info *types.Info) string {
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.Ident:
		id = f
	default:
		return ""
	}
	fn, ok := info.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "github.com/one-vs/freehand-go/internal/config" {
		return ""
	}
	name := fn.Name()
	if recv := fn.Type().(*types.Signature).Recv(); recv != nil {
		t := recv.Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		n, ok := t.(*types.Named)
		if !ok {
			return ""
		}
		name = n.Obj().Name() + "." + name
	}
	if singleKey[name] {
		return name
	}
	return ""
}
