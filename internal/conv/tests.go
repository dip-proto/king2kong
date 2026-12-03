package conv

import (
	"bytes"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/dave/dst"
	"github.com/dave/dst/decorator"
	"github.com/dave/dst/dstutil"
	"golang.org/x/tools/go/packages"

	"king2kong/kongtag"
)

// convertTests ports the test files that used kingpin to the converted
// program.
// kingpin.New becomes kongcompat.New on the CLI, kingpin's types become
// kongcompat's, calls and field names follow the converted code, and the
// grammar the tests built on their own goes.
// Tests are not part of the loaded program, so their packages are loaded
// again with tests.
func (c *converter) convertTests(renames map[*types.Var]string) error {
	if c.compatPath == "" {
		return nil
	}
	dirs := map[string]bool{}
	for path := range c.kingpinTests {
		dirs[filepath.Dir(path)] = true
	}
	// Tests calling a function that lost parameters, as c.run(nil) for a
	// former Action, need converting too, though they don't use kingpin.
	for dir := range c.prunedCallers() {
		dirs[dir] = true
	}
	if len(dirs) == 0 {
		return nil
	}
	var patterns []string
	matched := map[string]bool{}
	for _, p := range c.prog.Packages {
		for _, f := range p.Syntax {
			if dir := filepath.Dir(p.filename(f)); dirs[dir] {
				patterns = append(patterns, p.PkgPath)
				matched[dir] = true
				break
			}
		}
	}
	base, _ := filepath.Abs(c.prog.Dir)
	for dir := range dirs {
		// A directory holding only tests is not in the program, but its
		// tests are.
		if rel, err := filepath.Rel(base, dir); !matched[dir] && err == nil && !strings.HasPrefix(rel, "..") && onlyTests(dir) {
			patterns = append(patterns, "./"+filepath.ToSlash(rel))
		}
	}
	if len(patterns) == 0 {
		return nil
	}
	sort.Strings(patterns)
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
			packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps | packages.NeedModule,
		Dir:   c.prog.Dir,
		Tests: true,
	}
	dpkgs, err := loadDecorated(cfg, patterns...)
	if err != nil {
		return err
	}
	fset := c.prog.Packages[0].Fset
	pruned := map[posKey]prunedSig{}
	for fn, sig := range c.pruned {
		pruned[keyOf(fset, fn.Pos())] = sig
	}
	emptied := map[posKey]bool{}
	for fn := range c.emptied {
		emptied[keyOf(fset, fn.Pos())] = true
	}
	renamed := map[posKey]string{}
	for v, name := range renames {
		renamed[keyOf(fset, v.Pos())] = name
	}
	// The fields that held a command's kingpin clause are gone; a test still
	// reaching for one gets the command from the application.
	clauseFields := map[posKey]bool{}
	for obj := range c.ed.typeSpecs {
		st := structOf(obj.Type())
		if st == nil || !c.prog.owns(obj.Pkg()) {
			continue
		}
		for i := 0; i < st.NumFields(); i++ {
			if f := st.Field(i); c.isClauseType(f.Type()) {
				clauseFields[keyOf(fset, f.Pos())] = true
			}
		}
	}
	// Kept constructors that do nothing but build their command.
	pureCtors := map[posKey]bool{}
	for _, ci := range c.keptCtors {
		pure := true
		for _, it := range ci.items {
			pure = pure && it.kind != ctorResidue
		}
		if pure {
			pureCtors[keyOf(fset, ci.fn.Pos())] = true
		}
	}
	ctorNodes := map[posKey]*node{}
	for fn, ci := range c.ctors {
		for _, n := range c.tree.nodes {
			if n.typ == ci.inst {
				ctorNodes[keyOf(fset, fn.Pos())] = n
				break
			}
		}
	}
	done := map[string]bool{}
	for _, dp := range dpkgs {
		if !strings.Contains(dp.ID, ".test]") && !strings.HasSuffix(dp.PkgPath, "_test") {
			continue
		}
		names := maps.Clone(c.prog.Packages[0].names)
		eachImported(func(tp *types.Package) { names[tp.Path()] = tp.Name() }, dp.Types)
		p := &Package{Package: dp, names: names}
		for _, f := range dp.Syntax {
			name := dp.Decorator.Filenames[f]
			// The other tests of the package may use the application a
			// kingpin test builds, as with a shared newTestApp helper.
			if !dirs[filepath.Dir(name)] || !strings.HasSuffix(name, "_test.go") || done[name] {
				continue
			}
			done[name] = true
			t := &testConversion{
				c: c, p: p, pruned: pruned, emptied: emptied, renamed: renamed,
				clauseFields: clauseFields, pureCtors: pureCtors, ctorNodes: ctorNodes,
				key: func(pos token.Pos) posKey { return keyOf(dp.Fset, pos) },
			}
			src, err := t.convert(f, name)
			if err != nil {
				c.issue(token.Position{Filename: name}, "converting this test: %v", err)
				continue
			}
			if !c.kingpinTests[name] {
				if old, err := os.ReadFile(name); err == nil && string(old) == src {
					continue
				}
			}
			c.res.Files[name] = src
		}
	}
	return nil
}

