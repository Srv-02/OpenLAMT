package mcpserver

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The source check of the serial console gate (sol_gate.go): only solConn.send writes to the
// device. Unlike TestKVMInputOnlyThroughTheGate it flags names, not calls, and walks whole files,
// so method values, function literals in package-level variables and literals of the gate type
// are caught too (TestSOLGateCheckCatchesBypasses proves each pattern).

const (
	solGateFile     = "sol_gate.go"
	solImportPath   = "github.com/Srv-02/openlamt/internal/sol"
	solGateTypeName = "solConn"
)

// solSentinels are the names of package sol that code outside the gate may use: errors to
// compare with, which give no access to a client.
var solSentinels = map[string]bool{"ErrClosed": true, "ErrClosedByDevice": true, "ErrStartFailed": true}

// solRawMethods are the methods the gate may call on the raw client; Write only once (rule 6).
var solRawMethods = map[string]bool{"Write": true, "Read": true, "Done": true, "Err": true, "Close": true}

// solImportName is the local name of package sol in f ("" without the import) and whether f
// imports it with a dot.
func solImportName(f *ast.File) (name string, dot bool) {
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != solImportPath {
			continue
		}
		switch {
		case imp.Name == nil:
			return "sol", false
		case imp.Name.Name == ".":
			return "", true
		default:
			return imp.Name.Name, false
		}
	}
	return "", false
}

