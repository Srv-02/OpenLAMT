package mcpserver

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The source check of the KVM gate (kvm_gate.go): input and screen reads of a KVM client go only
// through kvmInput. Unlike the SOL client, the raw *kvm.Client goes around the package (the
// entry, the handoff, the recording's feed), so the check does not confine the client but its
// methods. It type-checks the package and judges methods by their selection, not by their name
// or the name of a variable: a method value, a method expression, a function literal in a
// package-level variable, a renamed import, an embedded client, an interface or a generic
// function that hides the client are caught alike (TestKVMGateCheckCatchesBypasses proves each
// pattern next to the real package). It does not look into other packages or package kvm; it
// keeps the client away from them instead (rules 2, 5 and 6). The trusted base is kvm_gate.go.

const (
	kvmGateFile     = "kvm_gate.go"
	kvmImportPath   = "github.com/Srv-02/openlamt/internal/kvm"
	kvmGateTypeName = "kvmInput"
)

// kvmOpenMethods are the methods of kvm.Client that code outside kvm_gate.go may call or take:
// they send nothing to the device and return no picture of the screen.
var kvmOpenMethods = map[string]bool{"Close": true, "Done": true, "Size": true, "Quality": true, "Frame": true, "WaitFrame": true}

// kvmFeedFuncs may take pictures of the screen with SnapshotInto, for the recording itself: the
// first frame of a recording (kvmRecordStart, startMandatory) and its feed.
var kvmFeedFuncs = map[string]bool{"kvmManager.feed": true, "server.kvmRecordStart": true, "server.startMandatory": true}

// isKVMClient reports whether t is kvm.Client or *kvm.Client.
func isKVMClient(t types.Type) bool {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == kvmImportPath && n.Obj().Name() == "Client"
}

// isKVMClientMethod reports whether o is a method of kvm.Client.
func isKVMClientMethod(o types.Object) bool {
	f, ok := o.(*types.Func)
	if !ok {
		return false
	}
	recv := f.Signature().Recv()
	return recv != nil && isKVMClient(recv.Type())
}

// exposesKVMClient reports whether a value of type t is a client or has methods of one (a
// struct that embeds it): converted to an interface, a type assertion would reach them all.
func exposesKVMClient(t types.Type) bool {
	if t == nil {
		return false
	}
	if isKVMClient(t) {
		return true
	}
	ms := types.NewMethodSet(t)
	for i := range ms.Len() {
		if isKVMClientMethod(ms.At(i).Obj()) {
			return true
		}
	}
	return false
}

// reachesKVMClient reports whether code of another package that gets a value of type t from pkg
// can reach a client through it: t is one, or holds one in an element, a key, a field that
// package can name (exported, or its own), or the result of a function. Not through interfaces:
// a client converted to one fails rule 4 already.
func reachesKVMClient(t types.Type, pkg *types.Package, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	if isKVMClient(t) {
		return true
	}
	reaches := func(x types.Type) bool { return reachesKVMClient(x, pkg, seen) }
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return reaches(u.Elem())
	case *types.Slice:
		return reaches(u.Elem())
	case *types.Array:
		return reaches(u.Elem())
	case *types.Chan:
		return reaches(u.Elem())
	case *types.Map:
		return reaches(u.Key()) || reaches(u.Elem())
	case *types.Struct:
		for f := range u.Fields() {
			if (f.Exported() || f.Pkg() != pkg) && reaches(f.Type()) {
				return true
			}
		}
	case *types.Tuple:
		for v := range u.Variables() {
			if reaches(v.Type()) {
				return true
			}
		}
	case *types.Signature:
		return reaches(u.Results())
	}
	return false
}

// funcKey names the function fd declares as "recv.name" (the receiver's base type) or "name".
func funcKey(fd *ast.FuncDecl) string {
	if fd == nil {
		return ""
	}
	if fd.Recv == nil || len(fd.Recv.List) != 1 {
		return fd.Name.Name
	}
	x := fd.Recv.List[0].Type
	if s, ok := x.(*ast.StarExpr); ok {
		x = s.X
	}
	switch r := x.(type) {
	case *ast.Ident:
		return r.Name + "." + fd.Name.Name
	case *ast.IndexExpr: // a generic receiver
		if id, ok := r.X.(*ast.Ident); ok {
			return id.Name + "." + fd.Name.Name
		}
	case *ast.IndexListExpr:
		if id, ok := r.X.(*ast.Ident); ok {
			return id.Name + "." + fd.Name.Name
		}
	}
	return "?." + fd.Name.Name
}