type testConversion struct {
	c *converter
	p *Package
	// clauseFields are the fields that held kingpin clauses, pureCtors the
	// kept constructors that only build their command, and used the
	// variables the conversion made the test use.
	clauseFields map[posKey]bool
	pureCtors    map[posKey]bool
	ctorNodes    map[posKey]*node
	used         map[types.Object]bool
	dropStmts    map[dst.Stmt]bool
	dropVars     map[types.Object]bool
	// injected are the names of the types hooks take.
	injected map[string]bool
	pruned   map[posKey]prunedSig
	emptied  map[posKey]bool
	renamed  map[posKey]string
	key      func(token.Pos) posKey
}

func (t *testConversion) convert(f *dst.File, name string) (string, error) {
	c, p := t.c, t.p
	exports := c.compatExports()
	t.used = map[types.Object]bool{}
	t.dropStmts = map[dst.Stmt]bool{}
	t.dropVars = map[types.Object]bool{}
	dstutil.Apply(f, func(cur *dstutil.Cursor) bool {
		if s, ok := cur.Node().(dst.Stmt); ok && t.dropStmts[s] && removeStmt(cur) {
			return false
		}
		switch n := cur.Node().(type) {
		case *dst.AssignStmt:
			t.bindAtCall(cur, n)
			if t.followPrunedAssign(cur, n) {
				return false
			}
		case *dst.ExprStmt:
			if call, ok := n.X.(*dst.CallExpr); ok {
				if fn := c.g.in.staticCallee(p, call); fn != nil && t.emptied[t.key(fn.Pos())] && removeStmt(cur) {
					return false
				}
			}
			t.bindAtCall(cur, n)
		case *dst.CallExpr:
			t.followPrunedCall(n)
			if id, ok := n.Fun.(*dst.Ident); ok && id.Name == "New" && c.prog.isKingpinPath(id.Path) {
				cur.Replace(t.newApplication(f, n))
				return false
			}
			if fun, ok := n.Fun.(*dst.Ident); ok && fun.Name == "ValueOf" && fun.Path == "reflect" && len(n.Args) == 1 {
				if c.prog.isKingpinType(p.typeOf(n.Args[0])) && !t.mirroredReflection(f, n) {
					c.issue(p.position(n), "this test reflects on kingpin's private fields; port it by hand")
				}
			}
		case *dst.Ident:
			if n.Path != "" && c.prog.isKingpinPath(n.Path) {
				c.compatName(p, n, exports)
			} else if n.Path == "" {
				if o := p.objectOf(n); o != nil {
					if v, ok := o.(*types.Var); ok && v.IsField() {
						if name, ok := t.renamed[t.key(v.Pos())]; ok {
							n.Name = name
						}
					}
				}
			}
		case *dst.SelectorExpr:
			if v, ok := p.objectOf(n).(*types.Var); ok && v.IsField() {
				if name, ok := t.renamed[t.key(v.Pos())]; ok {
					n.Sel.Name = name
				}
				if t.clauseFields[t.key(v.Pos())] {
					if app := onlyVarAt(p, n, func(v *types.Var) bool { return c.prog.isAppType(v.Type()) }); app != nil {
						// x.CmdClause becomes app.CommandOf(x): the command
						// whose struct has x's type.
						t.used[app] = true
						cur.Replace(callOf(&dst.SelectorExpr{X: dst.NewIdent(app.Name()), Sel: dst.NewIdent("CommandOf")}, n.X))
						return false
					}
				}
			}
		}
		return true
	}, nil)
	t.dropUnusedGrammar(f)
	var buf bytes.Buffer
	r := decorator.NewRestorerWithImports(p.PkgPath, p.importNames())
	if err := r.Fprint(&buf, f); err != nil {
		return "", err
	}
	orig, _ := os.ReadFile(name)
	return string(regroupImports(orig, buf.Bytes(), p.modulePath(), c.prog.isKingpinPath)), nil
}

