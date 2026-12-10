package config

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const configPkg = "github.com/one-vs/freehand-go/internal/config"

// keyRead is one place where the code reads a config key: the key as a
// dotted path of its elements, and where.
type keyRead struct {
	key []string
	pos string
}

// keyFunc is a function that reads the config key it is given: the argument
// at arg is the last element of the key, after prefix.
type keyFunc struct {
	arg    int
	prefix []string
}

// scannedPkg is one type-checked package of the module.
type scannedPkg struct {
	pkg   *types.Package
	fset  *token.FileSet
	files []*ast.File
	info  *types.Info
}

// scanKeyReads type-checks every non-test package of the module at root and
// returns each read of a config key in it. A read is a call of Doc.Get,
// Doc.Has, Doc.String or Doc.GetPath with a constant key; a call of a
// function that passes one of its string parameters on as such a key (found
// to a fixed point, across packages); and gjson's Result.Get with a constant
// path on the result of a read, directly or through a variable.
func scanKeyReads(root string) ([]keyRead, []scannedPkg, error) {
	pkgs, err := goList(root, "./...")
	if err != nil {
		return nil, nil, err
	}
	exports := map[string]string{}
	for _, p := range pkgs {
		if p.Export != "" {
			exports[p.ImportPath] = p.Export
		}
	}
	var checked []scannedPkg
	for _, p := range pkgs {
		if p.Module == nil || !p.Module.Main || p.DepOnly || strings.HasSuffix(p.ImportPath, ".test") ||
			strings.Contains(p.ImportPath, " [") {
			continue
		}
		if p.Error != nil {
			return nil, nil, fmt.Errorf("%s: %s", p.ImportPath, p.Error.Err)
		}
		files := map[string]string{}
		for _, f := range p.GoFiles {
			b, err := os.ReadFile(filepath.Join(p.Dir, f))
			if err != nil {
				return nil, nil, err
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
		sp, err := typeCheck(files, p.ImportPath, lookup)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %v", p.ImportPath, err)
		}
		checked = append(checked, sp)
	}
	return keyReads(checked), checked, nil
}

// typeCheck parses and type-checks one package made of files (name → source).
func typeCheck(files map[string]string, path string, lookup importer.Lookup) (scannedPkg, error) {
	sp := scannedPkg{fset: token.NewFileSet()}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f, err := parser.ParseFile(sp.fset, name, files[name], parser.SkipObjectResolution)
		if err != nil {
			return sp, err
		}
		sp.files = append(sp.files, f)
	}
	sp.info = &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	var typeErrs []string
	conf := types.Config{Importer: importer.ForCompiler(sp.fset, "gc", lookup),
		Error: func(err error) { typeErrs = append(typeErrs, err.Error()) }}
	sp.pkg, _ = conf.Check(path, sp.fset, sp.files, sp.info)
	if len(typeErrs) > 0 {
		return sp, fmt.Errorf("type errors: %s", strings.Join(typeErrs[:min(5, len(typeErrs))], "; "))
	}
	return sp, nil
}

// funcRef names what a call expression calls: a function or method as
// "pkgpath.Name" or "pkgpath.Recv.Name", or a local variable holding a
// function literal as "local:pkgpath:name@pos"; "" for anything else.
func funcRef(fun ast.Expr, info *types.Info) string {
	var id *ast.Ident
	switch f := ast.Unparen(fun).(type) {
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.Ident:
		id = f
	default:
		return ""
	}
	return objRef(info.Uses[id])
}

func objRef(obj types.Object) string {
	switch o := obj.(type) {
	case *types.Func:
		if o.Pkg() == nil {
			return ""
		}
		name := o.Pkg().Path() + "." + o.Name()
		if recv := o.Type().(*types.Signature).Recv(); recv != nil {
			t := recv.Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			if n, ok := t.(*types.Named); ok {
				name = o.Pkg().Path() + "." + n.Obj().Name() + "." + o.Name()
			}
		}
		return name
	case *types.Var:
		if o.Pkg() == nil || o.Parent() == o.Pkg().Scope() {
			return ""
		}
		if _, ok := o.Type().Underlying().(*types.Signature); !ok {
			return ""
		}
		return fmt.Sprintf("local:%s:%s@%d", o.Pkg().Path(), o.Name(), o.Pos())
	}
	return ""
}