// isSOLClient reports whether x is S.Client.
func isSOLClient(x ast.Expr, s string) bool {
	sel, ok := x.(*ast.SelectorExpr)
	if !ok || s == "" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == s && sel.Sel.Name == "Client"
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

// isGateSend reports whether d is func (… *solConn) send.
func isGateSend(d *ast.FuncDecl) bool {
	if d.Name.Name != "send" || d.Recv == nil || len(d.Recv.List) != 1 {
		return false
	}
	star, ok := d.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	id, ok := star.X.(*ast.Ident)
	return ok && id.Name == solGateTypeName
}

// solGateViolations returns every place in files (one package) where the raw SOL client could
// be reached other than through solConn.send in sol_gate.go. Rules, by number in the messages:
//
// Outside the gate file:
//  1. a selector S.<name> of package sol (S: its local name in the file) other than the
//     sentinel errors, and a dot import of package sol;
//  2. a selector .OpenSOL (a raw client is opened, or the method is taken);
//  3. an identifier named like a field of solConn (read, written, method value, literal key);
//  4. the identifier solConn other than under a * (a literal, new, a value, a conversion).
//
// In the gate file:
//  5. an identifier named like a field of solConn of type *S.Client (R), other than its
//     declaration, a key of a composite literal, or the receiver of Write, Read, Done, Err or
//     Close (the raw client leaves the gate);
//  6. any selector .Write but one: <x>.<R>.Write as the function of a call in the body of
//     func (*solConn) send, either directly or in the function literal of "name := func…", a
//     statement of that body; and (6b) that name in send other than as the function of a call
//     or as an argument of <x>.<log>.input(…) (log: a field of type *solTranscript), in both
//     cases not inside a nested function literal: the write is never returned, stored or
//     wrapped;
//  7. S.Client in the results of a function type or in a package-level var, and (7b) anywhere
//     but as the type of a raw field of solConn or of a function parameter;
//  8. an embedded field in solConn (it would promote Write);
//  9. a raw value (a parameter of type *S.Client, or the result of a call of .OpenSOL) other
//     than as the receiver of Read, Done, Err or Close, the value of an R key in a composite
//     literal, or an argument of newSOLConn.
//
// In every file:
//  10. an import of reflect or unsafe (a way around names).
//
// And one violation each if the gate file, solConn (its fields F), a raw field (R) or
// func (*solConn) send is missing.
func solGateViolations(fset *token.FileSet, files []*ast.File) []string {
	var out []string
	add := func(pos token.Pos, rule, format string, args ...any) {
		out = append(out, fmt.Sprintf("%s: rule %s: %s", fset.Position(pos), rule, fmt.Sprintf(format, args...)))
	}

	for _, f := range files {
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == "reflect" || p == "unsafe" {
				add(imp.Pos(), "10", "import of %s", p)
			}
		}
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
	gateSOL, _ := solImportName(gate)

	// F, R and the transcript fields from the declaration of solConn.
	fields, raw, logs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	declared := map[*ast.Ident]bool{} // the field names in the declaration
	allowedClient := map[ast.Expr]bool{}
	hasRaw := false
	var gateType *ast.StructType
	ast.Inspect(gate, func(n ast.Node) bool {
		if ts, ok := n.(*ast.TypeSpec); ok && ts.Name.Name == solGateTypeName {
			gateType, _ = ts.Type.(*ast.StructType)
		}
		return gateType == nil
	})
	if gateType == nil {
		return append(out, fmt.Sprintf("%s: struct %s is missing", fset.Position(gate.Package), solGateTypeName))
	}
	for _, fld := range gateType.Fields.List {
		if len(fld.Names) == 0 {
			add(fld.Pos(), "8", "%s embeds a field; its methods would be reachable outside the gate", solGateTypeName)
		}
		star, isStar := fld.Type.(*ast.StarExpr)
		isRaw := isStar && isSOLClient(star.X, gateSOL)
		if isRaw {
			allowedClient[star.X], hasRaw = true, true
		}
		isLog := false
		if isStar {
			id, ok := star.X.(*ast.Ident)
			isLog = ok && id.Name == "solTranscript"
		}
		for _, id := range fld.Names {
			fields[id.Name], declared[id] = true, true
			raw[id.Name] = raw[id.Name] || isRaw
			logs[id.Name] = logs[id.Name] || isLog
		}
	}
	if !hasRaw {
		out = append(out, fmt.Sprintf("%s: %s has no field of type *%s.Client", fset.Position(gateType.Pos()), solGateTypeName, gateSOL))
	}

	for _, f := range files {
		s, dot := solImportName(f)
		if f != gate {
			if dot {
				add(f.Package, "1", "dot import of %s", solImportPath)
			}
			inspectWithParents(f, func(n ast.Node, parents []ast.Node) {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if pkg, ok := n.X.(*ast.Ident); ok && s != "" && pkg.Name == s && !solSentinels[n.Sel.Name] {
						add(n.Pos(), "1", "%s.%s outside %s", s, n.Sel.Name, solGateFile)
					}
					if n.Sel.Name == "OpenSOL" {
						add(n.Pos(), "2", "OpenSOL outside %s", solGateFile)
					}
				case *ast.Ident:
					if fields[n.Name] {
						add(n.Pos(), "3", "%s (a field of %s) outside %s", n.Name, solGateTypeName, solGateFile)
					}
					if n.Name == solGateTypeName {
						if _, ok := parent(parents, 1).(*ast.StarExpr); !ok {
							add(n.Pos(), "4", "%s other than as *%s outside %s", solGateTypeName, solGateTypeName, solGateFile)
						}
					}
				}
			})
			continue
		}

		// The gate file.
		var send *ast.FuncDecl
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil && isGateSend(fd) {
				send = fd
			}
		}
		if send == nil {
			add(f.Package, "6", "func (*%s) send is missing", solGateTypeName)
		}
		// Raw values per function (rule 9) and parameters of type *S.Client (7b).
		rawVals := map[*ast.FuncDecl]map[string]bool{}
		rawDecl := map[*ast.Ident]bool{}
		markRaw := func(fd *ast.FuncDecl, id *ast.Ident) {
			if fd == nil || id.Name == "_" {
				return
			}
			if rawVals[fd] == nil {
				rawVals[fd] = map[string]bool{}
			}
			rawVals[fd][id.Name], rawDecl[id] = true, true
		}
		isOpen := func(x ast.Expr) bool {
			call, ok := x.(*ast.CallExpr)
			if !ok {
				return false
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			return ok && sel.Sel.Name == "OpenSOL"
		}
		inspectWithParents(f, func(n ast.Node, parents []ast.Node) {
			fd := enclosingDecl(parents)
			switch n := n.(type) {
			case *ast.FuncType:
				if n.Params == nil {
					return
				}
				for _, fld := range n.Params.List {
					if star, ok := fld.Type.(*ast.StarExpr); ok && isSOLClient(star.X, s) {
						allowedClient[star.X] = true
						for _, id := range fld.Names {
							markRaw(fd, id)
						}
					}
				}
			case *ast.AssignStmt:
				if len(n.Rhs) == 1 && len(n.Lhs) > 0 && isOpen(n.Rhs[0]) {
					if id, ok := n.Lhs[0].(*ast.Ident); ok {
						markRaw(fd, id)
					}
				}
			case *ast.ValueSpec:
				if len(n.Values) == 1 && len(n.Names) > 0 && isOpen(n.Values[0]) {
					markRaw(fd, n.Names[0])
				}
			}
		})

		calls := 0
		var writeName *ast.Ident // the name of the write function in send, if any
		inspectWithParents(f, func(n ast.Node, parents []ast.Node) {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Write" {
				return
			}
			inner, ok := sel.X.(*ast.SelectorExpr)
			call, isCall := parent(parents, 1).(*ast.CallExpr)
			if !ok || !raw[inner.Sel.Name] || !isCall || call.Fun != sel || send == nil || enclosingDecl(parents) != send {
				add(sel.Pos(), "6", "a .Write other than the one write of func (*%s) send", solGateTypeName)
				return
			}
			var lits []int
			for i, p := range parents {
				if _, ok := p.(*ast.FuncLit); ok {
					lits = append(lits, i)
				}
			}
			valid := len(lits) == 0
			if len(lits) == 1 && lits[0] >= 2 {
				i := lits[0]
				as, ok := parents[i-1].(*ast.AssignStmt)
				if ok && as.Tok == token.DEFINE && len(as.Lhs) == 1 && len(as.Rhs) == 1 && as.Rhs[0] == parents[i] && parents[i-2] == send.Body {
					if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
						valid, writeName = true, id
					}
				}
			}
			calls++
			switch {
			case !valid:
				add(sel.Pos(), "6", "%s.Write in a function literal other than the write function of send", inner.Sel.Name)
			case calls > 1:
				add(sel.Pos(), "6", "a second %s.Write", inner.Sel.Name)
			}
		})
		if calls == 0 {
			add(f.Package, "6", "no call of the raw client's Write: the gate does not send")
		}

		inspectWithParents(f, func(n ast.Node, parents []ast.Node) {
			switch n := n.(type) {
			case *ast.Ident:
				p1, p2 := parent(parents, 1), parent(parents, 2)
				if writeName != nil && n != writeName && n.Name == writeName.Name && enclosingDecl(parents) == send {
					ok := false
					if call, isCall := p1.(*ast.CallExpr); isCall && innermostFunc(parents) == send {
						if call.Fun == n {
							ok = true
						} else if in, isSel := call.Fun.(*ast.SelectorExpr); isSel && in.Sel.Name == "input" && slices.Contains(call.Args, ast.Expr(n)) {
							if lx, isSel := in.X.(*ast.SelectorExpr); isSel && logs[lx.Sel.Name] {
								ok = true
							}
						}
					}
					if !ok {
						add(n.Pos(), "6b", "the write function %s of send is returned, stored or wrapped", n.Name)
					}
				}
				if fd := enclosingDecl(parents); fd != nil && rawVals[fd][n.Name] && !rawDecl[n] {
					ok := false
					if sel, isSel := p1.(*ast.SelectorExpr); isSel && sel.X == n && sel.Sel.Name != "Write" && solRawMethods[sel.Sel.Name] {
						ok = true
					}
					if kv, isKV := p1.(*ast.KeyValueExpr); isKV && kv.Value == n {
						if k, isID := kv.Key.(*ast.Ident); isID && raw[k.Name] {
							_, ok = p2.(*ast.CompositeLit)
						}
					}
					if call, isCall := p1.(*ast.CallExpr); isCall && slices.Contains(call.Args, ast.Expr(n)) {
						if fn, isID := call.Fun.(*ast.Ident); isID && fn.Name == "newSOLConn" {
							ok = true
						}
					}
					if !ok {
						add(n.Pos(), "9", "the raw client %s leaves the gate", n.Name)
					}
				}
				if !raw[n.Name] || declared[n] {
					return
				}
				if kv, ok := p1.(*ast.KeyValueExpr); ok && kv.Key == n {
					if _, ok := p2.(*ast.CompositeLit); ok {
						return
					}
				}
				if sel, ok := p1.(*ast.SelectorExpr); ok && sel.Sel == n {
					if m, ok := p2.(*ast.SelectorExpr); ok && m.X == sel && solRawMethods[m.Sel.Name] {
						return
					}
				}
				add(n.Pos(), "5", "the raw client %s leaves the gate", n.Name)
			case *ast.SelectorExpr:
				if isSOLClient(n, s) && !allowedClient[n] {
					add(n.Pos(), "7b", "%s.Client other than as the type of a raw field of %s or of a parameter", s, solGateTypeName)
				}
			case *ast.FuncType:
				if n.Results == nil {
					return
				}
				ast.Inspect(n.Results, func(r ast.Node) bool {
					if x, ok := r.(ast.Expr); ok && isSOLClient(x, s) {
						add(x.Pos(), "7", "a function returns %s.Client", s)
					}
					return true
				})
			}
		})
		for _, d := range f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.VAR {
				ast.Inspect(gd, func(r ast.Node) bool {
					if x, ok := r.(ast.Expr); ok && isSOLClient(x, s) {
						add(x.Pos(), "7", "a package-level var holds %s.Client", s)
					}
					return true
				})
			}
		}
	}
	return out
}

