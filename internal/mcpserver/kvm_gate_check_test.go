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
)

// The source check of the KVM gate (kvm_gate.go): input and screen reads of a KVM client go only
// through kvmInput. Unlike the SOL client, the raw *kvm.Client goes around the package (the
// entry, the handoff, the recording's feed), so the check does not confine the client but its
// methods. It type-checks the package and judges methods by their selection, not by their name
// or the name of a variable: a method value, a method expression, a function literal in a
// package-level variable, a renamed import, an embedded client, an interface or a generic
// function that hides the client are caught alike (TestKVMGateCheckCatchesBypasses proves each
// pattern next to the real package; TestKVMGateCheckCatchesStateBypasses those of rules 2 and 7).
// It does not look into other packages or package kvm. Rules 2, 4 and 5 keep a client of this
// package from reaching code there: through the parameters, results and receivers of their
// functions and methods, their variables and fields, an interface, or a generic. Rule 7 keeps
// the state the gate decides by (record_always, the recording, the client it shows) to the
// places that set it today.
//
// The trusted base is kvm_gate.go and the functions the allow lists name (kvmOpenMethods,
// kvmFeedFuncs, kvmFeedCallees, kvmStateWrites, kvmStateCalls): what they do is not judged.
// Known limits, left out on purpose:
//   - a defined type over the client (type rawc kvm.Client) has no methods, so (*rawc)(c)
//     converted to an interface passes rule 4; code that gets it back as a *kvm.Client in this
//     package fails rule 1, code in another package is not checked;
//   - a deliberate reimplementation of the KVM protocol over package net in this package: only
//     internal/redir is kept out (rule 6), net is not;
//   - other packages that open their own clients (kvm.Dial, the session's OpenKVM) and send
//     input with them, and what packages kvm, capture, typing and session do in general;
//   - whoever builds the Config outside this package (cmd/openlamt-mcp) decides
//     capture.record_always; rule 7 only keeps code here from changing it after Load and New;
//   - state of the package other than kvmStateWrites (the manager's entries and opener, the
//     audit hook onSent), and the methods of recording that close the gate (halt, closeInput,
//     end), which any code may call: they only make the gate refuse;
//   - test files, and build contexts other than gateBuildEnvs on the OS the test runs on (CI
//     runs it on Linux, macOS and Windows).

const (
	kvmGateFile      = "kvm_gate.go"
	kvmImportPath    = "github.com/Srv-02/openlamt/internal/kvm"
	kvmGateTypeName  = "kvmInput"
	kvmEntryTypeName = "kvmEntry"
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
// can reach a client through it, or code here can hand one to code there through a value of
// type t that package made: t is one, or holds one in an element, a key, a field that package can
// name (exported, or its own), or a parameter or the result of a function. Not through
// interfaces: a client converted to one fails rule 4 already.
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
	case *types.Signature: // a function it calls with a client, or one that yields a client
		return reaches(u.Params()) || reaches(u.Results())
	}
	return false
}

// kvmStateWrites are the fields that decide whether the gate applies and what it lets pass, by
// "Type.field", and the functions outside kvm_gate.go that may write them (see isWrite); "" is a
// package-level initializer. Measured from the code: whatever else writes them fails rule 7.
var kvmStateWrites = map[string][]string{
	"Config.RecordAlways":     {"Load"}, // capture.record_always, read from the config file
	"server.cfg":              {"New"},  // the config the server runs with
	"server.kvm":              {"New"},  // the KVM manager
	"kvmManager.recordAlways": {"New"},  // what newKVMEntry makes entries with
	"kvmEntry.strict":         nil,      // only newKVMEntry
	"kvmEntry.client":         {"kvmEntry.install", "kvmEntry.shut", "kvmManager.beginPower"},
	"kvmEntry.handoff":        {"kvmEntry.install"}, // the client the recording shows
	"kvmEntry.rec":            {"kvmEntry.setRec"},  // the recording input passes the gate of
	"kvmEntry.live":           {"kvmEntry.setRec"},  // the same, without e.mu
	"kvmHandoff.c":            {"newHandoff"},       // the client a handoff stands for
	"kvmHandoff.fed":          {"newHandoff", "kvmHandoff.markFed"},
	"kvmHandoff.fedOnce":      {"kvmHandoff.markFed"},
	"recording.gate":          {"makeRecording"}, // the gate's state: only kvm_gate.go changes it
	"recording.recorder":      {"makeRecording"}, // the file; endSwitch in kvm_gate.go switches it
	"recording.mandatory":     {"kvmManager.startRecording"},
	"recGate.halted":          nil,
	"recGate.failed":          nil,
	"recGate.inputOff":        nil,
	"recGate.switching":       nil,
	"recGate.changed":         nil,
	"recGate.inputCtx":        nil,
	"recGate.inputCancel":     nil,
}