// kvmGateViolations returns every place in the type-checked package (files, pkg, info) where
// KVM input or a screen read could bypass kvmInput (kvm_gate.go). Outside kvm_gate.go:
//
//  1. a method of kvm.Client called or taken (a method value or expression; by its selection,
//     so also through an embedded client), but for those in kvmOpenMethods anywhere and
//     SnapshotInto in kvmFeedFuncs (and the function literals inside them);
//  2. a function or method of another package that a client can reach through its parameters
//     (by its instantiated signature; see reachesKVMClient), referenced at all: code there is
//     not checked;
//  3. the gate: the type kvmInput other than under a * (a literal, new, a value, a conversion),
//     a composite literal of kvmInput (also an elided &kvmInput{…}), a value of type kvmInput,
//     a conversion to kvmInput or a pointer to it, a field of kvmInput, a method declared on it;
//
// in every file:
//
//  4. a value that is a client or has its methods (a struct embedding one), converted to an
//     interface type, also to any or to one with only harmless methods: a type assertion gets
//     the client back (an assignment, an argument, a return, an element, a map key or an
//     explicit conversion);
//  5. a generic instance (of a function, method or type, also with inferred type arguments)
//     whose type arguments hold a client or a kvmInput: inside a generic body the client has
//     the type of a type parameter, which rule 1 does not see. For a generic of another package,
//     whose body cannot name this package's fields, only type arguments that are or expose a
//     client (rule 4) count, and those that hold a kvmInput other than behind a pointer (a
//     zero value of one);
//  6. an import of reflect or unsafe (ways around types), or of internal/redir or a package
//     below it (a second redirection transport next to the KVM client);
//
// and one violation each if kvm_gate.go or kvmInput is missing, kvmInput is no struct, has no
// field of type *kvm.Client, or embeds a field (its methods would bypass the gate's).
func kvmGateViolations(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	return kvmGateViolationsWith(fset, files, pkg, info, kvmOpenMethods, kvmFeedFuncs)
}

