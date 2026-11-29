package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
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

// rangePairs are the conversions of "for k, v = range x", an assignment (not :=): for the key
// and the value, the type x yields there and the type of the variable it is assigned to. A range
// over a slice, array, string, map, channel, integer or iterator function.
func rangePairs(info *types.Info, rs *ast.RangeStmt) [][2]types.Type {
	tv, ok := info.Types[rs.X]
	if rs.Tok != token.ASSIGN || !ok || tv.Type == nil {
		return nil
	}
	var k, v types.Type
	u := tv.Type.Underlying()
	if p, ok := u.(*types.Pointer); ok { // a pointer to an array
		u = p.Elem().Underlying()
	}
	switch u := u.(type) {
	case *types.Basic:
		k = tv.Type
		if u.Info()&types.IsString != 0 {
			k, v = types.Typ[types.Int], types.Typ[types.Rune]
		}
	case *types.Slice:
		k, v = types.Typ[types.Int], u.Elem()
	case *types.Array:
		k, v = types.Typ[types.Int], u.Elem()
	case *types.Map:
		k, v = u.Key(), u.Elem()
	case *types.Chan:
		k = u.Elem()
	case *types.Signature: // func(yield func(K, V) bool)
		if u.Params().Len() == 1 {
			if y, ok := u.Params().At(0).Type().Underlying().(*types.Signature); ok {
				if y.Params().Len() > 0 {
					k = y.Params().At(0).Type()
				}
				if y.Params().Len() > 1 {
					v = y.Params().At(1).Type()
				}
			}
		}
	}
	var out [][2]types.Type
	for _, p := range []struct {
		src types.Type
		lhs ast.Expr
	}{{k, rs.Key}, {v, rs.Value}} {
		if p.src == nil || p.lhs == nil {
			continue
		}
		if lt, ok := info.Types[p.lhs]; ok && lt.Type != nil {
			out = append(out, [2]types.Type{p.src, lt.Type})
		}
	}
	return out
}

// gateList is what one go command call reports: the export data of the packages the package under
// test needs, and the files of that package for one build context.
type gateList struct {
	exports map[string]string
	files   []string
}

// gateBuildEnvs are the build contexts the source checks of the gates check the package in, as
// environment settings for the go command ("": as the tests run). Build constraints pick other
// files in each.
var gateBuildEnvs = []string{"", "CGO_ENABLED=0"}

const mcpserverPath = "github.com/Srv-02/openlamt/internal/mcpserver"

var (
	gateListMu   sync.Mutex
	gateListDone = map[string]*gateList{}
)

// gateGoList asks the go command, with the setting env (see gateBuildEnvs), for export data (the
// type check of the real package then reads compiled packages, not their source) and for the
// package's GoFiles, which honour build constraints. internal/redir is listed explicitly: snippet
// R1 of the SOL check imports it, even if the package ever stops depending on it.
func gateGoList(t *testing.T, env string) (*gateList, error) {
	gateListMu.Lock()
	defer gateListMu.Unlock()
	if l := gateListDone[env]; l != nil {
		return l, nil
	}
	l, err := goListExport(t, ".", env, mcpserverPath, ".", redirImportPath)
	if err == nil {
		gateListDone[env] = l
	}
	return l, err
}

// goListExport runs "go list -export -deps" on patterns in dir with the setting env and returns
// the export data of all listed packages and the GoFiles of pkgPath. The call ends with the test
// deadline, so a hang fails with a message.
func goListExport(t *testing.T, dir, env, pkgPath string, patterns ...string) (*gateList, error) {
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
	args := append([]string{"list", "-export", "-deps",
		"-f", "{{.ImportPath}}={{.Export}}{{if not .DepOnly}}\t{{join .GoFiles \",\"}}{{end}}"}, patterns...)
	cmd := exec.CommandContext(ctx, gocmd, args...)
	cmd.Dir = dir
	if env != "" {
		cmd.Env = append(os.Environ(), env)
	}
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("go list -export (%s) did not finish within %v: %w", env, limit, ctx.Err())
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("go list -export (%s): %w: %s", env, err, ee.Stderr)
		}
		return nil, fmt.Errorf("go list -export (%s): %w", env, err)
	}
	l := &gateList{exports: map[string]string{}}
	for line := range strings.Lines(string(out)) {
		line = strings.TrimRight(line, "\r\n")
		line, files, hasFiles := strings.Cut(line, "\t")
		if k, v, ok := strings.Cut(line, "="); ok && v != "" {
			l.exports[k] = v
		}
		// only the first listed package without DepOnly is the package under test
		if hasFiles && l.files == nil && strings.HasPrefix(line, pkgPath+"=") {
			l.files = strings.Split(files, ",")
		}
	}
	return l, nil
}

// TestGateChecksSeeEveryBuild: the source checks of the gates see a file that only a build
// without cgo compiles; the release builds openlamt-mcp with CGO_ENABLED=0.
func TestGateChecksSeeEveryBuild(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{"go.mod": "module example.com/m\n\ngo 1.21\n", "m.go": "package m\n",
		"m_cgo.go": "//go:build cgo\n\npackage m\n", "m_nocgo.go": "//go:build !cgo\n\npackage m\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for _, env := range gateBuildEnvs {
		l, err := goListExport(t, dir, env, "example.com/m", ".")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range l.files {
			seen[f] = true
		}
	}
	if !seen["m.go"] || !seen["m_nocgo.go"] {
		t.Fatalf("the checks see %v under %q: not the files of a build without cgo", seen, gateBuildEnvs)
	}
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

// newGateImporter imports from the export data of the build context env (see gateBuildEnvs).
func newGateImporter(t *testing.T, fset *token.FileSet, env string) gateImporter {
	t.Helper()
	list, err := gateGoList(t, env)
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

// parseGatePackage parses the files of the package (not its tests) for the build context env.
func parseGatePackage(t *testing.T, fset *token.FileSet, env string) []*ast.File {
	t.Helper()
	list, err := gateGoList(t, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.files) == 0 {
		t.Fatal("go list reports no files for the package")
	}
	var files []*ast.File
	for _, name := range list.files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return files
}

// forEachBuild type-checks the package in each build context of gateBuildEnvs and runs check
// on it, in a subtest per context.
func forEachBuild(t *testing.T, check func(t *testing.T, fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info)) {
	for _, env := range gateBuildEnvs {
		name := env
		if name == "" {
			name = "default"
		}
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			fset := token.NewFileSet()
			files := parseGatePackage(t, fset, env)
			pkg, info := checkGatePackage(t, fset, files, newGateImporter(t, fset, env))
			check(t, fset, files, pkg, info)
			t.Logf("checked %d files in %v", len(files), time.Since(start))
		})
	}
}

// checkGatePackage type-checks files as package mcpserver.
func checkGatePackage(t *testing.T, fset *token.FileSet, files []*ast.File, imp types.Importer) (*types.Package, *types.Info) {
	t.Helper()
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
		Instances: map[*ast.Ident]types.Instance{}}
	pkg, err := (&types.Config{Importer: imp}).Check(mcpserverPath, fset, files, info)
	if err != nil {
		t.Fatalf("type check: %v", err)
	}
	return pkg, info
}