// callee returns the function a call calls and what it lost, if anything.
func (t *testConversion) callee(call *dst.CallExpr) (*types.Func, prunedSig, bool) {
	fn := t.c.g.in.staticCallee(t.p, call)
	if fn == nil {
		return nil, prunedSig{}, false
	}
	sig, ok := t.pruned[t.key(fn.Pos())]
	return fn, sig, ok
}

func (t *testConversion) followPrunedCall(call *dst.CallExpr) {
	if fn, sig, ok := t.callee(call); ok {
		pruneArgs(t.p, call, fn, sig)
	}
}

// followPrunedAssign is converter.followPrunedAssign for tests.
func (t *testConversion) followPrunedAssign(cur *dstutil.Cursor, as *dst.AssignStmt) bool {
	if len(as.Rhs) != 1 || len(as.Lhs) != 1 {
		return false
	}
	call, ok := as.Rhs[0].(*dst.CallExpr)
	if !ok {
		return false
	}
	fn, sig, ok := t.callee(call)
	if !ok || !sig.results {
		return false
	}
	orig := fn.Type().(*types.Signature)
	if orig.Results().Len() != 1 {
		return false
	}
	slice, ok := orig.Results().At(0).Type().(*types.Slice)
	if !ok {
		return false
	}
	var app dst.Expr
	for i, a := range call.Args {
		if i < orig.Params().Len() && t.c.prog.isAppType(orig.Params().At(i).Type()) {
			app = a
		}
	}
	if app == nil {
		return false
	}
	if cur.Index() < 0 && !t.emptied[t.key(fn.Pos())] {
		t.c.issue(t.p.position(as), "%s no longer returns its commands; move this call to a statement of its own, or port it by hand", fn.Name())
		return false
	}
	t.followPrunedCall(call)
	if !t.emptied[t.key(fn.Pos())] {
		cur.InsertBefore(&dst.ExprStmt{X: call})
	}
	list := &dst.IndexExpr{X: t.c.compatIdent("Commands"), Index: typeNode(slice.Elem())}
	as.Rhs[0] = callOf(list, dst.Clone(app).(dst.Expr))
	return true
}

// newApplication builds kongcompat.New on the CLI for a test, with fresh
// global flags and the values of the types hooks take that are at hand.
func (t *testConversion) newApplication(f *dst.File, call *dst.CallExpr) dst.Expr {
	if expr := t.standaloneApplication(f, call); expr != nil {
		return expr
	}
	c := t.c
	cli := &dst.CompositeLit{Type: &dst.Ident{Name: c.cliName, Path: c.tree.RootPkg.PkgPath}}
	t.reportOwnFlags(f, call)
	if c.rootFlags != nil {
		obj := c.rootFlags.Obj()
		holder := callOf(dst.NewIdent("new"), &dst.Ident{Name: obj.Name(), Path: obj.Pkg().Path()})
		cli.Elts = append(cli.Elts, &dst.KeyValueExpr{Key: dst.NewIdent(obj.Name()), Value: holder})
	}
	args := append([]dst.Expr{&dst.UnaryExpr{Op: token.AND, X: cli}}, call.Args...)
	args = append(args, t.injectedBinds(call)...)
	args = append(args, c.newOptions(c.tree.RootPkg.PkgPath)...)
	return callOf(c.compatIdent("New"), args...)
}