// kvmStateCalls are the functions and methods that change what the gate trusts or read the
// screen from the recording, by "Type.name", "name" or "pkg.Type.name" for another package, and
// the functions outside kvm_gate.go that may call or take them.
var kvmStateCalls = map[string][]string{
	"newHandoff":             {"kvmEntry.install"},
	"kvmHandoff.markFed":     {"kvmManager.startRecording", "kvmManager.feed"}, // the recording has a picture of the client
	"kvmEntry.setRec":        {"kvmEntry.shut", "kvmManager.stopRecording", "server.kvmConnect", "server.kvmRecordStart"},
	"recGate.init":           {"makeRecording"},
	"recGate.signal":         nil,
	"capture.Recorder.Offer": {"kvmManager.feed"},    // what the video shows
	"capture.Recorder.Last":  {"recording.rollOver"}, // the last picture of the video, the first of the next file
}

// kvmStateTypes are the structs whose whole values must not be overwritten outside kvm_gate.go
// (*p = T{…}, x.f = T{…}): that would reset their fields in kvmStateWrites.
var kvmStateTypes = []string{"kvmEntry", "kvmHandoff", "kvmManager", "recording", "recGate", "server", "Config"}

// isWrite reports whether e, a field selection or a field key, is written where it stands: the
// left side of an assignment or ++/--, a range assignment, the operand of &, a key in a
// composite literal, the channel of close, or the receiver of a method with a pointer receiver
// other than Load (Store, Swap, init, Lock of the field itself, …).
func isWrite(info *types.Info, e ast.Expr, parents []ast.Node) bool {
	i := 1
	for {
		if p, ok := parent(parents, i).(*ast.ParenExpr); ok {
			e, i = p, i+1
			continue
		}
		break
	}
	switch p := parent(parents, i).(type) {
	case *ast.AssignStmt:
		return slices.Contains(p.Lhs, e)
	case *ast.IncDecStmt:
		return p.X == e
	case *ast.RangeStmt:
		return p.Tok == token.ASSIGN && (p.Key == e || p.Value == e)
	case *ast.UnaryExpr:
		return p.Op == token.AND && p.X == e
	case *ast.KeyValueExpr:
		_, lit := parent(parents, i+1).(*ast.CompositeLit)
		return lit && p.Key == e
	case *ast.CallExpr:
		b, ok := info.Uses[identOf(p.Fun)].(*types.Builtin)
		return ok && b.Name() == "close" && slices.Contains(p.Args, e)
	case *ast.SelectorExpr:
		sel := info.Selections[p]
		if p.X != e || sel == nil || sel.Kind() != types.MethodVal || sel.Obj().Name() == "Load" {
			return false
		}
		_, recvPtr := sel.Obj().(*types.Func).Signature().Recv().Type().(*types.Pointer)
		_, xPtr := types.Unalias(sel.Recv()).Underlying().(*types.Pointer)
		return recvPtr && !xPtr
	}
	return false
}

// identOf is e as an identifier, or nil.
func identOf(e ast.Expr) *ast.Ident {
	id, _ := ast.Unparen(e).(*ast.Ident)
	return id
}

