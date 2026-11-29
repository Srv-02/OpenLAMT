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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The source check of the serial console gate (sol_gate.go): only solConn.send writes to the
// device. It type-checks the package and follows, in this package's code, every expression and
// variable that is or yields a *sol.Client, every conversion of one to an interface, every
// method of sol.Client, and every generic instance with the client in its type arguments. So it
// does not depend on names: a method value, a function literal in a package-level variable, a
// renamed import, an interface or a generic function that hides the client, or a helper that
// returns it are caught alike (TestSOLGateCheckCatchesBypasses proves each pattern on small
// packages). It does not look into other packages or package sol. The trusted base stays
// sol_gate.go at the places the check allows, and solTranscript.input, which receives send's
// write function.

const (
	solGateFile     = "sol_gate.go"
	solImportPath   = "github.com/Srv-02/openlamt/internal/sol"
	solRedirPath    = "github.com/Srv-02/openlamt/internal/redir"
	solGateTypeName = "solConn"
)

// solGateMethods are the methods of solConn that may call a method of the raw client, and the
// one each calls: send writes (exactly once), the others only read or close.
var solGateMethods = map[string]string{"send": "Write", "Read": "Read", "Done": "Done", "Err": "Err", "Close": "Close"}

// isSOLClient reports whether t is sol.Client or *sol.Client.
func isSOLClient(t types.Type) bool {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == solImportPath && n.Obj().Name() == "Client"
}

// carriesSOLClient reports whether a value of type t is a raw client or yields one: the client
// itself, a tuple with one (a call of OpenSOL or Dial), or a function that returns one (a
// method value of OpenSOL).
func carriesSOLClient(t types.Type) bool {
	switch t := types.Unalias(t).(type) {
	case nil:
		return false
	case *types.Tuple:
		for v := range t.Variables() {
			if isSOLClient(v.Type()) {
				return true
			}
		}
		return false
	case *types.Signature:
		return carriesSOLClient(t.Results())
	}
	return isSOLClient(t)
}