// TestSOLInputOnlyThroughTheGate: in the package code, the raw *sol.Client is reached only in
// sol_gate.go, and only solConn.send writes to it.
func TestSOLInputOnlyThroughTheGate(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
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
	for _, v := range solGateViolations(fset, files) {
		t.Error(v)
	}
}

// solGateCheck parses srcs (file name → source) and runs solGateViolations.
func solGateCheck(t *testing.T, srcs map[string]string) []string {
	t.Helper()
	fset := token.NewFileSet()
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
	return solGateViolations(fset, files)
}

// TestSOLGateCheckCatchesBypasses: the source check passes a minimal gate and fails for each
// way around it, among them the three the KVM check misses (method values, function literals in
// package-level variables, literals of the gate type).
func TestSOLGateCheckCatchesBypasses(t *testing.T) {
	const gateSrc = `package mcpserver
import "github.com/Srv-02/openlamt/internal/sol"
type solConn struct { solRaw *sol.Client; solStrict bool }
func newSOLConn(c *sol.Client) *solConn { return &solConn{solRaw: c} }
func (c *solConn) send(p []byte) (int, error) { return c.solRaw.Write(p) }
func (c *solConn) Close() error { return c.solRaw.Close() }`

	bypasses := map[string]string{ // file body after "package mcpserver"
		"direct write":               `func f(e *solEntry, p []byte) { e.client.solRaw.Write(p) }`,
		"method value":               `func f(e *solEntry, p []byte) { w := e.client.solRaw.Write; w(p) }`,
		"package-level func literal": `var f = func(e *solEntry) { e.client.solRaw.Write(nil) }`,
		"gate literal":               `func f() *solConn { return &solConn{} }`,
		"unkeyed gate literal":       `var c = solConn{nil, false}`,
		"new gate":                   `func f() *solConn { return new(solConn) }`,
		"gate switched off":          `func f(e *solEntry) { e.client.solStrict = false }`,
		"type named":                 `import "github.com/Srv-02/openlamt/internal/sol"` + "\n" + `func f(c *sol.Client, p []byte) { c.Write(p) }`,
		"client opened":              `var f = func(s interface{ OpenSOL() }) { s.OpenSOL() }`,
		"dial":                       `import "github.com/Srv-02/openlamt/internal/sol"` + "\n" + `var c, _ = sol.Dial(nil, sol.Config{})`,
		"renamed import":             `import s "github.com/Srv-02/openlamt/internal/sol"` + "\n" + `func f(c *s.Client, p []byte) { c.Write(p) }`,
		"dot import":                 `import . "github.com/Srv-02/openlamt/internal/sol"` + "\n" + `func f(c *Client, p []byte) { c.Write(p) }`,
		"reflect":                    `import "reflect"` + "\n" + `var f = func(s any) { reflect.ValueOf(s).MethodByName("Open" + "SOL").Call(nil) }`,
		"unsafe":                     `import "unsafe"` + "\n" + `var p unsafe.Pointer`,
	}
	// Must stay clean next to gateSrc: the sentinel errors are allowed.
	const allowedSrc = `package mcpserver
import ("errors"; "github.com/Srv-02/openlamt/internal/sol")
func f(err error) bool { return errors.Is(err, sol.ErrClosed) || errors.Is(err, sol.ErrClosedByDevice) || errors.Is(err, sol.ErrStartFailed) }
func g(e *solEntry) *solConn { return e.client }`

	gateChanges := map[string]string{ // appended to gateSrc
		"raw client returned":     `func (c *solConn) raw() *sol.Client { return c.solRaw }`,
		"raw client handed out":   `func (c *solConn) w() any { return c.solRaw }`,
		"method value in gate":    `func (c *solConn) w() any { return c.solRaw.Write }`,
		"second write":            `func (c *solConn) again(p []byte) { c.solRaw.Write(p) }`,
		"client in another type":  `type leak struct{ c *sol.Client }`,
		"client in a package var": `var last func() *sol.Client`,
		"raw parameter written":   `func g(c *sol.Client, p []byte) { c.Write(p) }`,
		"raw parameter printed":   `func g(c *sol.Client) { fmt.Fprint(c, "x") }`,
		"opened client kept":      `func g(s session) any { c, _ := s.OpenSOL(nil, ""); return c }`,
	}
	const send = "func (c *solConn) send(p []byte) (int, error) { return c.solRaw.Write(p) }"
	gateEdits := map[string][2]string{ // replacements in gateSrc
		"write in another method": {send, "func (c *solConn) send(p []byte) (int, error) { return c.raw(p) }\n" +
			"func (c *solConn) raw(p []byte) (int, error) { return c.solRaw.Write(p) }"},
		"writer returned": {send, "func (c *solConn) send(p []byte) func([]byte) (int, error) {\n" +
			"write := func(b []byte) (int, error) { return c.solRaw.Write(b) }\nreturn write }"},
		"write stored in a package var": {send, "var keep func([]byte) (int, error)\n" +
			"func (c *solConn) send(p []byte) (int, error) {\nwrite := func(b []byte) (int, error) { return c.solRaw.Write(b) }\nkeep = write\nreturn write(p) }"},
		"write wrapped": {send, "func (c *solConn) send(p []byte) (int, error) {\nwrite := func(b []byte) (int, error) { return c.solRaw.Write(b) }\n" +
			"c.w = func(b []byte) (int, error) { return write(b) }\nreturn write(p) }"},
		"write literal returned": {send, "func (c *solConn) send() func([]byte) (int, error) {\n" +
			"return func(b []byte) (int, error) { return c.solRaw.Write(b) } }"},
		"write to another input": {send, "func (c *solConn) send(p []byte) (int, error) {\nwrite := func(b []byte) (int, error) { return c.solRaw.Write(b) }\n" +
			"return c.other.input(p, write) }"},
		"write address taken": {send, "func (c *solConn) send(p []byte) (int, error) {\nwrite := func(b []byte) (int, error) { return c.solRaw.Write(b) }\n" +
			"keep(&write)\nreturn write(p) }"},
		"embedded client":    {"solStrict bool }", "solStrict bool; *sol.Client }"},
		"no raw field":       {"solRaw *sol.Client;", "solRaw any;"},
		"no gate type":       {"type solConn struct", "type solConnX struct"},
		"unsafe in the gate": {`import "github.com/Srv-02/openlamt/internal/sol"`, `import ("unsafe"; "github.com/Srv-02/openlamt/internal/sol")`},
		"no write":           {"return c.solRaw.Write(p)", "return 0, nil"},
	}

	if v := solGateCheck(t, map[string]string{solGateFile: gateSrc}); len(v) != 0 {
		t.Fatalf("minimal gate: %v", v)
	}
	if v := solGateCheck(t, map[string]string{solGateFile: gateSrc, "allowed.go": allowedSrc}); len(v) != 0 {
		t.Fatalf("sentinel errors and *solConn: %v", v)
	}
	// The shape of the real gate: a write function, handed to the transcript's input only.
	const fullGate = `package mcpserver
import "github.com/Srv-02/openlamt/internal/sol"
type solConn struct { solRaw *sol.Client; solLog *solTranscript; solStrict bool }
func newSOLConn(c *sol.Client, t *solTranscript) *solConn {
	t.onFail = func() { _ = c.Close() }
	return &solConn{solRaw: c, solLog: t}
}
func (s *server) openSOL(sess session) (*solConn, error) {
	c, err := sess.OpenSOL(nil, "")
	if err != nil { return nil, err }
	return newSOLConn(c, nil), nil
}
func (c *solConn) send(p []byte) (int, error) {
	write := func(b []byte) (int, error) { return c.solRaw.Write(b) }
	if !c.solStrict { return write(p) }
	return c.solLog.input(p, write)
}
func (c *solConn) Done() <-chan struct{} { return c.solRaw.Done() }`
	if v := solGateCheck(t, map[string]string{solGateFile: fullGate}); len(v) != 0 {
		t.Fatalf("full gate: %v", v)
	}
	if v := solGateCheck(t, map[string]string{"allowed.go": allowedSrc}); len(v) == 0 {
		t.Error("no gate file: no violation")
	}
	for name, body := range bypasses {
		v := solGateCheck(t, map[string]string{solGateFile: gateSrc, "bypass.go": "package mcpserver\n" + body})
		if !slices.ContainsFunc(v, func(s string) bool { return strings.Contains(s, "bypass.go") }) {
			t.Errorf("%s: not caught (%v)", name, v)
		}
	}
	for name, change := range gateChanges {
		v := solGateCheck(t, map[string]string{solGateFile: gateSrc + "\n" + change})
		if !slices.ContainsFunc(v, func(s string) bool { return strings.Contains(s, solGateFile) }) {
			t.Errorf("%s: not caught (%v)", name, v)
		}
	}
	for name, edit := range gateEdits {
		src := strings.Replace(gateSrc, edit[0], edit[1], 1)
		if src == gateSrc {
			t.Fatalf("%s: edit does not apply", name)
		}
		v := solGateCheck(t, map[string]string{solGateFile: src})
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