// objKey names a function, method or field o for kvmStateCalls and kvmStateWrites: "name",
// "Type.name", with the package name in front for another package than pkg; owner maps fields
// to the name of their struct.
func objKey(o types.Object, pkg *types.Package, owner map[types.Object]string) string {
	if o == nil {
		return ""
	}
	key := o.Name()
	if t, ok := owner[o]; ok {
		key = t + "." + key
	} else if f, ok := o.(*types.Func); ok && f.Signature().Recv() != nil {
		rt := f.Signature().Recv().Type()
		if p, ok := rt.(*types.Pointer); ok {
			rt = p.Elem()
		}
		if n, ok := types.Unalias(rt).(*types.Named); ok {
			key = n.Obj().Name() + "." + key
		}
	}
	if o.Pkg() != nil && o.Pkg() != pkg {
		key = o.Pkg().Name() + "." + key
	}
	return key
}

// kvmFeedCallees may get a function literal of kvmFeedFuncs that takes a picture with
// SnapshotInto: they run it while the caller waits and keep nothing of it.
var kvmFeedCallees = map[string]bool{"kvmManager.use": true}

// directCall reports whether s is the function of a call, outside function literals or in ones
// that are called right where they are written or passed to a function of kvmFeedCallees (not
// stored, returned, sent or handed to other code), at any depth.
func directCall(info *types.Info, pkg *types.Package, s *ast.SelectorExpr, parents []ast.Node) bool {
	if call, ok := parent(parents, 1).(*ast.CallExpr); !ok || call.Fun != s {
		return false
	}
	for i := len(parents) - 1; i > 0; i-- {
		lit, ok := parents[i].(*ast.FuncLit)
		if !ok {
			continue
		}
		c, ok := parents[i-1].(*ast.CallExpr)
		if !ok {
			return false
		}
		if c.Fun == lit {
			continue
		}
		var callee types.Object
		switch f := ast.Unparen(c.Fun).(type) {
		case *ast.Ident:
			callee = info.Uses[f]
		case *ast.SelectorExpr:
			if sel := info.Selections[f]; sel != nil {
				callee = sel.Obj()
			} else {
				callee = info.Uses[f.Sel]
			}
		}
		if !slices.Contains(c.Args, ast.Expr(lit)) || !kvmFeedCallees[objKey(callee, pkg, nil)] {
			return false
		}
	}
	return true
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
//     SnapshotInto in kvmFeedFuncs, there only as the function of a call, outside function
//     literals or in ones called where they are written or passed to kvmFeedCallees (see
//     directCall);
//  2. a function, method, variable or field of another package that a client can reach (see
//     reachesKVMClient), referenced at all: through the parameters of a function (by its
//     instantiated signature) or of a variable or field of a function type, a result that takes
//     a client (a function, channel, pointer, slice or map; a client itself is a source, not a
//     sink), the receiver of a method, or the type of a variable or field (a package variable,
//     a channel, a field of a struct of that package); code there is not checked;
//  3. the gate and what decides about it: the types kvmInput and kvmEntry other than under a *
//     (a literal, new, a value, a conversion), a composite literal of either (also an elided
//     &T{…}), a value of either type, a conversion to either or a pointer to it, a field of
//     kvmInput, the field strict of kvmEntry (only newKVMEntry in kvm_gate.go makes entries),
//     a method declared on kvmInput;
//
// in every file:
//
//  4. a value that is a client, has its methods (a struct embedding one) or holds one anywhere
//     in its type (a pointer, slice, struct field or named type with one; not through a
//     kvmInput, the gate), converted to an interface type, also to any or to one with only
//     harmless methods: a type assertion or reflection in another package gets the client back
//     (an assignment, an argument, a return, an element, a map key, a range assignment or an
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
// outside kvm_gate.go again:
//
//  7. a write of a field of kvmStateWrites (see isWrite) or a call or value of a function of
//     kvmStateCalls in a function those lists do not name, and an overwrite of a whole value of
//     kvmStateTypes (*p = T{…}, x.f = T{…});
//
// and one violation each if kvm_gate.go or kvmInput is missing, kvmInput is no struct, has no
// field of type *kvm.Client, or embeds a field (its methods would bypass the gate's).
func kvmGateViolations(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) []string {
	return kvmGateViolationsWith(fset, files, pkg, info, kvmOpenMethods, kvmFeedFuncs, kvmStateWrites, kvmStateCalls)
}

// kvmGateViolationsWith is kvmGateViolations with the allow lists open, feed, writes and calls.
func kvmGateViolationsWith(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info, open, feed map[string]bool,
	writes, calls map[string][]string) []string {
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
	// The entry decides with its field strict whether its input passes the gate at all: only
	// newKVMEntry in the gate file makes one.
	guarded, guardedFields := map[*types.TypeName]bool{tn: true}, maps.Clone(gateFields)
	if entry, _ := pkg.Scope().Lookup(kvmEntryTypeName).(*types.TypeName); entry != nil {
		guarded[entry] = true
		if est, ok := entry.Type().Underlying().(*types.Struct); ok {
			for f := range est.Fields() {
				if f.Name() == "strict" {
					guardedFields[f] = true
				}
			}
		}
	}
	guardedType := func(t types.Type) *types.TypeName {
		if t == nil {
			return nil
		}
		if p, ok := types.Unalias(t).Underlying().(*types.Pointer); ok {
			t = p.Elem()
		}
		if n, ok := types.Unalias(t).(*types.Named); ok && guarded[n.Obj()] {
			return n.Obj()
		}
		return nil
	}
	// wraps: a value of type t, converted to an interface, gives code that looks into it (a
	// type assertion, reflection in another package) a client; kvmInput, the gate, stops it.
	wraps := func(t types.Type) bool {
		return exposesKVMClient(t) || holdsType(t, isKVMClient, map[types.Type]bool{tn.Type(): true})
	}
	// Rule 7: the fields of kvmStateWrites, by object.
	owner, stateFields := map[types.Object]string{}, map[types.Object]string{}
	for _, name := range kvmStateTypes {
		if tn, ok := pkg.Scope().Lookup(name).(*types.TypeName); ok {
			if st, ok := tn.Type().Underlying().(*types.Struct); ok {
				for f := range st.Fields() {
					owner[f] = name
					if _, ok := writes[name+"."+f.Name()]; ok {
						stateFields[f] = name + "." + f.Name()
					}
				}
			}
		}
	}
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
			if rs, ok := n.(*ast.RangeStmt); ok { // rule 4: for _, w = range clients
				for _, p := range rangePairs(info, rs) {
					if wraps(p[0]) && types.IsInterface(p[1]) {
						add(rs.Pos(), "4", "a range assigns a value with a KVM client (%s) to the interface %s", p[0], p[1])
					}
				}
			}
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
					if !open[name] && (name != "SnapshotInto" || !feed[funcKey(enclosingDecl(parents))] || !directCall(info, pkg, s, parents)) {
						add(s.Sel.Pos(), "1", "the method %s of the KVM client outside %s", name, kvmGateFile)
					}
				}
				// Rule 2.
				reaches := func(t types.Type) bool { return reachesKVMClient(t, pkg, map[types.Type]bool{}) }
				// sinkResults: a result of sig can take a client from here (a function, channel,
				// pointer, slice or map of that package); a client itself (kvm.Dial, OpenKVM) is a
				// source, not a sink.
				sinkResults := func(sig *types.Signature) bool {
					for v := range sig.Results().Variables() {
						if !isKVMClient(v.Type()) && reaches(v.Type()) {
							return true
						}
					}
					return false
				}
				target := obj
				if sel != nil {
					target = sel.Obj()
				}
				if target != nil && target.Pkg() != nil && target.Pkg() != pkg && !isKVMClientMethod(target) {
					var why string
					switch o := target.(type) {
					case *types.Func:
						sig, _ := types.Unalias(t).(*types.Signature)
						if sig == nil {
							sig = o.Signature()
						}
						switch {
						case reaches(sig.Params()):
							why = "takes a KVM client"
						case sinkResults(sig):
							why = "returns something that takes a KVM client"
						case sel != nil && sel.Kind() == types.MethodVal && reaches(sel.Recv()):
							why = "has a receiver that holds a KVM client"
						}
					case *types.Var: // a variable or a field, also of a function type
						vt := o.Type()
						if t != nil {
							vt = t
						}
						if sig, ok := vt.Underlying().(*types.Signature); ok {
							if reaches(sig.Params()) || sinkResults(sig) {
								why = "takes a KVM client or returns something that does"
							}
						} else if reaches(vt) {
							why = "holds a KVM client"
						}
					}
					if why != "" {
						add(e.Pos(), "2", "%s of package %s %s", target.Name(), target.Pkg().Path(), why)
					}
				}
				// Rule 3.
				id, isID := e.(*ast.Ident)
				defined := isID && info.Defs[id] != nil // the declaration of the entry and its fields
				if tn, ok := obj.(*types.TypeName); ok && guarded[tn] && !defined {
					if _, ok := parent(parents, 1).(*ast.StarExpr); !ok {
						add(e.Pos(), "3", "%s other than as *%s outside %s", tn.Name(), tn.Name(), kvmGateFile)
					}
				}
				if f := obj; (guardedFields[f] && !defined) || (sel != nil && guardedFields[sel.Obj()]) {
					if sel != nil {
						f = sel.Obj()
					}
					add(e.Pos(), "3", "the field %s of the gate outside %s", f.Name(), kvmGateFile)
				}
				if lit, ok := e.(*ast.CompositeLit); ok && guardedType(info.Types[lit].Type) != nil {
					add(e.Pos(), "3", "a %s literal outside %s", guardedType(info.Types[lit].Type).Name(), kvmGateFile)
				} else if g := guardedType(t); g != nil && types.Identical(types.Unalias(t), g.Type()) {
					add(e.Pos(), "3", "a value of type %s outside %s", g.Name(), kvmGateFile)
				}
				if call, ok := e.(*ast.CallExpr); ok && info.Types[call.Fun].IsType() && guardedType(info.Types[call.Fun].Type) != nil {
					add(e.Pos(), "3", "a conversion to %s outside %s", info.Types[call.Fun].Type, kvmGateFile)
				}
			}

			// Rule 7.
			if !gateFile {
				fk := funcKey(enclosingDecl(parents))
				var field types.Object
				switch x := e.(type) {
				case *ast.SelectorExpr:
					if sel != nil && sel.Kind() == types.FieldVal {
						field = sel.Obj()
					}
				case *ast.Ident:
					if kv, ok := parent(parents, 1).(*ast.KeyValueExpr); ok && kv.Key == x {
						field = info.Uses[x]
					}
				}
				if k, ok := stateFields[field]; ok && isWrite(info, e, parents) && !slices.Contains(writes[k], fk) {
					add(e.Pos(), "7", "a write of %s, which the gate trusts, in %s", k, fk)
				}
				callee := obj
				if sel != nil && sel.Kind() != types.FieldVal {
					callee = sel.Obj()
				}
				if _, isFn := callee.(*types.Func); isFn && !(identOf(e) != nil && info.Defs[identOf(e)] != nil) {
					k := objKey(callee, pkg, owner)
					if allowed, ok := calls[k]; ok && !slices.Contains(allowed, fk) {
						add(e.Pos(), "7", "%s, which changes what the gate trusts or reads the screen, in %s", k, fk)
					}
				}
				if as, ok := parent(parents, 1).(*ast.AssignStmt); ok && slices.Contains(as.Lhs, e) && identOf(e) == nil {
					if n, ok := types.Unalias(t).(*types.Named); ok && n.Obj().Pkg() == pkg && slices.Contains(kvmStateTypes, n.Obj().Name()) {
						add(e.Pos(), "7", "a whole %s is overwritten in %s", n.Obj().Name(), fk)
					}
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
				if i < len(targets) && targets[i] != nil && wraps(src) && types.IsInterface(targets[i]) {
					add(e.Pos(), "4", "a value with the methods of the KVM client (%s) is converted to the interface %s", src, targets[i])
				}
			}
		})
	}
	return out
}

