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
//  5. an identifier named like a field of solConn of type *S.Client, other than its
//     declaration, a key of a composite literal, or the receiver of Write, Read, Done, Err or
//     Close (the raw client leaves the gate);
//  6. ….<raw field>.Write other than exactly once, as the function of a call;
//  7. S.Client in the results of a function type or in a package-level var, and (7b) anywhere
//     but as the type of a raw field of solConn or of a function parameter;
//  8. an embedded field in solConn (it would promote Write).
//
// And one violation each if the gate file, solConn (its fields F) or a raw field (R) is missing.
func solGateViolations(fset *token.FileSet, files []*ast.File) []string {
	var out []string
	add := func(pos token.Pos, rule, format string, args ...any) {
		out = append(out, fmt.Sprintf("%s: rule %s: %s", fset.Position(pos), rule, fmt.Sprintf(format, args...)))
	}

	var gate *ast.File
	for _, f := range files {
		if filepath.Base(fset.Position(f.Package).Filename) == solGateFile {
			gate = f
		}
	}
	if gate == nil {
		return []string{solGateFile + ": the gate file is missing"}
	}
	gateSOL, _ := solImportName(gate)

	// F and R from the declaration of solConn.
	fields, raw := map[string]bool{}, map[string]bool{}
	declared := map[*ast.Ident]bool{} // the field names in the declaration
	allowedClient := map[ast.Expr]bool{}
	var gateType *ast.StructType
	ast.Inspect(gate, func(n ast.Node) bool {
		if ts, ok := n.(*ast.TypeSpec); ok && ts.Name.Name == solGateTypeName {
			gateType, _ = ts.Type.(*ast.StructType)
		}
		return gateType == nil
	})
	if gateType == nil {
		return []string{fmt.Sprintf("%s: struct %s is missing", fset.Position(gate.Package), solGateTypeName)}
	}
	for _, fld := range gateType.Fields.List {
		if len(fld.Names) == 0 {
			add(fld.Pos(), "8", "%s embeds a field; its methods would be reachable outside the gate", solGateTypeName)
		}
		star, isRaw := fld.Type.(*ast.StarExpr)
		isRaw = isRaw && isSOLClient(star.X, gateSOL)
		if isRaw {
			allowedClient[star.X] = true
		}
		for _, id := range fld.Names {
			fields[id.Name], declared[id] = true, true
			if isRaw {
				raw[id.Name] = true
			}
		}
	}
	if len(raw) == 0 {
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

		// The gate file. Parameters of type *S.Client are allowed (7b).
		ast.Inspect(f, func(n ast.Node) bool {
			if ft, ok := n.(*ast.FuncType); ok && ft.Params != nil {
				for _, fld := range ft.Params.List {
					if star, ok := fld.Type.(*ast.StarExpr); ok && isSOLClient(star.X, s) {
						allowedClient[star.X] = true
					}
				}
			}
			return true
		})
		calls := 0
		inspectWithParents(f, func(n ast.Node, parents []ast.Node) {
			switch n := n.(type) {
			case *ast.Ident:
				if !raw[n.Name] || declared[n] {
					return
				}
				p1 := parent(parents, 1)
				if kv, ok := p1.(*ast.KeyValueExpr); ok && kv.Key == n {
					if _, ok := parent(parents, 2).(*ast.CompositeLit); ok {
						return
					}
				}
				if sel, ok := p1.(*ast.SelectorExpr); ok && sel.Sel == n {
					if m, ok := parent(parents, 2).(*ast.SelectorExpr); ok && m.X == sel && solRawMethods[m.Sel.Name] {
						return
					}
				}
				add(n.Pos(), "5", "the raw client %s leaves the gate", n.Name)
			case *ast.SelectorExpr:
				if inner, ok := n.X.(*ast.SelectorExpr); ok && raw[inner.Sel.Name] && n.Sel.Name == "Write" {
					if call, ok := parent(parents, 1).(*ast.CallExpr); ok && call.Fun == n {
						calls++
						if calls > 1 {
							add(n.Pos(), "6", "a second %s.Write", inner.Sel.Name)
						}
						return
					}
					add(n.Pos(), "6", "%s.Write other than as the function of a call", inner.Sel.Name)
					return
				}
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
		if calls == 0 {
			add(f.Package, "6", "no call of the raw client's Write: the gate does not send")
		}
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
	}
	gateEdits := map[string][2]string{ // replacements in gateSrc
		"embedded client": {"solStrict bool }", "solStrict bool; *sol.Client }"},
		"no raw field":    {"solRaw *sol.Client;", "solRaw any;"},
		"no gate type":    {"type solConn struct", "type solConnX struct"},
		"no write":        {"return c.solRaw.Write(p)", "return 0, nil"},
	}

	if v := solGateCheck(t, map[string]string{solGateFile: gateSrc}); len(v) != 0 {
		t.Fatalf("minimal gate: %v", v)
	}
	if v := solGateCheck(t, map[string]string{solGateFile: gateSrc, "allowed.go": allowedSrc}); len(v) != 0 {
		t.Fatalf("sentinel errors and *solConn: %v", v)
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