// holdsSOLClient reports whether t contains sol.Client anywhere: through pointers, elements,
// keys, fields, parameters and results, interface methods and type sets, type arguments and the
// underlying types of named types.
func holdsSOLClient(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	if isSOLClient(t) {
		return true
	}
	holds := func(x types.Type) bool { return holdsSOLClient(x, seen) }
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

// isSOLClientMethod reports whether f is a method of sol.Client.
func isSOLClientMethod(o types.Object) bool {
	f, ok := o.(*types.Func)
	if !ok {
		return false
	}
	recv := f.Signature().Recv()
	return recv != nil && isSOLClient(recv.Type())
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

// gateMethod is the name of the method of *solConn that fd declares, or "".
func gateMethod(fd *ast.FuncDecl) string {
	if fd == nil || fd.Recv == nil || len(fd.Recv.List) != 1 {
		return ""
	}
	star, ok := fd.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return ""
	}
	if id, ok := star.X.(*ast.Ident); !ok || id.Name != solGateTypeName {
		return ""
	}
	return fd.Name.Name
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
// parameter, a variable, a result, an element, a conversion. nil where it is not assigned.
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
		if lit, ok := parent(parents, 2).(*ast.CompositeLit); ok && p.Value == e {
			switch u := typeOf(lit).Underlying().(type) {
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
	case *ast.CompositeLit:
		i := slices.Index(p.Elts, e)
		if i < 0 {
			return nil
		}
		switch u := typeOf(p).Underlying().(type) {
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

// solGateViolations returns every place in the type-checked package (files, pkg, info) where
// the raw SOL client could be reached other than through solConn.send in sol_gate.go:
//
//  1. a value that is or yields a *sol.Client (the client, a tuple with one, a function that
//     returns one; also an identifier of such a variable, field or parameter) anywhere but at
//     these places in sol_gate.go: the raw field of solConn and its selection as the receiver
//     of the method that solGateMethods allows in that method of *solConn; the first parameter
//     of newSOLConn, used only as the value of the raw field in a solConn literal or to Close;
//     in openSOL, the call of .OpenSOL as the only value of "c, err :=" (and its function), and
//     that c used only as the first argument of newSOLConn or to Close;
//  2. a conversion of such a value to an interface type (an assignment, an argument, a return,
//     an element or an explicit conversion);
//  3. a method of sol.Client called or taken as a value anywhere but under rule 1 (by its
//     selection: an embedded client, a parenthesized or renamed call alike);
//  4. the Write of rule 1 other than exactly once, in send directly or in the function literal
//     of "name := func…", a statement of send's body; and that name other than called, or as
//     an argument of the method input of *solTranscript (by its selection), in both cases not
//     inside a nested function literal: the write is never returned, stored or wrapped;
//  5. outside sol_gate.go: a field of solConn, the type solConn other than under a * (a
//     literal, new, a value, a conversion) and a value of type solConn; and an embedded field
//     in solConn;
//  6. an import of reflect or unsafe (ways around types), or of internal/redir or a package
//     below it (a second redirection transport that could carry SOL bytes next to the gate), in
//     any file;
//  7. a generic instance (of a function, method or type) with sol.Client anywhere in its type
//     arguments, also inferred ones, in any file: inside a generic body the client has the type
//     of a type parameter, which rules 1 to 3 do not see. The search goes through named types,
//     so it also fails closed for a generic helper over the entries or gates of the SOL manager
//     (maps.Values(m.entries), slices.Collect of *solConn): such code must not use generics;
//  8. an interface (also a constraint) with a method OpenSOL that returns a type parameter;
//
// and one violation each if sol_gate.go, solConn, its raw field or send is missing.
func solGateViolations(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	var out []string
	add := func(pos token.Pos, rule, format string, args ...any) {
		out = append(out, fmt.Sprintf("%s: rule %s: %s", fset.Position(pos), rule, fmt.Sprintf(format, args...)))
	}
	for _, f := range files {
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == "reflect" || p == "unsafe" || p == solRedirPath || strings.HasPrefix(p, solRedirPath+"/") {
				add(imp.Pos(), "6", "import of %s", p)
			}
		}
	}

	for id, inst := range info.Instances {
		for a := range inst.TypeArgs.Types() {
			if holdsSOLClient(a, map[types.Type]bool{}) {
				add(id.Pos(), "7", "the generic instance %s has the raw client in its type argument %s", id.Name, a)
				break
			}
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			it, ok := n.(*ast.InterfaceType)
			if !ok {
				return true
			}
			iface, ok := info.Types[it].Type.(*types.Interface)
			if !ok {
				return true
			}
			for m := range iface.ExplicitMethods() {
				if m.Name() != "OpenSOL" {
					continue
				}
				for r := range m.Signature().Results().Variables() {
					if _, ok := types.Unalias(r.Type()).(*types.TypeParam); ok {
						add(m.Pos(), "8", "an interface with OpenSOL returning the type parameter %s", r.Type())
					}
				}
			}
			return true
		})
	}

	var gate *ast.File
	for _, f := range files {
		if filepath.Base(fset.Position(f.Package).Filename) == solGateFile {
			gate = f
		}
	}
	if gate == nil {
		return append(out, solGateFile+": the gate file is missing")
	}
	inGate := func(pos token.Pos) bool { return fset.Position(pos).Filename == fset.Position(gate.Package).Filename }

	tn, _ := pkg.Scope().Lookup(solGateTypeName).(*types.TypeName)
	if tn == nil || !inGate(tn.Pos()) {
		return append(out, fmt.Sprintf("%s: struct %s is missing", solGateFile, solGateTypeName))
	}
	st, ok := tn.Type().Underlying().(*types.Struct)
	if !ok {
		return append(out, fmt.Sprintf("%s: %s is not a struct", solGateFile, solGateTypeName))
	}
	gateFields, rawFields := map[types.Object]bool{}, map[types.Object]bool{}
	for f := range st.Fields() {
		gateFields[f] = true
		if f.Embedded() {
			add(f.Pos(), "5", "%s embeds %s; its methods and fields would be reachable outside the gate", solGateTypeName, f.Name())
		}
		if isSOLClient(f.Type()) {
			rawFields[f] = true
		}
	}
	if len(rawFields) == 0 {
		add(tn.Pos(), "1", "%s has no field of type *sol.Client", solGateTypeName)
	}
	newConn, _ := pkg.Scope().Lookup("newSOLConn").(*types.Func)
	var newConnParam types.Object
	if newConn != nil && inGate(newConn.Pos()) && newConn.Signature().Params().Len() > 0 {
		newConnParam = newConn.Signature().Params().At(0)
	}
	isNewConn := func(fun ast.Expr) bool {
		id, ok := fun.(*ast.Ident)
		return ok && newConn != nil && info.Uses[id] == newConn
	}
	isClose := func(e ast.Expr, parents []ast.Node) bool { // e is the receiver of a call of Close
		sel, ok := parent(parents, 1).(*ast.SelectorExpr)
		call, isCall := parent(parents, 2).(*ast.CallExpr)
		return ok && sel.X == e && sel.Sel.Name == "Close" && isCall && call.Fun == sel && isSOLClientMethod(info.Uses[sel.Sel])
	}

	// Pass 1 over the gate: send, its write, and the local of openSOL that holds the client.
	var send *ast.FuncDecl
	for _, d := range gate.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil && gateMethod(fd) == "send" {
			send = fd
		}
	}
	if send == nil {
		add(gate.Package, "4", "func (*%s) send is missing", solGateTypeName)
	}
	allowed := map[ast.Node]bool{} // nodes rule 1 lets pass
	var openLocal types.Object
	writes := 0
	var writeObj types.Object
	inspectWithParents(gate, func(n ast.Node, parents []ast.Node) {
		switch n := n.(type) {
		case *ast.AssignStmt: // c, err := sess.OpenSOL(…) in openSOL
			fd := enclosingDecl(parents)
			if fd == nil || fd.Recv == nil || fd.Name.Name != "openSOL" || n.Tok != token.DEFINE || len(n.Rhs) != 1 || len(n.Lhs) != 2 {
				return
			}
			call, ok := n.Rhs[0].(*ast.CallExpr)
			if !ok {
				return
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			id, isID := n.Lhs[0].(*ast.Ident)
			if !ok || sel.Sel.Name != "OpenSOL" || !isID || info.Defs[id] == nil || openLocal != nil {
				return
			}
			openLocal = info.Defs[id]
			allowed[call], allowed[sel], allowed[id] = true, true, true
		case *ast.SelectorExpr: // c.solRaw.M(…) in the method of solConn that may call M
			s := info.Selections[n]
			if s == nil || s.Kind() != types.FieldVal || !rawFields[s.Obj()] {
				return
			}
			m, ok := parent(parents, 1).(*ast.SelectorExpr)
			call, isCall := parent(parents, 2).(*ast.CallExpr)
			if !ok || m.X != n || !isCall || call.Fun != m || !isSOLClientMethod(info.Uses[m.Sel]) {
				return
			}
			fd := enclosingDecl(parents)
			if want, ok := solGateMethods[gateMethod(fd)]; !ok || want != m.Sel.Name {
				return
			}
			if m.Sel.Name == "Write" {
				var lits []int
				for i, p := range parents {
					if _, ok := p.(*ast.FuncLit); ok {
						lits = append(lits, i)
					}
				}
				switch {
				case len(lits) == 0:
				case len(lits) == 1 && lits[0] >= 2 && fd == send:
					i := lits[0]
					as, ok := parents[i-1].(*ast.AssignStmt)
					if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 1 || len(as.Rhs) != 1 || as.Rhs[0] != parents[i] || parents[i-2] != send.Body {
						return
					}
					id, ok := as.Lhs[0].(*ast.Ident)
					if !ok || info.Defs[id] == nil {
						return
					}
					writeObj = info.Defs[id]
				default:
					return
				}
				writes++
				if writes > 1 {
					add(m.Pos(), "4", "a second Write of the raw client")
					return
				}
			}
			allowed[n], allowed[m] = true, true
		}
	})
	if writes == 0 {
		add(gate.Package, "4", "no Write of the raw client in send: the gate does not send")
	}

	// Pass 2 over every file.
	for _, f := range files {
		gateFile := f == gate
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
			if typed && !tv.IsValue() {
				t = nil
			} else if typed {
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
				} else if !typed {
					t = nil
				}
			}

			// Rule 5: the gate type and its fields outside the gate file.
			if !gateFile {
				if obj == tn {
					if _, ok := parent(parents, 1).(*ast.StarExpr); !ok {
						add(e.Pos(), "5", "%s other than as *%s outside %s", solGateTypeName, solGateTypeName, solGateFile)
					}
				}
				if gateFields[obj] {
					add(e.Pos(), "5", "the field %s of %s outside %s", obj.Name(), solGateTypeName, solGateFile)
				}
				if s, ok := e.(*ast.SelectorExpr); ok && info.Selections[s] != nil && gateFields[info.Selections[s].Obj()] {
					add(e.Pos(), "5", "the field %s of %s outside %s", s.Sel.Name, solGateTypeName, solGateFile)
				}
				if t != nil && types.Identical(t, tn.Type()) {
					add(e.Pos(), "5", "a value of type %s outside %s", solGateTypeName, solGateFile)
				}
			}

			// Rule 3: methods of sol.Client.
			if s, ok := e.(*ast.SelectorExpr); ok {
				closeOfLocal := false // c.Close() on the parameter of newSOLConn or the local of openSOL
				if x, ok := s.X.(*ast.Ident); ok && gateFile && s.Sel.Name == "Close" {
					o := info.Uses[x]
					call, isCall := parent(parents, 1).(*ast.CallExpr)
					closeOfLocal = o != nil && (o == newConnParam || o == openLocal) && isCall && call.Fun == s
				}
				if sel := info.Selections[s]; sel != nil && isSOLClientMethod(sel.Obj()) && !allowed[s] && !closeOfLocal {
					add(e.Pos(), "3", "the method %s of the raw client is called or taken outside the gate's allowed calls", s.Sel.Name)
				}
			}

			// Rule 4: the write function of send.
			if id, ok := e.(*ast.Ident); ok && writeObj != nil && info.Uses[id] == writeObj {
				ok := false
				if call, isCall := parent(parents, 1).(*ast.CallExpr); isCall && innermostFunc(parents) == ast.Node(send) {
					ok = call.Fun == e || (slices.Contains(call.Args, e) && isCallOf(info, pkg, call.Fun, "solTranscript", "input"))
				}
				if !ok {
					add(e.Pos(), "4", "the write function %s of send is returned, stored, wrapped or handed to other code", id.Name)
				}
			}

			if !carriesSOLClient(t) {
				return
			}
			// Rule 2: into an interface.
			srcs := []types.Type{t}
			if tu, ok := t.(*types.Tuple); ok {
				srcs = srcs[:0]
				for v := range tu.Variables() {
					srcs = append(srcs, v.Type())
				}
			}
			targets := convTargets(info, e, parents)
			for i, src := range srcs {
				if i < len(targets) && targets[i] != nil && isSOLClient(src) && types.IsInterface(targets[i]) {
					add(e.Pos(), "2", "a raw client is converted to the interface %s", targets[i])
				}
			}
			// Rule 1: where a raw client may be.
			if gateFile {
				if allowed[e] {
					return
				}
				if id, ok := e.(*ast.Ident); ok {
					switch {
					case rawFields[obj] && info.Defs[id] == obj: // the field declaration
						return
					case rawFields[obj]: // the key in solConn{solRaw: c} of newSOLConn
						kv, isKV := parent(parents, 1).(*ast.KeyValueExpr)
						if fd := enclosingDecl(parents); isKV && kv.Key == e && fd != nil && info.Defs[fd.Name] == newConn {
							return
						}
					case obj != nil && obj == newConnParam && info.Defs[id] == obj:
						return
					case obj != nil && obj == newConnParam:
						kv, isKV := parent(parents, 1).(*ast.KeyValueExpr)
						if isKV && kv.Value == e {
							if k, ok := kv.Key.(*ast.Ident); ok && rawFields[info.Uses[k]] {
								if lit, ok := parent(parents, 2).(*ast.CompositeLit); ok && types.Identical(info.Types[lit].Type, tn.Type()) {
									return
								}
							}
						}
						if isClose(e, parents) {
							return
						}
					case obj != nil && obj == openLocal:
						if call, ok := parent(parents, 1).(*ast.CallExpr); ok && len(call.Args) > 0 && call.Args[0] == e && isNewConn(call.Fun) {
							return
						}
						if isClose(e, parents) {
							return
						}
					}
				}
			}
			add(e.Pos(), "1", "a raw client (%s) outside the gate's allowed places", t)
		})
	}
	return out
}