// TestKVMInputOnlyThroughTheGate: in the package code, input and screen reads of a KVM client go
// only through kvmInput (kvm_gate.go); the recording takes its own frames with SnapshotInto.
func TestKVMInputOnlyThroughTheGate(t *testing.T) {
	forEachBuild(t, func(t *testing.T, fset *token.FileSet, files []*ast.File, pkg *types.Package, info *types.Info) {
		for _, v := range kvmGateViolations(fset, files, pkg, info) {
			t.Error(v)
		}
	})
}

// kvmHelperSrc is a package of another module that takes a KVM client: the check does not look
// into it, so handing it the client is a bypass (rule 2).
const kvmHelperSrc = `package kvmhelper
import "github.com/Srv-02/openlamt/internal/kvm"
func Wake(c *kvm.Client) error { return c.WakeScreen() }
type Waker struct{}
func (Waker) Wake(c *kvm.Client) error { return c.WakeScreen() }
type Holder struct{ C *kvm.Client }
func (h Holder) Wake() error { return h.C.WakeScreen() }
var Current *kvm.Client
var Ch = make(chan *kvm.Client, 1)
var Hook = func(c *kvm.Client) error { return c.WakeScreen() }
type Hooks struct{ Wake func(*kvm.Client) error }`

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
	c.real = parseGatePackage(t, c.fset, "")
	c.imp = newGateImporter(t, c.fset, "")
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