// funcBody is a function declaration or a function literal held in a local
// variable: what it is called by, its parameters in order, and its body.
type funcBody struct {
	ref    string
	params []types.Object
	body   *ast.BlockStmt
}

func funcBodies(sp scannedPkg) []funcBody {
	var out []funcBody
	params := func(ft *ast.FuncType) []types.Object {
		var ps []types.Object
		for _, field := range ft.Params.List {
			for _, n := range field.Names {
				ps = append(ps, sp.info.Defs[n])
			}
			if len(field.Names) == 0 {
				ps = append(ps, nil)
			}
		}
		return ps
	}
	for _, f := range sp.files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch d := n.(type) {
			case *ast.FuncDecl:
				if d.Body != nil {
					out = append(out, funcBody{objRef(sp.info.Defs[d.Name]), params(d.Type), d.Body})
				}
			case *ast.AssignStmt:
				if len(d.Lhs) == len(d.Rhs) {
					for i, l := range d.Lhs {
						id, ok1 := l.(*ast.Ident)
						lit, ok2 := d.Rhs[i].(*ast.FuncLit)
						if ok1 && ok2 {
							obj := sp.info.Defs[id]
							if obj == nil {
								obj = sp.info.Uses[id]
							}
							out = append(out, funcBody{objRef(obj), params(lit.Type), lit.Body})
						}
					}
				}
			}
			return true
		})
	}
	return out
}

// keyScan holds what is known while the reads are collected.
type keyScan struct {
	readers map[string]keyFunc
	// vars are the variables and parameters holding the result of a read,
	// with the keys it may be. Parameters are known by function and index
	// ("ref#i") so that a call from another package binds them too.
	vars   map[types.Object][][]string
	params map[string][][]string
	// paramOf names each parameter object as "ref#i".
	paramOf map[types.Object]string
}

func (ks *keyScan) bind(obj types.Object, keys [][]string) bool {
	return addKeys(ks.vars, obj, keys)
}

func addKeys[K comparable](m map[K][][]string, k K, keys [][]string) bool {
	changed := false
outer:
	for _, key := range keys {
		for _, have := range m[k] {
			if slicesEqual(have, key) {
				continue outer
			}
		}
		m[k] = append(m[k], key)
		changed = true
	}
	return changed
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// keyReads finds the reads in the checked packages.
func keyReads(pkgs []scannedPkg) []keyRead {
	ks := &keyScan{
		readers: map[string]keyFunc{
			configPkg + ".Doc.Get":    {},
			configPkg + ".Doc.Has":    {},
			configPkg + ".Doc.String": {},
		},
		vars:    map[types.Object][][]string{},
		params:  map[string][][]string{},
		paramOf: map[types.Object]string{},
	}
	bodies := make([][]funcBody, len(pkgs))
	for i, sp := range pkgs {
		bodies[i] = funcBodies(sp)
		for _, fb := range bodies[i] {
			for j, p := range fb.params {
				if p != nil && fb.ref != "" {
					ks.paramOf[p] = fmt.Sprintf("%s#%d", fb.ref, j)
				}
			}
		}
	}
	// A function that passes a parameter on as a key becomes a reader too.
	for changed := true; changed; {
		changed = false
		for i, sp := range pkgs {
			for _, fb := range bodies[i] {
				if _, ok := ks.readers[fb.ref]; ok || fb.ref == "" {
					continue
				}
				idx := map[types.Object]int{}
				for j, p := range fb.params {
					if p != nil {
						idx[p] = j
					}
				}
				ast.Inspect(fb.body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					elems, last := ks.callKey(call, sp.info)
					if id, ok := ast.Unparen(last).(*ast.Ident); ok && last != nil {
						if j, ok := idx[sp.info.Uses[id]]; ok {
							ks.readers[fb.ref] = keyFunc{arg: j, prefix: elems}
							changed = true
							return false
						}
					}
					return true
				})
			}
		}
	}
	// Results of reads held in variables or passed as gjson.Result
	// parameters, to a fixed point.
	for changed := true; changed; {
		changed = false
		for _, sp := range pkgs {
			for _, f := range sp.files {
				ast.Inspect(f, func(n ast.Node) bool {
					switch s := n.(type) {
					case *ast.AssignStmt:
						if len(s.Lhs) == len(s.Rhs) {
							for i, l := range s.Lhs {
								id, ok := l.(*ast.Ident)
								if !ok {
									continue
								}
								obj := sp.info.Defs[id]
								if obj == nil {
									obj = sp.info.Uses[id]
								}
								if obj != nil && ks.bind(obj, ks.readKeys(s.Rhs[i], sp.info)) {
									changed = true
								}
							}
						}
					case *ast.ValueSpec:
						if len(s.Names) == len(s.Values) {
							for i, id := range s.Names {
								if obj := sp.info.Defs[id]; obj != nil && ks.bind(obj, ks.readKeys(s.Values[i], sp.info)) {
									changed = true
								}
							}
						}
					case *ast.CallExpr:
						ref := funcRef(s.Fun, sp.info)
						if ref == "" {
							return true
						}
						for i, a := range s.Args {
							if keys := ks.readKeys(a, sp.info); keys != nil &&
								addKeys(ks.params, fmt.Sprintf("%s#%d", ref, i), keys) {
								changed = true
							}
						}
					}
					return true
				})
			}
		}
	}
	var reads []keyRead
	for _, sp := range pkgs {
		for _, f := range sp.files {
			ast.Inspect(f, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					for _, k := range ks.readKeys(call, sp.info) {
						p := sp.fset.Position(call.Pos())
						reads = append(reads, keyRead{key: k, pos: fmt.Sprintf("%s:%d", p.Filename, p.Line)})
					}
				}
				return true
			})
		}
	}
	return reads
}