// injectedBinds binds the values the converted program injects into commands, taking them from the test's variables in scope at call.
func (t *testConversion) injectedBinds(call *dst.CallExpr) []dst.Expr {
	var binds []dst.Expr
	var typs []types.Type
	for _, typ := range t.c.injected {
		// The tests are type-checked apart: types compare by name.
		want := types.TypeString(typ, nil)
		if v := onlyVarAt(t.p, call, func(v *types.Var) bool { return types.TypeString(v.Type(), nil) == want }); v != nil {
			binds, typs = append(binds, dst.NewIdent(v.Name())), append(typs, typ)
		}
	}
	return t.c.bindCalls(t.p.position(call), binds, typs, t.p.PkgPath, kongOption)
}

// standaloneApplication handles tests that build their own small kingpin.Application instead of the program's full CLI, either by mounting command constructors at the root or by registering flags and arguments directly on app.
// It returns a kongcompat.New call on an inline grammar, or nil.
func (t *testConversion) standaloneApplication(f *dst.File, call *dst.CallExpr) dst.Expr {
	p := t.p
	var app types.Object
	var scope *dst.BlockStmt
	var stack []*dst.BlockStmt
	dst.Inspect(f, func(n dst.Node) bool {
		if app != nil {
			return false
		}
		if n == nil {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			return false
		}
		if b, ok := n.(*dst.BlockStmt); ok {
			stack = append(stack, b)
		}
		if as, ok := n.(*dst.AssignStmt); ok && len(as.Rhs) == 1 && as.Rhs[0] == call && len(as.Lhs) == 1 {
			app = p.objectOf(as.Lhs[0])
			if len(stack) > 0 {
				scope = stack[len(stack)-1]
			}
		}
		return true
	})
	if app == nil || scope == nil {
		return nil
	}
	if expr := t.standaloneFlags(scope, app, call); expr != nil {
		return expr
	}
	return t.standaloneCommands(scope, app, call)
}

func (t *testConversion) standaloneCommands(scope *dst.BlockStmt, app types.Object, call *dst.CallExpr) dst.Expr {
	c, p := t.c, t.p
	var nodes []*node
	seen := map[*node]bool{}
	ok := true
	hasNonTopLevel := false
	dst.Inspect(scope, func(n dst.Node) bool {
		if !ok {
			return false
		}
		ce, isCall := n.(*dst.CallExpr)
		if !isCall || ce == call {
			return true
		}
		if sel, isSel := ce.Fun.(*dst.SelectorExpr); isSel {
			if id, isIdent := sel.X.(*dst.Ident); isIdent && p.objectOf(id) == app {
				switch sel.Sel.Name {
				case "Flag", "Arg", "Command":
					ok = false
					return false
				}
			}
		}
		if !passes(p, ce, app) {
			return true
		}
		fn := c.g.in.staticCallee(p, ce)
		if fn == nil {
			ok = false
			return false
		}
		cn, found := t.ctorNodes[t.key(fn.Pos())]
		if !found || cn.typ == nil {
			ok = false
			return false
		}
		obj := cn.typ.Obj()
		if !obj.Exported() && obj.Pkg().Path() != p.PkgPath {
			ok = false
			return false
		}
		if cn.parent != c.tree.Root {
			hasNonTopLevel = true
		}
		if !seen[cn] {
			seen[cn] = true
			nodes = append(nodes, cn)
		}
		return true
	})
	if !ok || !hasNonTopLevel || len(nodes) == 0 {
		return nil
	}
	var fields []*dst.Field
	usedNames := map[string]bool{}
	for _, cn := range nodes {
		fname := c.prog.identFromName(cn.cl.name)
		if usedNames[fname] {
			fname = cn.typ.Obj().Name()
		}
		for usedNames[fname] {
			fname += "Cmd"
		}
		usedNames[fname] = true
		tag := c.plan.commandTag(cn, fname)
		typePath := cn.typ.Obj().Pkg().Path()
		if typePath == p.PkgPath {
			typePath = ""
		}
		fields = append(fields, &dst.Field{
			Names: []*dst.Ident{dst.NewIdent(fname)},
			Type:  &dst.Ident{Name: cn.typ.Obj().Name(), Path: typePath},
			Tag:   &dst.BasicLit{Kind: token.STRING, Value: tag.Literal()},
		})
	}
	return t.compatNew(fields, call, t.injectedBinds(call)...)
}