// kvmGateViolationsWith is kvmGateViolations with the allow lists open and feed.
func kvmGateViolationsWith(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info, open, feed map[string]bool) []string {
	var out []string
	add := func(pos token.Pos, rule, format string, args ...any) {
		out = append(out, fmt.Sprintf("%s: rule %s: %s", fset.Position(pos), rule, fmt.Sprintf(format, args...)))
	}

	// Rule 6.
	for _, f := range files {
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == "reflect" || p == "unsafe" || p == redirImportPath || strings.HasPrefix(p, redirImportPath+"/") {
				add(imp.Pos(), "6", "import of %s", p)
			}
		}
	}

	var gate *ast.File
	for _, f := range files {
		if filepath.Base(fset.Position(f.Package).Filename) == kvmGateFile {
			gate = f
		}
	}
	if gate == nil {
		return append(out, kvmGateFile+": the gate file is missing")
	}
	gateName := fset.Position(gate.Package).Filename
	inGate := func(pos token.Pos) bool { return fset.Position(pos).Filename == gateName }

	tn, _ := pkg.Scope().Lookup(kvmGateTypeName).(*types.TypeName)
	if tn == nil || !inGate(tn.Pos()) {
		return append(out, fmt.Sprintf("%s: struct %s is missing", kvmGateFile, kvmGateTypeName))
	}
	st, ok := tn.Type().Underlying().(*types.Struct)
	if !ok {
		return append(out, fmt.Sprintf("%s: %s is not a struct", kvmGateFile, kvmGateTypeName))
	}
	gateFields, hasClient := map[types.Object]bool{}, false
	for f := range st.Fields() {
		gateFields[f] = true
		if f.Embedded() {
			add(f.Pos(), "3", "%s embeds %s; its methods and fields would bypass the gate", kvmGateTypeName, f.Name())
		}
		if isKVMClient(f.Type()) {
			hasClient = true
		}
	}
	if !hasClient {
		add(tn.Pos(), "3", "%s has no field of type *kvm.Client", kvmGateTypeName)
	}
	isGate := func(t types.Type) bool { return t != nil && types.Identical(types.Unalias(t), tn.Type()) }
	isGateOrPtr := func(t types.Type) bool {
		if t == nil {
			return false
		}
		if p, ok := types.Unalias(t).Underlying().(*types.Pointer); ok {
			return isGate(p.Elem())
		}
		return isGate(t)
	}
	holds := func(t types.Type, is func(types.Type) bool) bool { return holdsType(t, is, map[types.Type]bool{}) }
	// holdsGateValue: t holds a kvmInput other than behind a pointer.
	var holdsGateValue func(t types.Type, seen map[types.Type]bool) bool
	holdsGateValue = func(t types.Type, seen map[types.Type]bool) bool {
		t = types.Unalias(t)
		if t == nil || seen[t] {
			return false
		}
		seen[t] = true
		if isGate(t) {
			return true
		}
		switch u := t.Underlying().(type) {
		case *types.Array:
			return holdsGateValue(u.Elem(), seen)
		case *types.Slice:
			return holdsGateValue(u.Elem(), seen)
		case *types.Map:
			return holdsGateValue(u.Key(), seen) || holdsGateValue(u.Elem(), seen)
		case *types.Chan:
			return holdsGateValue(u.Elem(), seen)
		case *types.Struct:
			for f := range u.Fields() {
				if holdsGateValue(f.Type(), seen) {
					return true
				}
			}
		}
		return false
	}

	// Rule 5.
	for id, inst := range info.Instances {
		obj := info.Uses[id]
		local := obj == nil || obj.Pkg() == pkg
		for a := range inst.TypeArgs.Types() {
			bad := exposesKVMClient(a) || holdsGateValue(a, map[types.Type]bool{})
			if local {
				bad = holds(a, isKVMClient) || holds(a, isGate)
			}
			if bad {
				add(id.Pos(), "5", "the generic instance %s has a KVM client or %s in its type argument %s", id.Name, kvmGateTypeName, a)
				break
			}
		}
	}

	for _, f := range files {
		gateFile := f == gate
		if !gateFile {
			for _, d := range f.Decls { // rule 3: methods of the gate elsewhere
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil {
					if fn, ok := info.Defs[fd.Name].(*types.Func); ok && isGateOrPtr(fn.Signature().Recv().Type()) {
						add(fd.Name.Pos(), "3", "a method of %s outside %s", kvmGateTypeName, kvmGateFile)
					}
				}
			}
		}
		inspectWithParents(f, func(n ast.Node, parents []ast.Node) {
			e, ok := n.(ast.Expr)
			if !ok {
				return
			}
			if id, ok := e.(*ast.Ident); ok {
				if s, ok := parent(parents, 1).(*ast.SelectorExpr); ok && s.Sel == id {
					return // judged with its selector
				}
			}
			var t types.Type
			var obj types.Object
			tv, typed := info.Types[e]
			if typed && tv.IsValue() {
				t = tv.Type
			}
			if id, ok := e.(*ast.Ident); ok {
				if o := info.Defs[id]; o != nil {
					obj = o
				} else if o := info.Uses[id]; o != nil {
					obj = o
				}
				if v, ok := obj.(*types.Var); ok {
					t = v.Type()
				}
			}
			var sel *types.Selection
			if s, ok := e.(*ast.SelectorExpr); ok {
				sel = info.Selections[s]
				if sel == nil { // a qualified identifier, pkg.Name
					obj = info.Uses[s.Sel]
				}
			}

			if !gateFile {
				// Rule 1.
				if s, ok := e.(*ast.SelectorExpr); ok && sel != nil && isKVMClientMethod(sel.Obj()) {
					name := s.Sel.Name
					if !open[name] && (name != "SnapshotInto" || !feed[funcKey(enclosingDecl(parents))]) {
						add(s.Sel.Pos(), "1", "the method %s of the KVM client outside %s", name, kvmGateFile)
					}
				}
				// Rule 2.
				fn, isFunc := obj.(*types.Func)
				if sel != nil {
					fn, isFunc = sel.Obj().(*types.Func)
				}
				if isFunc && fn.Pkg() != nil && fn.Pkg() != pkg && !isKVMClientMethod(fn) {
					sig, _ := types.Unalias(t).(*types.Signature)
					if sig == nil {
						sig = fn.Signature()
					}
					if reachesKVMClient(sig.Params(), pkg, map[types.Type]bool{}) {
						add(e.Pos(), "2", "%s of package %s takes a KVM client", fn.Name(), fn.Pkg().Path())
					}
				}
				// Rule 3.
				if obj == tn {
					if _, ok := parent(parents, 1).(*ast.StarExpr); !ok {
						add(e.Pos(), "3", "%s other than as *%s outside %s", kvmGateTypeName, kvmGateTypeName, kvmGateFile)
					}
				}
				if gateFields[obj] || (sel != nil && gateFields[sel.Obj()]) {
					add(e.Pos(), "3", "a field of %s outside %s", kvmGateTypeName, kvmGateFile)
				}
				if lit, ok := e.(*ast.CompositeLit); ok && isGateOrPtr(info.Types[lit].Type) {
					add(e.Pos(), "3", "a %s literal outside %s", kvmGateTypeName, kvmGateFile)
				} else if isGate(t) {
					add(e.Pos(), "3", "a value of type %s outside %s", kvmGateTypeName, kvmGateFile)
				}
				if call, ok := e.(*ast.CallExpr); ok && info.Types[call.Fun].IsType() && isGateOrPtr(info.Types[call.Fun].Type) {
					add(e.Pos(), "3", "a conversion to %s outside %s", info.Types[call.Fun].Type, kvmGateFile)
				}
			}

			// Rule 4.
			if t == nil || (sel != nil && sel.Kind() != types.FieldVal) {
				return
			}
			srcs := []types.Type{t}
			if tu, ok := t.(*types.Tuple); ok {
				srcs = srcs[:0]
				for v := range tu.Variables() {
					srcs = append(srcs, v.Type())
				}
			}
			targets := convTargets(info, e, parents)
			for i, src := range srcs {
				if i < len(targets) && targets[i] != nil && exposesKVMClient(src) && types.IsInterface(targets[i]) {
					add(e.Pos(), "4", "a value with the methods of the KVM client (%s) is converted to the interface %s", src, targets[i])
				}
			}
		})
	}
	return out
}

