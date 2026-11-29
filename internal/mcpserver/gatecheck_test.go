package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The shared parts of the type-based source checks of the input gates: the SOL gate
// (sol_gate_test.go) and the KVM gate (kvm_gate_check_test.go). They type-check the package from
// its source against the export data of its dependencies and walk the typed syntax.

// redirImportPath is the redirection transport; neither gate allows the package to use it
// directly.
const redirImportPath = "github.com/Srv-02/openlamt/internal/redir"

// holdsType reports whether t contains a type that is reports true for anywhere: through
// pointers, elements, keys, fields, parameters and results, interface methods and type sets,
// type arguments and the underlying types of named types.
func holdsType(t types.Type, is func(types.Type) bool, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	if is(t) {
		return true
	}
	holds := func(x types.Type) bool { return holdsType(x, is, seen) }
	switch t := t.(type) {
	case *types.Pointer:
		return holds(t.Elem())
	case *types.Slice:
		return holds(t.Elem())
	case *types.Array:
		return holds(t.Elem())
	case *types.Chan:
		return holds(t.Elem())
	case *types.Map:
		return holds(t.Key()) || holds(t.Elem())
	case *types.Struct:
		for f := range t.Fields() {
			if holds(f.Type()) {
				return true
			}
		}
	case *types.Tuple:
		for v := range t.Variables() {
			if holds(v.Type()) {
				return true
			}
		}
	case *types.Signature:
		return holds(t.Params()) || holds(t.Results())
	case *types.Interface:
		for m := range t.Methods() {
			if holds(m.Type()) {
				return true
			}
		}
		for e := range t.EmbeddedTypes() {
			if holds(e) {
				return true
			}
		}
	case *types.Union:
		for i := range t.Len() {
			if holds(t.Term(i).Type()) {
				return true
			}
		}
	case *types.Named:
		for a := range t.TypeArgs().Types() {
			if holds(a) {
				return true
			}
		}
		return holds(t.Underlying())
	}
	return false
}

// inspectWithParents walks the whole of f; fn gets each node and the nodes above it.
func inspectWithParents(f *ast.File, fn func(n ast.Node, parents []ast.Node)) {
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		fn(n, stack)
		stack = append(stack, n)
		return true
	})
}

// parent is the i-th node above n (1: the direct parent), or nil.
func parent(parents []ast.Node, i int) ast.Node {
	if len(parents) < i {
		return nil
	}
	return parents[len(parents)-i]
}

// innermostFunc is the nearest *ast.FuncDecl or *ast.FuncLit above a node, or nil.
func innermostFunc(parents []ast.Node) ast.Node {
	for i := len(parents) - 1; i >= 0; i-- {
		switch parents[i].(type) {
		case *ast.FuncDecl, *ast.FuncLit:
			return parents[i]
		}
	}
	return nil
}

// enclosingDecl is the *ast.FuncDecl above a node, or nil.
func enclosingDecl(parents []ast.Node) *ast.FuncDecl {
	for _, p := range parents {
		if fd, ok := p.(*ast.FuncDecl); ok {
			return fd
		}
	}
	return nil
}