// callKey returns the key a reader call reads: its leading constant
// elements, and the expression of the last element (nil when the call is
// not a read).
func (ks *keyScan) callKey(call *ast.CallExpr, info *types.Info) ([]string, ast.Expr) {
	name := funcRef(call.Fun, info)
	if name == configPkg+".Doc.GetPath" && len(call.Args) == 1 {
		inner, ok := ast.Unparen(call.Args[0]).(*ast.CallExpr)
		if !ok {
			return nil, nil
		}
		if funcRef(inner.Fun, info) != configPkg+".Path" || len(inner.Args) == 0 {
			return nil, nil
		}
		var elems []string
		for _, a := range inner.Args[:len(inner.Args)-1] {
			s, ok := constString(a, info)
			if !ok {
				return nil, nil
			}
			elems = append(elems, s)
		}
		return elems, inner.Args[len(inner.Args)-1]
	}
	kf, ok := ks.readers[name]
	if !ok || kf.arg >= len(call.Args) {
		return nil, nil
	}
	return kf.prefix, call.Args[kf.arg]
}

// readKeys are the keys a read expression may read, or nil.
func (ks *keyScan) readKeys(e ast.Expr, info *types.Info) [][]string {
	e = ast.Unparen(e)
	if id, ok := e.(*ast.Ident); ok {
		obj := info.Uses[id]
		if obj == nil {
			return nil
		}
		keys := ks.vars[obj]
		if p, ok := ks.paramOf[obj]; ok {
			keys = append(append([][]string(nil), keys...), ks.params[p]...)
		}
		return keys
	}
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return nil
	}
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && len(call.Args) == 1 &&
		funcRef(call.Fun, info) == "github.com/tidwall/gjson.Result.Get" {
		s, ok := constString(call.Args[0], info)
		if !ok {
			return nil
		}
		var keys [][]string
		for _, parent := range ks.readKeys(sel.X, info) {
			keys = append(keys, append(append([]string(nil), parent...), strings.Split(s, ".")...))
		}
		return keys
	}
	elems, last := ks.callKey(call, info)
	if last == nil {
		return nil
	}
	s, ok := constString(last, info)
	if !ok {
		return nil
	}
	return [][]string{append(append([]string(nil), elems...), s)}
}

func constString(e ast.Expr, info *types.Info) (string, bool) {
	tv := info.Types[e]
	if tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}