// parseKVMPackage parses the files of the package (not its tests) for the current build context.
func parseKVMPackage(t *testing.T, fset *token.FileSet) []*ast.File {
	t.Helper()
	list, err := gateGoList(t)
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

// TestKVMInputOnlyThroughTheGate: in the package code, input and screen reads of a KVM client go
// only through kvmInput (kvm_gate.go); the recording takes its own frames with SnapshotInto.
func TestKVMInputOnlyThroughTheGate(t *testing.T) {
	start := time.Now()
	fset := token.NewFileSet()
	files := parseKVMPackage(t, fset)
	pkg, info := checkGatePackage(t, fset, files, newGateImporter(t, fset))
	for _, v := range kvmGateViolations(fset, files, pkg, info) {
		t.Error(v)
	}
	t.Logf("checked %d files in %v", len(files), time.Since(start))
}

// kvmHelperSrc is a package of another module that takes a KVM client: the check does not look
// into it, so handing it the client is a bypass (rule 2).
const kvmHelperSrc = `package kvmhelper
import "github.com/Srv-02/openlamt/internal/kvm"
func Wake(c *kvm.Client) error { return c.WakeScreen() }
type Waker struct{}
func (Waker) Wake(c *kvm.Client) error { return c.WakeScreen() }`

// kvmGateChecker type-checks the real files of the package with changes and runs the check.
type kvmGateChecker struct {
	fset *token.FileSet
	real []*ast.File
	imp  gateImporter
	gate string // the source of the real kvm_gate.go, with "\n" line ends
}

func newKVMGateChecker(t *testing.T) *kvmGateChecker {
	t.Helper()
	c := &kvmGateChecker{fset: token.NewFileSet()}
	c.real = parseKVMPackage(t, c.fset)
	c.imp = newGateImporter(t, c.fset)
	hf, err := parser.ParseFile(c.fset, "kvmhelper/helper.go", kvmHelperSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if c.imp.fake["example.com/kvmhelper"], err = (&types.Config{Importer: c.imp}).Check("example.com/kvmhelper", c.fset, []*ast.File{hf}, nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(kvmGateFile)
	if err != nil {
		t.Fatal(err)
	}
	c.gate = strings.ReplaceAll(string(b), "\r\n", "\n") // a checkout with CRLF line ends
	return c
}

// check runs the check on srcs (file name → source); with real, next to the real files, of which
// those named in srcs are replaced (or left out, for an empty source).
func (c *kvmGateChecker) check(t *testing.T, real bool, srcs map[string]string) []string {
	t.Helper()
	var files []*ast.File
	if real {
		for _, f := range c.real {
			if _, ok := srcs[filepath.Base(c.fset.Position(f.Package).Filename)]; !ok {
				files = append(files, f)
			}
		}
	}
	names := make([]string, 0, len(srcs))
	for name := range srcs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if srcs[name] == "" {
			continue
		}
		f, err := parser.ParseFile(c.fset, name, srcs[name], 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		files = append(files, f)
	}
	pkg, info := checkGatePackage(t, c.fset, files, c.imp)
	return kvmGateViolations(c.fset, files, pkg, info)
}

// caught reports whether v has a violation of rule in file.
func caught(v []string, file, rule string) bool {
	return slices.ContainsFunc(v, func(s string) bool {
		pos, r, _ := strings.Cut(s, ": rule ")
		return strings.HasPrefix(filepath.Base(pos), file+":") && strings.HasPrefix(r, rule+": ")
	})
}

// TestKVMGateCheckCatchesBypasses: next to the real package, the source check passes code that
// uses the client and the gate only as allowed, and fails for each way around the gate, by the
// rule meant for it; it also fails for a gate that is missing or has the wrong shape.
func TestKVMGateCheckCatchesBypasses(t *testing.T) {
	c := newKVMGateChecker(t)

	// Must stay clean: the harmless methods of the client, also as method values; the gate as a
	// pointer, its methods and its constructor; a generic of another package without a client.
	const allowedSrc = `package mcpserver
import (
	"context"
	"slices"
	"github.com/Srv-02/openlamt/internal/favorites"
	"github.com/Srv-02/openlamt/internal/kvm"
	"github.com/Srv-02/openlamt/internal/typing"
)
func allowed1(ctx context.Context, e *kvmEntry, h *kvmHandoff) (int, string) {
	w, _ := e.client.Size()
	stop := e.client.Close
	defer stop()
	<-h.c.Done()
	_, _ = h.c.WaitFrame(ctx, h.c.Frame())
	var c *kvm.Client = e.client
	_ = c == h.c
	return w, c.Quality().String()
}
func allowed2(ctx context.Context, e *kvmEntry) error {
	in := e.input(ctx, favorites.Favorite{})
	_ = in.WakeScreen()
	send := in.KeyEvent
	_ = send(kvm.Key(0), true)
	_ = slices.Contains([]*kvmInput{in}, nil)
	return typing.Type(ctx, in, typing.Plan{}, 0, nil)
}`
	if v := c.check(t, true, nil); len(v) != 0 {
		t.Fatalf("the real package: %v", v)
	}
	if v := c.check(t, true, map[string]string{"allowed.go": allowedSrc}); len(v) != 0 {
		t.Fatalf("allowed uses: %v", v)
	}

	const kvmImp = `import "github.com/Srv-02/openlamt/internal/kvm"` + "\n"
	const typingImp = `import ("context"; "github.com/Srv-02/openlamt/internal/typing")` + "\n"
	type bypass struct{ rule, src string } // src: the file body after "package mcpserver"
	bypasses := map[string]bypass{
		"direct call":                    {"1", `func f(e *kvmEntry) { _ = e.client.WakeScreen() }`},
		"method value":                   {"1", `func f(e *kvmEntry) error { send := e.client.ReleaseAll; return send() }`},
		"method value with arguments":    {"1", kvmImp + `func f(e *kvmEntry) error { send := e.client.KeyEvent; return send(kvm.Key(0), true) }`},
		"method expression":              {"1", kvmImp + `var f = (*kvm.Client).CtrlAltDel`},
		"package-level func literal":     {"1", `var f = func(e *kvmEntry) { _ = e.client.ReleaseAll() }`},
		"func literal in a struct value": {"1", `var hooks = struct{ f func(*kvmEntry) error }{f: func(e *kvmEntry) error { return e.client.PointerEvent(1, 1, 0) }}`},
		"goroutine":                      {"1", `func f(h *kvmHandoff) { go func() { _ = h.c.WakeScreen() }() }`},
		"screen read":                    {"1", `func f(h *kvmHandoff) { _ = h.c.Snapshot() }`},
		"SnapshotInto outside the feed":  {"1", `func f(e *kvmEntry) { _ = e.client.SnapshotInto(nil) }`},
		"SnapshotInto in another feed":   {"1", `type other struct{}` + "\n" + `func (other) feed(e *kvmEntry) { _ = e.client.SnapshotInto(nil) }`},
		"full update":                    {"1", `func f(e *kvmEntry) { _ = e.client.RequestFullUpdate() }`},
		"renamed import":                 {"1", `import k "github.com/Srv-02/openlamt/internal/kvm"` + "\n" + `func f(c *k.Client) { _ = c.WakeScreen() }`},
		"type alias":                     {"1", kvmImp + `type raw = kvm.Client` + "\n" + `func f(c *raw) { _ = c.WakeScreen() }`},
		"defined type converted back":    {"1", kvmImp + `type raw kvm.Client` + "\n" + `func f(c *raw) { _ = (*kvm.Client)(c).WakeScreen() }`},
		"client dialed":                  {"1", kvmImp + `import "context"` + "\n" + `func f(ctx context.Context) { c, _ := kvm.Dial(ctx, kvm.Config{}); _ = c.WakeScreen() }`},
		"embedded client, promoted":      {"1", kvmImp + `type wrap struct{ *kvm.Client }` + "\n" + `func f(e *kvmEntry) error { return wrap{e.client}.CtrlAltDel() }`},
		"embedded client by value":       {"1", kvmImp + `type wrap struct{ kvm.Client }` + "\n" + `func f(w *wrap) error { return w.WakeScreen() }`},

		"another package takes the client":        {"2", `import "example.com/kvmhelper"` + "\n" + `func f(e *kvmEntry) error { return kvmhelper.Wake(e.client) }`},
		"another package's method value":          {"2", `import "example.com/kvmhelper"` + "\n" + `func f(e *kvmEntry) error { w := kvmhelper.Waker{}.Wake; return w(e.client) }`},
		"another package's function as a value":   {"2", `import "example.com/kvmhelper"` + "\n" + `var wake = kvmhelper.Wake`},
		"another package gets a slice of clients": {"2", kvmImp + `import "slices"` + "\n" + `func f(e *kvmEntry) { slices.Reverse([]*kvm.Client{e.client}) }`},

		"gate-free kvmInput literal":   {"3", `func f(e *kvmEntry) *kvmInput { return &kvmInput{c: e.client} }`},
		"empty kvmInput literal":       {"3", `func f() *kvmInput { return &kvmInput{} }`},
		"elided kvmInput literal":      {"3", `var f = []*kvmInput{{}}`},
		"new kvmInput":                 {"3", `func f() *kvmInput { return new(kvmInput) }`},
		"kvmInput variable":            {"3", `var k kvmInput`},
		"kvmInput copied":              {"3", `func f(k *kvmInput) *kvmInput { g := *k; return &g }`},
		"gate switched off":            {"3", `func f(k *kvmInput) { k.strict = false }`},
		"client of the gate taken":     {"3", `func f(k *kvmInput) any { return k.c }`},
		"client of the gate swapped":   {"3", `func f(k *kvmInput, e *kvmEntry) { k.c = e.client }`},
		"method of kvmInput elsewhere": {"3", `func (k *kvmInput) again() error { return k.pass(func() error { return nil }) }`},
		"converted to kvmInput":        {"3", ""}, // filled in below from the real kvmInput

		"typing.Type on the client":     {"4", typingImp + `func f(ctx context.Context, e *kvmEntry) error { return typing.Type(ctx, e.client, typing.Plan{}, 0, nil) }`},
		"into any":                      {"4", `func f(e *kvmEntry) any { return e.client }`},
		"into an interface of Close":    {"4", `import "io"` + "\n" + `func f(e *kvmEntry) io.Closer { return e.client }`},
		"type assertion after any":      {"4", `var kept any` + "\n" + `func f(e *kvmEntry) error { kept = e.client; return kept.(interface{ WakeScreen() error }).WakeScreen() }`},
		"explicit conversion":           {"4", `func f(e *kvmEntry) { _ = any(e.client) }`},
		"map key":                       {"4", `var seen = map[any]bool{}` + "\n" + `func f(e *kvmEntry) { seen[e.client] = true }`},
		"map literal key":               {"4", `func f(e *kvmEntry) map[any]bool { return map[any]bool{e.client: true} }`},
		"slice element":                 {"4", `func f(e *kvmEntry) []any { return []any{e.client} }`},
		"channel send":                  {"4", `var ch = make(chan any, 1)` + "\n" + `func f(e *kvmEntry) { ch <- e.client }`},
		"variadic argument":             {"4", `import "fmt"` + "\n" + `func f(e *kvmEntry) { fmt.Println(e.client) }`},
		"embedded client, interface":    {"4", kvmImp + typingImp + `type wrap struct{ *kvm.Client }` + "\n" + `func f(ctx context.Context, e *kvmEntry) error { return typing.Type(ctx, wrap{e.client}, typing.Plan{}, 0, nil) }`},
		"multiple values into any":      {"4", kvmImp + `func two(e *kvmEntry) (*kvm.Client, error) { return e.client, nil }` + "\n" + `func f(e *kvmEntry) (any, error) { return two(e) }`},
		"generic identity":              {"5", `func id[T any](x T) T { return x }` + "\n" + `func f(e *kvmEntry) { _ = id(e.client) }`},
		"generic constraint":            {"5", `func wake[C interface{ WakeScreen() error }](c C) error { return c.WakeScreen() }` + "\n" + `func f(e *kvmEntry) error { return wake(e.client) }`},
		"generic over the entries":      {"5", `func each[T any](m map[string]T, f func(T)) { for _, v := range m { f(v) } }` + "\n" + `func f(m *kvmManager) { each(m.entries, func(*kvmEntry) {}) }`},
		"generic of another package":    {"5", kvmImp + `import "slices"` + "\n" + `func f(e *kvmEntry) bool { return slices.Contains([]*kvm.Client{e.client}, nil) }`},
		"generic zero kvmInput":         {"5", `func zero[T any]() *T { return new(T) }` + "\n" + `var k = zero[kvmInput]()`},
		"generic zero, another package": {"5", `import "sync"` + "\n" + `var k = sync.OnceValue(func() (g struct{ kvmInput }) { return })`},
		"reflect":                       {"6", `import "reflect"` + "\n" + `func f(e *kvmEntry) { reflect.ValueOf(e).Elem().FieldByName("client").MethodByName("Wake" + "Screen").Call(nil) }`},
		"unsafe":                        {"6", `import "unsafe"` + "\n" + `var p unsafe.Pointer`},
		"redir":                         {"6", `import "github.com/Srv-02/openlamt/internal/redir"` + "\n" + `var c redir.Config`},
	}
	// A struct like kvmInput, field by field, converted to one (rule 3 by the conversion alone).
	{
		pkg, _ := checkGatePackage(t, c.fset, c.real, c.imp)
		imports := map[string]string{}
		st := types.TypeString(pkg.Scope().Lookup(kvmGateTypeName).Type().Underlying(), func(p *types.Package) string {
			if p == pkg {
				return ""
			}
			imports[p.Path()] = p.Name()
			return p.Name()
		})
		var src strings.Builder
		for path := range imports {
			fmt.Fprintf(&src, "import %q\n", path)
		}
		fmt.Fprintf(&src, "type fake %s\nfunc f(e *kvmEntry) *kvmInput { return (*kvmInput)(&fake{c: e.client}) }", st)
		bypasses["converted to kvmInput"] = bypass{"3", src.String()}
	}
	for name, b := range bypasses {
		v := c.check(t, true, map[string]string{"bypass.go": "package mcpserver\n" + b.src})
		if !caught(v, "bypass.go", b.rule) {
			t.Errorf("%s: not caught by rule %s (%v)", name, b.rule, v)
		}
	}

	// Changes of the real gate: imports added to its import block, code appended, edits made.
	type gateCase struct {
		rule, imports, code string
		edits               [][2]string
	}
	gateChanges := map[string]gateCase{
		"embedded client in the gate": {rule: "3", edits: [][2]string{{"\tonSent  func(k *kvmInput)\n}", "\tonSent  func(k *kvmInput)\n\t*kvm.Client\n}"}}},
		"client into an interface":    {rule: "4", code: "func (k *kvmInput) raw() any { return k.c }"},
		"generic in the gate":         {rule: "5", code: "func gateID[T any](x T) T { return x }\nvar _ = gateID[*kvm.Client]"},
		"unsafe in the gate":          {rule: "6", imports: `"unsafe"`, code: "var _ unsafe.Pointer"},
	}
	for name, g := range gateChanges {
		src := c.gate
		if g.imports != "" {
			src = strings.Replace(src, "import (\n", "import (\n\t"+g.imports+"\n", 1)
		}
		for _, e := range g.edits {
			if !strings.Contains(src, e[0]) {
				t.Fatalf("%s: edit %q does not apply", name, e[0])
			}
			src = strings.Replace(src, e[0], e[1], 1)
		}
		v := c.check(t, true, map[string]string{kvmGateFile: src + "\n" + g.code + "\n"})
		if !caught(v, kvmGateFile, g.rule) {
			t.Errorf("%s: not caught by rule %s (%v)", name, g.rule, v)
		}
	}

	// A gate that is missing or has the wrong shape.
	missing := func(v []string, want string) bool {
		return slices.ContainsFunc(v, func(s string) bool { return strings.Contains(s, want) })
	}
	if v := c.check(t, true, map[string]string{kvmGateFile: "", "gate.go": c.gate}); !missing(v, "the gate file is missing") {
		t.Errorf("gate in another file: %v", v)
	}
	shapes := map[string]struct{ src, want string }{
		"no gate type":    {"package mcpserver", "struct kvmInput is missing"},
		"gate no struct":  {"package mcpserver\ntype kvmInput int", "kvmInput is not a struct"},
		"no client field": {"package mcpserver\ntype kvmInput struct{ c any }", "has no field of type *kvm.Client"},
	}
	for name, s := range shapes {
		if v := c.check(t, false, map[string]string{kvmGateFile: s.src}); !missing(v, s.want) {
			t.Errorf("%s: %v", name, v)
		}
	}
}

// TestKVMGateAllowListIsNeeded: the real package needs each entry of the allow lists; one that
// it no longer needs is removed, so the lists stay as short as the code allows.
func TestKVMGateAllowListIsNeeded(t *testing.T) {
	fset := token.NewFileSet()
	files := parseKVMPackage(t, fset)
	pkg, info := checkGatePackage(t, fset, files, newGateImporter(t, fset))
	without := func(m map[string]bool, k string) map[string]bool {
		out := maps.Clone(m)
		delete(out, k)
		return out
	}
	for m := range kvmOpenMethods {
		if v := kvmGateViolationsWith(fset, files, pkg, info, without(kvmOpenMethods, m), kvmFeedFuncs); len(v) == 0 {
			t.Errorf("the package does not use %s of the KVM client outside %s: remove it from kvmOpenMethods", m, kvmGateFile)
		}
	}
	for f := range kvmFeedFuncs {
		if v := kvmGateViolationsWith(fset, files, pkg, info, kvmOpenMethods, without(kvmFeedFuncs, f)); len(v) == 0 {
			t.Errorf("%s does not call SnapshotInto: remove it from kvmFeedFuncs", f)
		}
	}
}