// isCallOf reports whether fun, the function of a call, is the method of name on a receiver of
// type *<recv> declared in pkg (by its selection, not by its name alone).
func isCallOf(info *types.Info, pkg *types.Package, fun ast.Expr, recv, name string) bool {
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	s := info.Selections[sel]
	if s == nil || s.Kind() != types.MethodVal || s.Obj().Name() != name {
		return false
	}
	r := s.Obj().(*types.Func).Signature().Recv()
	if r == nil {
		return false
	}
	p, ok := r.Type().(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := p.Elem().(*types.Named)
	return ok && n.Obj().Pkg() == pkg && n.Obj().Name() == recv
}

// convTargets are the types that e, a value, is assigned to by its place in the code: a
// parameter, a variable, a result, an element, a map key, a conversion. nil where it is not
// assigned.
func convTargets(info *types.Info, e ast.Expr, parents []ast.Node) []types.Type {
	typeOf := func(x ast.Expr) types.Type {
		if tv, ok := info.Types[x]; ok {
			return tv.Type
		}
		if id, ok := x.(*ast.Ident); ok && info.Defs[id] != nil {
			return info.Defs[id].Type()
		}
		return nil
	}
	// litType is the type of a composite literal; an elided &T{…} in a []*T{…} has type *T.
	litType := func(lit *ast.CompositeLit) types.Type {
		t := typeOf(lit)
		if t == nil {
			return types.Typ[types.Invalid]
		}
		if p, ok := t.Underlying().(*types.Pointer); ok {
			return p.Elem()
		}
		return t
	}
	_, multi := typeOf(e).(*types.Tuple)
	tupleTypes := func(t *types.Tuple) []types.Type {
		var out []types.Type
		for v := range t.Variables() {
			out = append(out, v.Type())
		}
		return out
	}
	switch p := parent(parents, 1).(type) {
	case *ast.CallExpr:
		i := slices.Index(p.Args, e)
		if i < 0 {
			return nil
		}
		tv := info.Types[p.Fun]
		if tv.IsType() {
			return []types.Type{tv.Type}
		}
		sig, ok := types.Unalias(tv.Type).Underlying().(*types.Signature)
		if !ok {
			return nil
		}
		if multi {
			return tupleTypes(sig.Params())
		}
		n := sig.Params().Len()
		switch {
		case sig.Variadic() && i >= n-1 && !p.Ellipsis.IsValid():
			return []types.Type{sig.Params().At(n - 1).Type().(*types.Slice).Elem()}
		case i < n:
			return []types.Type{sig.Params().At(i).Type()}
		}
	case *ast.AssignStmt:
		i := slices.Index(p.Rhs, e)
		if i < 0 {
			return nil
		}
		if multi {
			var out []types.Type
			for _, l := range p.Lhs {
				out = append(out, typeOf(l))
			}
			return out
		}
		if i < len(p.Lhs) {
			return []types.Type{typeOf(p.Lhs[i])}
		}
	case *ast.ValueSpec:
		if p.Type != nil && slices.Contains(p.Values, e) {
			return []types.Type{typeOf(p.Type)}
		}
	case *ast.ReturnStmt:
		var sig *types.Signature
		switch fn := innermostFunc(parents).(type) {
		case *ast.FuncDecl:
			sig, _ = info.Defs[fn.Name].Type().(*types.Signature)
		case *ast.FuncLit:
			sig, _ = typeOf(fn).(*types.Signature)
		}
		if sig == nil {
			return nil
		}
		if multi {
			return tupleTypes(sig.Results())
		}
		if i := slices.Index(p.Results, e); i >= 0 && i < sig.Results().Len() {
			return []types.Type{sig.Results().At(i).Type()}
		}
	case *ast.SendStmt:
		if p.Value == e {
			if ch, ok := typeOf(p.Chan).Underlying().(*types.Chan); ok {
				return []types.Type{ch.Elem()}
			}
		}
	case *ast.KeyValueExpr:
		lit, ok := parent(parents, 2).(*ast.CompositeLit)
		if !ok {
			return nil
		}
		if m, isMap := litType(lit).Underlying().(*types.Map); isMap && p.Key == e {
			return []types.Type{m.Key()}
		}
		if p.Value == e {
			switch u := litType(lit).Underlying().(type) {
			case *types.Struct:
				if k, ok := p.Key.(*ast.Ident); ok {
					for f := range u.Fields() {
						if f.Name() == k.Name {
							return []types.Type{f.Type()}
						}
					}
				}
			case *types.Map:
				return []types.Type{u.Elem()}
			case *types.Slice:
				return []types.Type{u.Elem()}
			case *types.Array:
				return []types.Type{u.Elem()}
			}
		}
	case *ast.IndexExpr: // m[e] with interface keys
		if t := typeOf(p.X); t != nil && p.Index == e {
			if m, ok := t.Underlying().(*types.Map); ok {
				return []types.Type{m.Key()}
			}
		}
	case *ast.CompositeLit:
		i := slices.Index(p.Elts, e)
		if i < 0 {
			return nil
		}
		switch u := litType(p).Underlying().(type) {
		case *types.Struct:
			if i < u.NumFields() {
				return []types.Type{u.Field(i).Type()}
			}
		case *types.Slice:
			return []types.Type{u.Elem()}
		case *types.Array:
			return []types.Type{u.Elem()}
		}
	}
	return nil
}

// gateList is what one go command call reports: the export data of the packages the package under
// test needs, and the files of that package for the current build context.
type gateList struct {
	exports map[string]string
	files   []string
}

var (
	gateListMu   sync.Mutex
	gateListDone *gateList
)

// gateGoList asks the go command for export data (the type check of the real package then reads
// compiled packages, not their source) and for the package's GoFiles, which honour build
// constraints. internal/redir is listed explicitly: snippet R1 of the SOL check imports it, even if
// the package ever stops depending on it. The call ends with the test deadline, so a hang fails with a message.
func gateGoList(t *testing.T) (*gateList, error) {
	gateListMu.Lock()
	defer gateListMu.Unlock()
	if gateListDone != nil {
		return gateListDone, nil
	}
	gocmd := "go"
	if root := os.Getenv("GOROOT"); root != "" {
		gocmd = filepath.Join(root, "bin", "go")
	}
	limit := 5 * time.Minute
	if d, ok := t.Deadline(); ok {
		limit = time.Until(d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, gocmd, "list", "-export", "-deps",
		"-f", "{{.ImportPath}}={{.Export}}{{if not .DepOnly}}\t{{join .GoFiles \",\"}}{{end}}", ".", redirImportPath)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("go list -export did not finish within %v: %w", limit, ctx.Err())
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("go list -export: %w: %s", err, ee.Stderr)
		}
		return nil, fmt.Errorf("go list -export: %w", err)
	}
	l := &gateList{exports: map[string]string{}}
	for line := range strings.Lines(string(out)) {
		line = strings.TrimRight(line, "\r\n")
		line, files, hasFiles := strings.Cut(line, "\t")
		if k, v, ok := strings.Cut(line, "="); ok && v != "" {
			l.exports[k] = v
		}
		// only the first listed package without DepOnly is the package under test
		if hasFiles && l.files == nil && strings.HasPrefix(line, "github.com/Srv-02/openlamt/internal/mcpserver=") {
			l.files = strings.Split(files, ",")
		}
	}
	gateListDone = l
	return l, nil
}

// gateImporter imports compiled packages; a package in fake takes the place of the one with its
// import path.
type gateImporter struct {
	gc   types.Importer
	fake map[string]*types.Package
}

func (i gateImporter) Import(path string) (*types.Package, error) {
	if p, ok := i.fake[path]; ok {
		return p, nil
	}
	return i.gc.Import(path)
}

func newGateImporter(t *testing.T, fset *token.FileSet) gateImporter {
	t.Helper()
	list, err := gateGoList(t)
	if err != nil {
		t.Fatal(err)
	}
	exports := list.exports
	return gateImporter{fake: map[string]*types.Package{}, gc: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		p, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(p)
	})}
}

// checkGatePackage type-checks files as package mcpserver.
func checkGatePackage(t *testing.T, fset *token.FileSet, files []*ast.File, imp types.Importer) (*types.Package, *types.Info) {
	t.Helper()
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
		Instances: map[*ast.Ident]types.Instance{}}
	pkg, err := (&types.Config{Importer: imp}).Check("github.com/Srv-02/openlamt/internal/mcpserver", fset, files, info)
	if err != nil {
		t.Fatalf("type check: %v", err)
	}
	return pkg, info
}