// compatNew calls kongcompat.New on an inline grammar made of fields, with the arguments call gave kingpin.New.
func (t *testConversion) compatNew(fields []*dst.Field, call *dst.CallExpr, opts ...dst.Expr) dst.Expr {
	cli := &dst.CompositeLit{Type: &dst.StructType{Fields: &dst.FieldList{List: fields}}}
	args := append([]dst.Expr{&dst.UnaryExpr{Op: token.AND, X: cli}}, call.Args...)
	return callOf(t.c.compatIdent("New"), append(args, opts...)...)
}

func (t *testConversion) standaloneFlags(scope *dst.BlockStmt, app types.Object, call *dst.CallExpr) dst.Expr {
	c, p := t.c, t.p
	var flagStmts []*dst.ExprStmt
	topFlagStmt := map[dst.Node]bool{}
	zeroDecls := map[types.Object]bool{}
	for _, stmt := range scope.List {
		switch s := stmt.(type) {
		case *dst.ExprStmt:
			if outer, ok := s.X.(*dst.CallExpr); ok {
				if base, kind, _ := chainBaseKind(outer); base != nil && p.objectOf(base) == app {
					if kind == "Flag" || kind == "Arg" {
						flagStmts = append(flagStmts, s)
						topFlagStmt[s] = true
					}
				}
			}
		case *dst.DeclStmt:
			if o := p.zeroVarDecl(s); o != nil {
				zeroDecls[o] = true
			}
		}
	}
	otherReg := false
	dst.Inspect(scope, func(n dst.Node) bool {
		if otherReg || topFlagStmt[n] {
			return false
		}
		switch s := n.(type) {
		case *dst.CallExpr:
			if s == call {
				return false
			}
			if base, kind, _ := chainBaseKind(s); base != nil && p.objectOf(base) == app {
				if kind == "Flag" || kind == "Arg" || kind == "Command" {
					otherReg = true
					return false
				}
			}
			if passes(p, s, app) {
				otherReg = true
				return false
			}
		}
		return true
	})
	if otherReg || len(flagStmts) == 0 {
		return nil
	}
	callAst := p.astOf(call)
	if callAst == nil {
		return nil
	}
	// A destination variable can only go away when the test never reads it outside the flag definitions.
	varUses := map[types.Object]int{}
	dst.Inspect(scope, func(n dst.Node) bool {
		if topFlagStmt[n] {
			return false
		}
		if id, ok := n.(*dst.Ident); ok {
			if o := p.objectOf(id); o != nil {
				if def, isDef := p.TypesInfo.Defs[p.astIdent(id)]; !isDef || def == nil {
					varUses[o]++
				}
			}
		}
		return true
	})

	var fields []*dst.Field
	var opts []dst.Expr
	var dropVars []types.Object
	usedNames := map[string]bool{}

	for _, s := range flagStmts {
		outer := s.X.(*dst.CallExpr)
		// Unwind the builder chain from outermost call to app.
		var steps []*dst.CallExpr
		var e dst.Expr = outer
		for {
			ce, ok := e.(*dst.CallExpr)
			if !ok {
				break
			}
			steps = append(steps, ce)
			sel, ok := ce.Fun.(*dst.SelectorExpr)
			if !ok {
				return nil
			}
			e = sel.X
		}
		if id, ok := e.(*dst.Ident); !ok || p.objectOf(id) != app || len(steps) < 2 {
			return nil
		}
		slices.Reverse(steps)
		firstSel := steps[0].Fun.(*dst.SelectorExpr)
		kind := firstSel.Sel.Name
		if (kind != "Flag" && kind != "Arg") || len(steps[0].Args) != 2 {
			return nil
		}
		name, ok1 := stringLit(steps[0].Args[0])
		help, ok2 := stringLit(steps[0].Args[1])
		if !ok1 || !ok2 {
			return nil
		}
		tag := new(kongtag.Tag)
		if kind == "Arg" {
			tag.Set("arg", "")
		}
		required := false
		var actionExprs []dst.Expr
		for _, st := range steps[1 : len(steps)-1] {
			m := st.Fun.(*dst.SelectorExpr).Sel.Name
			switch m {
			case "Required":
				required = true
				tag.Set("required", "")
			case "Hidden":
				tag.Set("hidden", "")
			case "Short":
				lit, ok := unparen(st.Args[0]).(*dst.BasicLit)
				if !ok || lit.Kind != token.CHAR {
					return nil
				}
				r, err := strconv.Unquote(lit.Value)
				if err != nil {
					return nil
				}
				tag.Set("short", r)
			case "Default", "PlaceHolder", "Envar":
				v, ok := firstArgLit(st)
				if !ok {
					return nil
				}
				if m == "Envar" {
					tag.Set("env", v)
				} else {
					tag.Set(strings.ToLower(m), kongtag.Interpolated(v))
				}
			case "Action":
				actionExprs = append(actionExprs, st.Args[0])
			default:
				return nil
			}
		}
		if kind == "Arg" && !required {
			tag.Set("optional", "")
		}
		if help != "" {
			tag.Set("help", kongtag.Interpolated(help))
		}
		binder := steps[len(steps)-1]
		bm, isVar := strings.CutSuffix(binder.Fun.(*dst.SelectorExpr).Sel.Name, "Var")
		var fieldType dst.Expr
		switch bm {
		case "String", "Int", "Bool":
			fieldType = dst.NewIdent(strings.ToLower(bm))
		case "Strings":
			fieldType = &dst.ArrayType{Elt: dst.NewIdent("string")}
			tag.Set("sep", "none")
		default:
			return nil
		}
		if isVar {
			u, ok := unparen(binder.Args[0]).(*dst.UnaryExpr)
			if !ok || u.Op != token.AND {
				return nil
			}
			id, ok := unparen(u.X).(*dst.Ident)
			if !ok {
				return nil
			}
			o := p.objectOf(id)
			if o == nil || !zeroDecls[o] || varUses[o] > 0 {
				return nil
			}
			dropVars = append(dropVars, o)
		}
		fname := c.prog.identFromName(name)
		if usedNames[fname] {
			fname = "Field"
		}
		for usedNames[fname] {
			fname += "Flag"
		}
		usedNames[fname] = true
		if kongName(fname) != name {
			tag.Set("name", name)
		}
		fields = append(fields, &dst.Field{
			Names: []*dst.Ident{dst.NewIdent(fname)},
			Type:  fieldType,
			Tag:   &dst.BasicLit{Kind: token.STRING, Value: tag.Literal()},
		})
		optName := "FlagAction"
		if kind == "Arg" {
			optName = "ArgAction"
		}
		for _, ae := range actionExprs {
			if !c.movableWith(p, ae, p.Types, func(o types.Object) bool { return o.Pos() < callAst.Pos() }) {
				return nil
			}
			opts = append(opts, callOf(c.compatIdent(optName), &dst.BasicLit{Kind: token.STRING, Value: strconv.Quote(name)}, c.compatCopy(p, ae)))
		}
	}
	for _, s := range flagStmts {
		t.dropStmts[s] = true
	}
	for _, o := range dropVars {
		t.dropVars[o] = true
	}
	return t.compatNew(fields, call, opts...)
}