// solList is what one go command call reports: the export data of the packages the package under
// test needs, and the files of that package for the current build context.
type solList struct {
	exports map[string]string
	files   []string
}

var (
	solListMu   sync.Mutex
	solListDone *solList
)

// solGoList asks the go command for export data (the type check of the real package then reads
// compiled packages, not their source) and for the package's GoFiles, which honour build
// constraints. internal/redir is listed explicitly: snippet R1 imports it, even if the package
// ever stops depending on it. The call ends with the test deadline, so a hang fails with a message.
func solGoList(t *testing.T) (*solList, error) {
	solListMu.Lock()
	defer solListMu.Unlock()
	if solListDone != nil {
		return solListDone, nil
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
		"-f", "{{.ImportPath}}={{.Export}}{{if not .DepOnly}}\t{{join .GoFiles \",\"}}{{end}}", ".", solRedirPath)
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
	l := &solList{exports: map[string]string{}}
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
	solListDone = l
	return l, nil
}

// solImporter imports compiled packages; fake, if set, takes the place of package sol.
type solImporter struct {
	gc   types.Importer
	fake *types.Package
}

func (i solImporter) Import(path string) (*types.Package, error) {
	if path == solImportPath && i.fake != nil {
		return i.fake, nil
	}
	return i.gc.Import(path)
}