// source returns the source of a real file of the package, with "\n" line ends (a checkout may
// have CRLF).
func (c *kvmGateChecker) source(t *testing.T, name string) string {
	t.Helper()
	if name == kvmGateFile {
		return c.gate
	}
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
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
	const helperImp = `import "example.com/kvmhelper"` + "\n"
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
		"another package's method on a holder":    {"2", helperImp + `func f(e *kvmEntry) error { return kvmhelper.Holder{C: e.client}.Wake() }`},
		"another package's holder, method only":   {"2", helperImp + `func f(h kvmhelper.Holder) error { return h.Wake() }`},
		"another package's variable":              {"2", helperImp + `func f(e *kvmEntry) { kvmhelper.Current = e.client }`},
		"another package's channel":               {"2", helperImp + `func f(e *kvmEntry) { kvmhelper.Ch <- e.client }`},
		"another package's function variable":     {"2", helperImp + `func f(e *kvmEntry) error { return kvmhelper.Hook(e.client) }`},
		"another package's function field":        {"2", helperImp + `func f(e *kvmEntry, h kvmhelper.Hooks) error { return h.Wake(e.client) }`},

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
		"entry switched off":           {"3", `func f(e *kvmEntry) { e.strict = false }`},
		"entry without the gate":       {"3", `func f() *kvmEntry { return &kvmEntry{key: "x"} }`},
		"new entry":                    {"3", `func f() *kvmEntry { return new(kvmEntry) }`},

		"typing.Type on the client":  {"4", typingImp + `func f(ctx context.Context, e *kvmEntry) error { return typing.Type(ctx, e.client, typing.Plan{}, 0, nil) }`},
		"into any":                   {"4", `func f(e *kvmEntry) any { return e.client }`},
		"into an interface of Close": {"4", `import "io"` + "\n" + `func f(e *kvmEntry) io.Closer { return e.client }`},
		"type assertion after any":   {"4", `var kept any` + "\n" + `func f(e *kvmEntry) error { kept = e.client; return kept.(interface{ WakeScreen() error }).WakeScreen() }`},
		"explicit conversion":        {"4", `func f(e *kvmEntry) { _ = any(e.client) }`},
		"map key":                    {"4", `var seen = map[any]bool{}` + "\n" + `func f(e *kvmEntry) { seen[e.client] = true }`},
		"map literal key":            {"4", `func f(e *kvmEntry) map[any]bool { return map[any]bool{e.client: true} }`},
		"slice element":              {"4", `func f(e *kvmEntry) []any { return []any{e.client} }`},
		"channel send":               {"4", `var ch = make(chan any, 1)` + "\n" + `func f(e *kvmEntry) { ch <- e.client }`},
		"variadic argument":          {"4", `import "fmt"` + "\n" + `func f(e *kvmEntry) { fmt.Println(e.client) }`},
		"embedded client, interface": {"4", kvmImp + typingImp + `type wrap struct{ *kvm.Client }` + "\n" + `func f(ctx context.Context, e *kvmEntry) error { return typing.Type(ctx, wrap{e.client}, typing.Plan{}, 0, nil) }`},
		"range over a slice into an interface": {"4", kvmImp + `type waker interface{ WakeScreen() error }` + "\n" +
			`func f(e *kvmEntry) error { var w waker; for _, w = range []*kvm.Client{e.client} {}; return w.WakeScreen() }`},
		"range over a channel into an interface":   {"4", kvmImp + `func f(ch chan *kvm.Client) any { var w any; for w = range ch {}; return w }`},
		"range over map keys into an interface":    {"4", kvmImp + `func f(m map[*kvm.Client]bool) any { var w any; for w = range m {}; return w }`},
		"range over an iterator into an interface": {"4", kvmImp + `func f(e *kvmEntry) any { var w any; for w = range func(yield func(*kvm.Client) bool) { yield(e.client) } {}; return w }`},
		"struct holding the client into any":       {"4", kvmImp + `func f(e *kvmEntry) any { return struct{ C *kvm.Client }{e.client} }`},
		"pointer to the client into any":           {"4", `func f(e *kvmEntry) any { return &e.client }`},
		"slice of clients into any":                {"4", kvmImp + `func f(e *kvmEntry) any { return []*kvm.Client{e.client} }`},
		"named pointer to the client into any":     {"4", kvmImp + `type p *kvm.Client` + "\n" + `func f(e *kvmEntry) any { return p(e.client) }`},
		"multiple values into any":                 {"4", kvmImp + `func two(e *kvmEntry) (*kvm.Client, error) { return e.client, nil }` + "\n" + `func f(e *kvmEntry) (any, error) { return two(e) }`},
		"generic identity":                         {"5", `func id[T any](x T) T { return x }` + "\n" + `func f(e *kvmEntry) { _ = id(e.client) }`},
		"generic constraint":                       {"5", `func wake[C interface{ WakeScreen() error }](c C) error { return c.WakeScreen() }` + "\n" + `func f(e *kvmEntry) error { return wake(e.client) }`},
		"generic over the entries":                 {"5", `func each[T any](m map[string]T, f func(T)) { for _, v := range m { f(v) } }` + "\n" + `func f(m *kvmManager) { each(m.entries, func(*kvmEntry) {}) }`},
		"generic of another package":               {"5", kvmImp + `import "slices"` + "\n" + `func f(e *kvmEntry) bool { return slices.Contains([]*kvm.Client{e.client}, nil) }`},
		"generic zero kvmInput":                    {"5", `func zero[T any]() *T { return new(T) }` + "\n" + `var k = zero[kvmInput]()`},
		"generic zero, another package":            {"5", `import "sync"` + "\n" + `var k = sync.OnceValue(func() (g struct{ kvmInput }) { return })`},
		"reflect":                                  {"6", `import "reflect"` + "\n" + `func f(e *kvmEntry) { reflect.ValueOf(e).Elem().FieldByName("client").MethodByName("Wake" + "Screen").Call(nil) }`},
		"unsafe":                                   {"6", `import "unsafe"` + "\n" + `var p unsafe.Pointer`},
		"redir":                                    {"6", `import "github.com/Srv-02/openlamt/internal/redir"` + "\n" + `var c redir.Config`},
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
		file, rule, imports, code string // file: kvm_gate.go if ""
		edits                     [][2]string
	}
	const snap = "img = h.c.SnapshotInto(img)"
	gateChanges := map[string]gateCase{
		"SnapshotInto as a method value in the feed":     {file: "record.go", rule: "1", edits: [][2]string{{snap, "snap := h.c.SnapshotInto\n\t\timg = snap(img)"}}},
		"SnapshotInto in a stored literal in the feed":   {file: "record.go", rule: "1", edits: [][2]string{{snap, "take := func() { img = h.c.SnapshotInto(img) }\n\t\ttake()"}}},
		"SnapshotInto, parenthesized method in the feed": {file: "record.go", rule: "1", edits: [][2]string{{snap, "img = (h.c.SnapshotInto)(img)"}}},
		"embedded client in the gate":                    {rule: "3", edits: [][2]string{{"\tonSent  func(k *kvmInput)\n}", "\tonSent  func(k *kvmInput)\n\t*kvm.Client\n}"}}},
		"client into an interface":                       {rule: "4", code: "func (k *kvmInput) raw() any { return k.c }"},
		"generic in the gate":                            {rule: "5", code: "func gateID[T any](x T) T { return x }\nvar _ = gateID[*kvm.Client]"},
		"unsafe in the gate":                             {rule: "6", imports: `"unsafe"`, code: "var _ unsafe.Pointer"},
	}
	for name, g := range gateChanges {
		if g.file == "" {
			g.file = kvmGateFile
		}
		src := c.source(t, g.file)
		if g.imports != "" {
			src = strings.Replace(src, "import (\n", "import (\n\t"+g.imports+"\n", 1)
		}
		for _, e := range g.edits {
			if !strings.Contains(src, e[0]) {
				t.Fatalf("%s: edit %q does not apply", name, e[0])
			}
			src = strings.Replace(src, e[0], e[1], 1)
		}
		v := c.check(t, true, map[string]string{g.file: src + "\n" + g.code + "\n"})
		if !caught(v, g.file, g.rule) {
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
	files := parseGatePackage(t, fset, "")
	pkg, info := checkGatePackage(t, fset, files, newGateImporter(t, fset, ""))
	without := func(m map[string]bool, k string) map[string]bool {
		out := maps.Clone(m)
		delete(out, k)
		return out
	}
	for m := range kvmOpenMethods {
		if v := kvmGateViolationsWith(fset, files, pkg, info, without(kvmOpenMethods, m), kvmFeedFuncs, kvmStateWrites, kvmStateCalls); len(v) == 0 {
			t.Errorf("the package does not use %s of the KVM client outside %s: remove it from kvmOpenMethods", m, kvmGateFile)
		}
	}
	for f := range kvmFeedFuncs {
		if v := kvmGateViolationsWith(fset, files, pkg, info, kvmOpenMethods, without(kvmFeedFuncs, f), kvmStateWrites, kvmStateCalls); len(v) == 0 {
			t.Errorf("%s does not call SnapshotInto: remove it from kvmFeedFuncs", f)
		}
	}
	// One place less in a list of rule 7.
	less := func(m map[string][]string, k, fn string) map[string][]string {
		out := maps.Clone(m)
		out[k] = slices.DeleteFunc(slices.Clone(m[k]), func(s string) bool { return s == fn })
		return out
	}
	for k, fns := range kvmStateWrites {
		for _, fn := range fns {
			if v := kvmGateViolationsWith(fset, files, pkg, info, kvmOpenMethods, kvmFeedFuncs, less(kvmStateWrites, k, fn), kvmStateCalls); len(v) == 0 {
				t.Errorf("%s does not write %s: remove it from kvmStateWrites", fn, k)
			}
		}
	}
	for k, fns := range kvmStateCalls {
		for _, fn := range fns {
			if v := kvmGateViolationsWith(fset, files, pkg, info, kvmOpenMethods, kvmFeedFuncs, kvmStateWrites, less(kvmStateCalls, k, fn)); len(v) == 0 {
				t.Errorf("%s does not call %s: remove it from kvmStateCalls", fn, k)
			}
		}
	}
	for k := range maps.Clone(kvmFeedCallees) {
		delete(kvmFeedCallees, k)
		v := kvmGateViolations(fset, files, pkg, info)
		kvmFeedCallees[k] = true
		if len(v) == 0 {
			t.Errorf("no function literal with SnapshotInto is passed to %s: remove it from kvmFeedCallees", k)
		}
	}
}