// passes reports whether call takes app as one of its arguments.
func passes(p *Package, call *dst.CallExpr, app types.Object) bool {
	return slices.ContainsFunc(call.Args, func(a dst.Expr) bool {
		id, ok := unparen(a).(*dst.Ident)
		return ok && p.objectOf(id) == app
	})
}

// zeroVarDecl returns the variable s declares without a value, as in `var x T`.
func (p *Package) zeroVarDecl(s *dst.DeclStmt) types.Object {
	gd, ok := s.Decl.(*dst.GenDecl)
	if !ok || gd.Tok != token.VAR || len(gd.Specs) != 1 {
		return nil
	}
	vs, ok := gd.Specs[0].(*dst.ValueSpec)
	if !ok || len(vs.Names) != 1 || len(vs.Values) != 0 {
		return nil
	}
	return p.objectOf(vs.Names[0])
}

func stringLit(e dst.Expr) (string, bool) {
	lit, ok := unparen(e).(*dst.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

// dropUnusedGrammar removes the local applications and clauses a test built
// that nothing uses any more, such as the parent command a constructor
// used to take.
func (t *testConversion) dropUnusedGrammar(f *dst.File) {
	for changed := true; changed; {
		changed = false
		uses := map[types.Object]int{}
		dst.Inspect(f, func(n dst.Node) bool {
			if id, ok := n.(*dst.Ident); ok {
				if o := t.p.objectOf(id); o != nil {
					if def, isDef := t.p.TypesInfo.Defs[t.p.astIdent(id)]; !isDef || def == nil {
						uses[o]++
					}
				}
			}
			return true
		})
		dstutil.Apply(f, func(cur *dstutil.Cursor) bool {
			if ds, ok := cur.Node().(*dst.DeclStmt); ok {
				if o := t.p.zeroVarDecl(ds); o != nil && t.dropVars[o] && uses[o] == 0 && removeStmt(cur) {
					changed = true
					return false
				}
			}
			as, ok := cur.Node().(*dst.AssignStmt)
			if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				return true
			}
			o := t.p.objectOf(as.Lhs[0])
			if o == nil || uses[o] > 0 || t.used[o] {
				return true
			}
			// A command a pure constructor built only for its clause, such
			// as the parent passed to its subcommands' constructors.
			pure := false
			if call, ok := as.Rhs[0].(*dst.CallExpr); ok {
				fn := t.c.g.in.staticCallee(t.p, call)
				pure = fn != nil && t.pureCtors[t.key(fn.Pos())]
			}
			if (t.c.prog.isKingpinType(o.Type()) || pure) && removeStmt(cur) {
				changed = true
				return false
			}
			return true
		}, nil)
	}
}

// astIdent is the syntax tree identifier behind id, or nil.
func (p *Package) astIdent(id *dst.Ident) *ast.Ident {
	a, _ := p.astOf(id).(*ast.Ident)
	return a
}

// reportOwnFlags reports a test registering flags on the application call
// builds, such as app.Flag("debug", "Debug").BoolVar(&flags.Debug).
// The converted grammar declares the program's flags already, and a test
// setting up its own is rare enough to be ported by hand.
func (t *testConversion) reportOwnFlags(f *dst.File, call *dst.CallExpr) {
	p := t.p
	var app types.Object
	dst.Inspect(f, func(n dst.Node) bool {
		if as, ok := n.(*dst.AssignStmt); ok && len(as.Rhs) == 1 && as.Rhs[0] == call && len(as.Lhs) == 1 {
			app = p.objectOf(as.Lhs[0])
		}
		return app == nil
	})
	if app == nil {
		return
	}
	dst.Inspect(f, func(n dst.Node) bool {
		s, ok := n.(*dst.ExprStmt)
		if !ok {
			return true
		}
		if outer, ok := s.X.(*dst.CallExpr); ok {
			if base, kind, name := chainBaseKind(outer); kind == "Flag" && base != nil && p.objectOf(base) == app && name != "" {
				t.c.issue(p.position(s), "the test registers flag %q on its own application, which the converted grammar declares already; port this test by hand", name)
				app = nil
			}
		}
		return app != nil
	})
}

// chainBase returns the variable a builder chain such as
// app.Flag("debug", "...").Short('d').BoolVar(&x) starts from, and the
// name given to its Flag call.
func chainBaseKind(call *dst.CallExpr) (*dst.Ident, string, string) {
	kind, name := "", ""
	var e dst.Expr = call
	for {
		switch x := e.(type) {
		case *dst.CallExpr:
			if sel, ok := x.Fun.(*dst.SelectorExpr); ok && (sel.Sel.Name == "Flag" || sel.Sel.Name == "Arg" || sel.Sel.Name == "Command") && len(x.Args) > 0 {
				kind = sel.Sel.Name
				name, _ = stringLit(x.Args[0])
			}
			e = x.Fun
		case *dst.SelectorExpr:
			e = x.X
		case *dst.Ident:
			return x, kind, name
		default:
			return nil, "", ""
		}
	}
}

// mirroredReflection reports whether call, reflect.ValueOf on a command
// clause, only reaches what kongcompat's CmdClause mirrors of kingpin's
// private fields: cmdMixin.flagGroup.long, the command's flags by name.
func (t *testConversion) mirroredReflection(f *dst.File, call *dst.CallExpr) bool {
	if n, ok := deref(t.p.typeOf(call.Args[0])).(*types.Named); !ok || n.Obj().Name() != "CmdClause" {
		return false
	}
	mirrored := map[string]bool{"cmdMixin": true, "flagGroup": true, "long": true}
	ok := true
	for _, d := range f.Decls {
		fd, isFunc := d.(*dst.FuncDecl)
		if !isFunc || !containsNode(fd, call) {
			continue
		}
		dst.Inspect(fd, func(n dst.Node) bool {
			c, isCall := n.(*dst.CallExpr)
			if !isCall {
				return true
			}
			if sel, isSel := c.Fun.(*dst.SelectorExpr); isSel && strings.HasPrefix(sel.Sel.Name, "Field") {
				lit, isLit := firstArgLit(c)
				if !isLit || sel.Sel.Name != "FieldByName" || !mirrored[lit] {
					ok = false
				}
			}
			return ok
		})
	}
	return ok
}

func firstArgLit(c *dst.CallExpr) (string, bool) {
	if len(c.Args) != 1 {
		return "", false
	}
	return stringLit(c.Args[0])
}

// bindAtCall is converter.bindAtCall for tests, applied to any call that
// passes the application, whether the callee kept that parameter or not.
func (t *testConversion) bindAtCall(cur *dstutil.Cursor, s dst.Stmt) {
	call := stmtCall(s)
	if call == nil || cur.Index() < 0 {
		return
	}
	fn := t.c.g.in.staticCallee(t.p, call)
	if fn == nil {
		return
	}
	params := fn.Type().(*types.Signature).Params()
	if len(call.Args) != params.Len() {
		return
	}
	sig := t.pruned[t.key(fn.Pos())]
	if t.injected == nil {
		t.injected = map[string]bool{}
		for _, typ := range t.c.injected {
			t.injected[types.TypeString(typ, nil)] = true
		}
	}
	injected := t.injected
	app := -1
	var bound []int
	for i := range call.Args {
		typ := params.At(i).Type()
		switch {
		case t.c.prog.isAppType(typ):
			app = i
		case !sig.params[i] && injected[types.TypeString(typ, nil)]:
			bound = append(bound, i)
		}
	}
	if app < 0 || len(bound) == 0 {
		return
	}
	appExpr, binds := t.c.sharedArgs(t.p, cur, s, call, app, bound, params)
	var typs []types.Type
	for _, i := range bound {
		typs = append(typs, params.At(i).Type())
	}
	for _, b := range t.c.bindCalls(t.p.position(call), binds, typs, t.p.PkgPath, methodOn(appExpr)) {
		cur.InsertBefore(&dst.ExprStmt{X: b})
	}
}

// prunedCallers returns the directories of the program whose tests call a
// function by the name of one that lost parameters.
func (c *converter) prunedCallers() map[string]bool {
	out := map[string]bool{}
	if len(c.pruned) == 0 {
		return out
	}
	seen := map[string]bool{}
	for _, p := range c.prog.Packages {
		for _, f := range p.Syntax {
			dir := filepath.Dir(p.filename(f))
			if seen[dir] {
				continue
			}
			seen[dir] = true
			tests, _ := filepath.Glob(filepath.Join(dir, "*_test.go"))
			for _, t := range tests {
				src, err := os.ReadFile(t)
				if err != nil {
					continue
				}
				for fn := range c.pruned {
					if bytes.Contains(src, []byte(fn.Name()+"(")) {
						out[dir] = true
					}
				}
			}
		}
	}
	return out
}

// onlyTests reports whether the Go files of dir are all tests.
func onlyTests(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			return false
		}
	}
	return true
}