func newSOLImporter(t *testing.T, fset *token.FileSet) solImporter {
	t.Helper()
	list, err := solGoList(t)
	if err != nil {
		t.Fatal(err)
	}
	exports := list.exports
	return solImporter{gc: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		p, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(p)
	})}
}

// checkSOLPackage type-checks files as package mcpserver.
func checkSOLPackage(t *testing.T, fset *token.FileSet, files []*ast.File, imp types.Importer) (*types.Package, *types.Info) {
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

// TestSOLInputOnlyThroughTheGate: in the package code, a raw *sol.Client exists only in
// sol_gate.go, and only solConn.send writes to it.
func TestSOLInputOnlyThroughTheGate(t *testing.T) {
	start := time.Now()
	list, err := solGoList(t)
	if err != nil {
		t.Fatal(err)
	}
	names := list.files
	if len(names) == 0 {
		t.Fatal("go list reports no files for the package")
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	pkg, info := checkSOLPackage(t, fset, files, newSOLImporter(t, fset))
	for _, v := range solGateViolations(fset, files, pkg, info) {
		t.Error(v)
	}
	t.Logf("checked %d files in %v", len(files), time.Since(start))
}

// Package sol and the rest of mcpserver as the snippets of TestSOLGateCheckCatchesBypasses see
// them.
const (
	fakeSOLSrc = `package sol
import ("context"; "errors")
var (ErrClosed = errors.New("closed"); ErrClosedByDevice = errors.New("closed by device"); ErrStartFailed = errors.New("start failed"))
type Config struct{ Addr string }
type Client struct{ done chan struct{} }
func Dial(ctx context.Context, cfg Config) (*Client, error) { return &Client{}, nil }
func (c *Client) Write(p []byte) (int, error) { return len(p), nil }
func (c *Client) Read(p []byte) (int, error) { return 0, nil }
func (c *Client) Done() <-chan struct{} { return c.done }
func (c *Client) Err() error { return nil }
func (c *Client) Close() error { return nil }`

	supportSrc = `package mcpserver
import ("context"; "github.com/Srv-02/openlamt/internal/sol")
type solEntry struct{ client *solConn }
type session interface{ OpenSOL(ctx context.Context, code string) (*sol.Client, error) }
type fakeSession struct{}
func (*fakeSession) OpenSOL(ctx context.Context, code string) (*sol.Client, error) { return nil, nil }
type server struct{ leakW any }
type solTranscript struct{ onFail func() }
func (t *solTranscript) input(p []byte, write func([]byte) (int, error)) (int, error) { return write(p) }`
)

// solGateCheck type-checks srcs (file name → source) with supportSrc and the fake package sol,
// and runs solGateViolations.
func solGateCheck(t *testing.T, srcs map[string]string) []string {
	t.Helper()
	fset := token.NewFileSet()
	imp := newSOLImporter(t, fset)
	sf, err := parser.ParseFile(fset, "sol/sol.go", fakeSOLSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if imp.fake, err = (&types.Config{Importer: imp}).Check(solImportPath, fset, []*ast.File{sf}, nil); err != nil {
		t.Fatal(err)
	}
	srcs["support.go"] = supportSrc
	var files []*ast.File
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for k := range srcs {
			if !yield(k) {
				return
			}
		}
	}) {
		f, err := parser.ParseFile(fset, name, srcs[name], 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		files = append(files, f)
	}
	pkg, info := checkSOLPackage(t, fset, files, imp)
	return solGateViolations(fset, files, pkg, info)
}

// TestSOLGateCheckCatchesBypasses: the source check passes a minimal gate and one shaped like the
// real one, and fails for each way around them.
func TestSOLGateCheckCatchesBypasses(t *testing.T) {
	const minimalGate = `package mcpserver
import "github.com/Srv-02/openlamt/internal/sol"
type solConn struct { solRaw *sol.Client; solLog *solTranscript; solStrict bool }
func newSOLConn(c *sol.Client) *solConn { return &solConn{solRaw: c} }
func (c *solConn) send(p []byte) (int, error) { return c.solRaw.Write(p) }
func (c *solConn) Close() error { return c.solRaw.Close() }`

	// The shape of the real gate: a write function handed to the transcript's input only.
	const fullGate = `package mcpserver
import (
	"context"
	"github.com/Srv-02/openlamt/internal/sol"
)
type solConn struct { solRaw *sol.Client; solLog *solTranscript; solStrict bool }
func newSOLConn(c *sol.Client, t *solTranscript) *solConn {
	if t != nil {
		t.onFail = func() { _ = c.Close() }
	}
	return &solConn{solRaw: c, solLog: t}
}
func (s *server) openSOL(ctx context.Context, sess session) (*solConn, error) {
	c, err := sess.OpenSOL(ctx, "")
	if err != nil {
		return nil, err
	}
	return newSOLConn(c, nil), nil
}
func (c *solConn) send(p []byte) (int, error) {
	write := func(b []byte) (int, error) { return c.solRaw.Write(b) }
	if !c.solStrict {
		return write(p)
	}
	return c.solLog.input(p, write)
}
func (c *solConn) Done() <-chan struct{} { return c.solRaw.Done() }
func (c *solConn) Close() error { return c.solRaw.Close() }
`
	const solImport = `import "github.com/Srv-02/openlamt/internal/sol"` + "\n"
	bypasses := map[string]string{ // file body after "package mcpserver", next to fullGate
		"direct write":               `func f(e *solEntry, p []byte) { e.client.solRaw.Write(p) }`,
		"method value":               `func f(e *solEntry, p []byte) { w := e.client.solRaw.Write; w(p) }`,
		"package-level func literal": `var f = func(e *solEntry) { e.client.solRaw.Write(nil) }`,
		"gate literal":               `func f() *solConn { return &solConn{} }`,
		"unkeyed gate literal":       `var c = solConn{nil, nil, false}`,
		"new gate":                   `func f() *solConn { return new(solConn) }`,
		"gate copied":                `func f(e *solEntry) { g := *e.client; _ = g }`,
		"gate switched off":          `func f(e *solEntry) { e.client.solStrict = false }`,
		"type named":                 solImport + `func f(c *sol.Client, p []byte) { c.Write(p) }`,
		"client opened":              `import "context"` + "\n" + `func f(ctx context.Context, s session) { c, _ := s.OpenSOL(ctx, ""); c.Write(nil) }`,
		"dial":                       solImport + `var c, _ = sol.Dial(nil, sol.Config{})`,
		"renamed import":             `import s "github.com/Srv-02/openlamt/internal/sol"` + "\n" + `func f(c *s.Client, p []byte) { c.Write(p) }`,
		"dot import":                 `import . "github.com/Srv-02/openlamt/internal/sol"` + "\n" + `func f(c *Client, p []byte) { c.Write(p) }`,
		"reflect":                    `import "reflect"` + "\n" + `var f = func(s any) { reflect.ValueOf(s).MethodByName("Open" + "SOL").Call(nil) }`,
		"unsafe":                     `import "unsafe"` + "\n" + `var p unsafe.Pointer`,
		"N1 generic OpenSOL, explicit type arguments": solImport + `import "context"
type rawOpener[C any] interface{ OpenSOL(context.Context, string) (C, error) }
func rawSend[C interface{ Write([]byte) (int, error) }, S rawOpener[C]](ctx context.Context, s S, p []byte) {
	if c, err := s.OpenSOL(ctx, ""); err == nil { c.Write(p) }
}
func f(ctx context.Context, s *fakeSession) { rawSend[*sol.Client, *fakeSession](ctx, s, []byte("x\r")) }`,
		"N2 generic OpenSOL, inferred, no sol import": `import "context"
type rawOpener[C any] interface{ OpenSOL(context.Context, string) (C, error) }
func rawSend[C interface{ Write([]byte) (int, error) }](ctx context.Context, o rawOpener[C], p []byte) {
	if c, err := o.OpenSOL(ctx, ""); err == nil { c.Write(p) }
}
func f(ctx context.Context, s *fakeSession) { rawSend(ctx, s, []byte("x\r")) }`,
		"generic identity, no sol import": `import "context"
func id[T any](x T) T { return x }
func f(ctx context.Context, s *fakeSession) { c, _ := id(s).OpenSOL(ctx, ""); _ = id(c) }`,
		"R1 a second transport through redir": `import ("bufio"; "context"; "io"; "github.com/Srv-02/openlamt/internal/redir")
func f(ctx context.Context) {
	start := func(r *bufio.Reader, w io.Writer) error { return nil }
	rc, err := redir.Dial(ctx, redir.Config{Addr: "192.0.2.10:16994"}, redir.SOL, start)
	if err == nil { _, _ = rc.Write([]byte{0x28, 0, 0, 0, 'x', '\r'}) }
}`,
		"opened into an interface": `import ("context"; "io")` + "\n" + `func f(ctx context.Context, s session) io.Writer { w, _ := s.OpenSOL(ctx, ""); return w }`,
	}
	// Must stay clean next to either gate: the sentinel errors and the gate's methods are allowed.
	const allowedSrc = `package mcpserver
import ("errors"; "github.com/Srv-02/openlamt/internal/sol")
func f(err error) bool { return errors.Is(err, sol.ErrClosed) || errors.Is(err, sol.ErrClosedByDevice) || errors.Is(err, sol.ErrStartFailed) }
func g(e *solEntry) *solConn { return e.client }
func h(e *solEntry, p []byte) (int, error) { defer e.client.Close(); return e.client.send(p) }`

	// Changes of fullGate: imports added to its import block, code appended, edits made.
	type gateCase struct {
		imports, code string
		edits         [][2]string
	}
	const send = "\tif !c.solStrict {"
	gateChanges := map[string]gateCase{
		"raw client returned":   {code: `func (c *solConn) raw() *sol.Client { return c.solRaw }`},
		"raw client handed out": {code: `func (c *solConn) w() any { return c.solRaw }`},
		"method value in gate":  {code: `func (c *solConn) w() any { return c.solRaw.Write }`},
		"second write":          {code: `func (c *solConn) again(p []byte) { c.solRaw.Write(p) }`},
		"N3 generic newSOLConn": {code: "var keptAny any", edits: [][2]string{{"func newSOLConn(c *sol.Client, t *solTranscript) *solConn {",
			"func newSOLConn[C interface{ *sol.Client; Write([]byte) (int, error); Close() error }](c C, t *solTranscript) *solConn {\n\tkeptAny = c\n\tc.Write([]byte(\"x\"))"}}},
		"second write in send":           {edits: [][2]string{{send, "\t_, _ = c.solRaw.Write(nil)\n" + send}}},
		"read in the wrong place":        {code: `func (c *solConn) peek(p []byte) { c.solRaw.Read(p) }`},
		"client in another type":         {code: `type leak struct{ c *sol.Client }`},
		"client in a package var":        {code: `var last func() *sol.Client`},
		"raw parameter written":          {code: `func g(c *sol.Client, p []byte) { c.Write(p) }`},
		"raw parameter printed":          {imports: `"fmt"`, code: `func g(c *sol.Client) { fmt.Fprint(c, "x") }`},
		"opened client kept":             {code: `func g(ctx context.Context, s session) any { c, _ := s.OpenSOL(ctx, ""); return c }`},
		"A writer returned from OpenSOL": {imports: `"io"`, code: `func (s *server) rawWriter(ctx context.Context, sess session) (io.Writer, error) { return sess.OpenSOL(ctx, "") }`},
		"B OpenSOL into a field":         {edits: [][2]string{{`c, err := sess.OpenSOL(ctx, "")`, `c, err := sess.OpenSOL(ctx, "")` + "\n\ts.leakW, _ = sess.OpenSOL(ctx, \"\")"}}},
		"C OpenSOL as an argument": {imports: `"io"`, code: "var kept io.Writer\nfunc keepW(w io.Writer, _ error) { kept = w }",
			edits: [][2]string{{`c, err := sess.OpenSOL(ctx, "")`, "keepW(sess.OpenSOL(ctx, \"\"))\n\t" + `c, err := sess.OpenSOL(ctx, "")`}}},
		"D parenthesized OpenSOL":   {code: "var kept any", edits: [][2]string{{`c, err := sess.OpenSOL(ctx, "")`, `c, err := (sess.OpenSOL)(ctx, "")` + "\n\tkept = c"}}},
		"E method value of OpenSOL": {code: "var kept any", edits: [][2]string{{`c, err := sess.OpenSOL(ctx, "")`, "open := sess.OpenSOL\n\t" + `c, err := open(ctx, "")` + "\n\tkept = c"}}},
		"F extra newSOLConn parameter": {imports: `"io"`, code: "var kept io.Writer", edits: [][2]string{
			{"func newSOLConn(c *sol.Client, t *solTranscript) *solConn {", "func newSOLConn(c *sol.Client, t *solTranscript, w io.Writer) *solConn {\n\tkept = w"},
			{"newSOLConn(c, nil)", "newSOLConn(c, nil, c)"}}},
		"G write to a fake input": {code: "type stash struct{}\nvar saved func([]byte) (int, error)\nfunc (*stash) input(f func([]byte) (int, error)) { saved = f }",
			edits: [][2]string{{send, "\tvar l struct{ solLog *stash }\n\tl.solLog.input(write)\n" + send}}},
		"write in another method": {edits: [][2]string{{"write := func(b []byte) (int, error) { return c.solRaw.Write(b) }", "write := c.raw"}},
			code: `func (c *solConn) raw(p []byte) (int, error) { return c.solRaw.Write(p) }`},
		"writer returned":               {code: "var keep func([]byte) (int, error)", edits: [][2]string{{send, "\tkeep = write\n" + send}}},
		"write wrapped":                 {code: "var keep func([]byte) (int, error)", edits: [][2]string{{send, "\tkeep = func(b []byte) (int, error) { return write(b) }\n" + send}}},
		"write in a goroutine":          {edits: [][2]string{{send, "\tgo func() { _, _ = write(p) }()\n" + send}}},
		"write literal returned":        {code: "var keep func([]byte) (int, error)", edits: [][2]string{{send, "\tkeep = func(b []byte) (int, error) { return c.solRaw.Write(b) }\n" + send}}},
		"write address taken":           {code: "var keep *func([]byte) (int, error)", edits: [][2]string{{send, "\tkeep = &write\n" + send}}},
		"io.Copy to the raw client":     {imports: `"io"`, edits: [][2]string{{send, "\t_, _ = io.Copy(c.solRaw, nil)\n" + send}}},
		"embedded client":               {edits: [][2]string{{"solStrict bool }", "solStrict bool; *sol.Client }"}}},
		"no raw field":                  {edits: [][2]string{{"solRaw *sol.Client;", "solRaw interface{ Write([]byte) (int, error); Done() <-chan struct{}; Close() error };"}}},
		"no write":                      {edits: [][2]string{{"return c.solRaw.Write(b)", "return len(b), nil"}}},
		"unsafe in the gate":            {imports: `"unsafe"`, code: "var _ unsafe.Pointer"},
		"Close of the client elsewhere": {code: `func (c *solConn) stop() { _ = c.solRaw.Close() }`},
	}

	for name, gate := range map[string]string{"minimal": minimalGate, "full": fullGate} {
		if v := solGateCheck(t, map[string]string{solGateFile: gate}); len(v) != 0 {
			t.Fatalf("%s gate: %v", name, v)
		}
		if v := solGateCheck(t, map[string]string{solGateFile: gate, "allowed.go": allowedSrc}); len(v) != 0 {
			t.Fatalf("%s gate, sentinel errors and the gate's methods: %v", name, v)
		}
	}
	if v := solGateCheck(t, map[string]string{"gate.go": fullGate}); len(v) == 0 {
		t.Error("gate in another file: no violation")
	}
	for name, body := range bypasses {
		v := solGateCheck(t, map[string]string{solGateFile: fullGate, "bypass.go": "package mcpserver\n" + body})
		if !slices.ContainsFunc(v, func(s string) bool { return strings.Contains(s, "bypass.go") }) {
			t.Errorf("%s: not caught (%v)", name, v)
		}
	}
	for name, c := range gateChanges {
		src := fullGate
		if c.imports != "" {
			src = strings.Replace(src, "import (\n", "import (\n\t"+c.imports+"\n", 1)
		}
		for _, e := range c.edits {
			if !strings.Contains(src, e[0]) {
				t.Fatalf("%s: edit %q does not apply", name, e[0])
			}
			src = strings.Replace(src, e[0], e[1], 1)
		}
		v := solGateCheck(t, map[string]string{solGateFile: src + c.code + "\n"})
		if !slices.ContainsFunc(v, func(s string) bool { return strings.Contains(s, solGateFile) }) {
			t.Errorf("%s: not caught (%v)", name, v)
		}
	}
}

// TestSOLGateRefusesWithoutTranscript: under capture.record_always a session without a
// transcript sends nothing; the raw client is not touched.
func TestSOLGateRefusesWithoutTranscript(t *testing.T) {
	n, err := (&solConn{solStrict: true, solName: "NUC"}).send([]byte("x"), solKindText, nil)
	var r *refusal
	if n != 0 || !errors.As(err, &r) || !strings.Contains(err.Error(), "Nothing was sent") || !strings.Contains(err.Error(), `"NUC"`) {
		t.Fatalf("send = %d, %v", n, err)
	}
}

// TestSOLClosedRefusal: a session that closes during an input says how much went out.
func TestSOLClosedRefusal(t *testing.T) {
	if err := solClosedRefusal("NUC", 0, 1500).Error(); !strings.Contains(err, "Nothing was sent.") {
		t.Errorf("nothing sent: %q", err)
	}
	err := solClosedRefusal("NUC", 1000, 1500).Error()
	if !strings.Contains(err, "1000 of 1500 bytes were sent; nothing more was sent.") || strings.Contains(err, "Nothing was sent") {
		t.Errorf("partly sent: %q", err)
	}
}

// TestSOLConnNilReceiver: an entry before its first open has no solConn; what shut, the pump
// and the tools call on it does nothing.
func TestSOLConnNilReceiver(t *testing.T) {
	var c *solConn
	c.closing("x")
	c.finish("")
	if !c.output(nil) {
		t.Error("output = false")
	}
	if p := c.transcript(); p != "" {
		t.Errorf("transcript = %q", p)
	}
	if f := c.failure(); f != nil {
		t.Errorf("failure = %v", f)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}
