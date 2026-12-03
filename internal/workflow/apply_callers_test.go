package workflow

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// Allowed production callers of Engine.apply. A new caller must run
// PlanCredentialsAllowed first and be added to this reviewed list.
var allowedEngineApplyCallers = map[string]struct{}{
	"Engine.Reconcile":           {},
	"Engine.namespaces":          {},
	"Engine.follow":              {},
	"Engine.apply":               {},
	"AccessReconciler.Reconcile": {},
}

type applyCaller struct {
	Func string
	File string
	Line int
}

func workflowPackageDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	return filepath.Dir(file)
}

// stubImporter returns empty-but-complete packages for imports. Engine.apply
// is defined in this package, so go/types can still resolve selections and
// uses of (*workflow.Engine).apply, including aliases, embedding, field
// paths, method values, method expressions, package-level vars, and
// interface method selections whose method set includes (*Engine).apply.
type stubImporter struct {
	pkgs map[string]*types.Package
}

func (s *stubImporter) Import(path string) (*types.Package, error) {
	if p, ok := s.pkgs[path]; ok {
		return p, nil
	}
	name := path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		name = path[i+1:]
	}
	p := types.NewPackage(path, name)
	p.MarkComplete()
	if s.pkgs == nil {
		s.pkgs = map[string]*types.Package{}
	}
	s.pkgs[path] = p
	return p, nil
}

func typeCheckWorkflowPackage(t *testing.T) (*token.FileSet, []*ast.File, *types.Info, *types.Package) {
	t.Helper()
	dir := workflowPackageDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no production source files in internal/workflow")
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	conf := types.Config{
		Importer: &stubImporter{pkgs: map[string]*types.Package{}},
		Error:    func(error) {},
	}
	pkg, _ := conf.Check("github.com/nimeshbuilds/cluster-replica/internal/workflow", fset, files, info)
	if pkg == nil {
		t.Fatal("go/types could not type-check internal/workflow")
	}
	return fset, files, info, pkg
}

func engineApplyObject(t *testing.T, pkg *types.Package) types.Object {
	t.Helper()
	eng := pkg.Scope().Lookup("Engine")
	tn, ok := eng.(*types.TypeName)
	if !ok {
		t.Fatal("go/types did not resolve type Engine")
	}
	obj, _, _ := types.LookupFieldOrMethod(types.NewPointer(tn.Type()), false, pkg, "apply")
	if obj == nil {
		t.Fatal("go/types did not resolve (*Engine).apply")
	}
	return obj
}

func fileForPos(files []*ast.File, fset *token.FileSet, pos token.Pos) *ast.File {
	filename := fset.File(pos).Name()
	for _, f := range files {
		if fset.File(f.Pos()).Name() == filename {
			return f
		}
	}
	return nil
}

func recvTypeName(expr ast.Expr) string {
	switch x := expr.(type) {
	case *ast.StarExpr:
		return recvTypeName(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.IndexExpr:
		return recvTypeName(x.X)
	default:
		return ""
	}
}

func funcDeclLabel(fn *ast.FuncDecl) string {
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		if typ := recvTypeName(fn.Recv.List[0].Type); typ != "" {
			return typ + "." + fn.Name.Name
		}
	}
	return fn.Name.Name
}

// attributeApplyUse names the enclosing FuncDecl (recv type + name) or, for
// a package-level var or assignment, that name. Closures inside a function
// are attributed to the function.
func attributeApplyUse(f *ast.File, fset *token.FileSet, pos token.Pos) string {
	if f == nil {
		return "<unknown>"
	}
	var path []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if n.Pos() <= pos && pos < n.End() {
			path = append(path, n)
			return true
		}
		return false
	})
	var fn *ast.FuncDecl
	var valName string
	for _, n := range path {
		switch x := n.(type) {
		case *ast.FuncDecl:
			fn = x
		case *ast.ValueSpec:
			if len(x.Names) > 0 {
				valName = x.Names[0].Name
			}
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE && len(x.Lhs) > 0 {
				if id, ok := x.Lhs[0].(*ast.Ident); ok {
					valName = id.Name
				}
			}
		}
	}
	if fn != nil {
		return funcDeclLabel(fn)
	}
	if valName != "" {
		return valName
	}
	return "<package>"
}

// interfaceSelectionUsesEngineApply reports whether sel is a method
// selection on an interface that *Engine (or Engine) implements, or a
// method promoted through an embedded interface of that kind, and whose
// method name resolves to (*Engine).apply on *Engine's method set.
func interfaceSelectionUsesEngineApply(s *types.Selection, engType types.Type, engPtr *types.Pointer, pkg *types.Package, applyObj types.Object) bool {
	if s.Obj() == nil || s.Obj().Name() == "" {
		return false
	}
	for _, iface := range selectionApplyInterfaces(s) {
		if !types.Implements(engPtr, iface) && !types.Implements(engType, iface) {
			continue
		}
		obj, _, _ := types.LookupFieldOrMethod(engPtr, false, pkg, s.Obj().Name())
		if obj == applyObj {
			return true
		}
	}
	return false
}

// selectionApplyInterfaces collects interfaces from the selection receiver
// and from each type along Selection.Index()'s embedded-field path (the
// last index is the method and is not a field). A struct's own apply
// method is not included unless the path walks through an embedded
// interface.
func selectionApplyInterfaces(s *types.Selection) []*types.Interface {
	var out []*types.Interface
	seen := map[*types.Interface]bool{}
	add := func(iface *types.Interface) {
		if iface == nil || seen[iface] {
			return
		}
		seen[iface] = true
		out = append(out, iface)
	}
	add(underlyingInterface(s.Recv()))
	idx := s.Index()
	t := s.Recv()
	for i := 0; i < len(idx)-1; i++ {
		st := structOf(t)
		if st == nil || idx[i] < 0 || idx[i] >= st.NumFields() {
			break
		}
		t = st.Field(idx[i]).Type()
		add(underlyingInterface(t))
	}
	return out
}

func underlyingInterface(t types.Type) *types.Interface {
	seen := map[types.Type]bool{}
	for t != nil && !seen[t] {
		seen[t] = true
		switch u := t.(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Named:
			t = u.Underlying()
		case *types.Alias:
			t = types.Unalias(u)
		case *types.TypeParam:
			t = u.Constraint()
		case *types.Interface:
			return u
		default:
			next := t.Underlying()
			if next == t {
				return nil
			}
			t = next
		}
	}
	return nil
}

func structOf(t types.Type) *types.Struct {
	seen := map[types.Type]bool{}
	for t != nil && !seen[t] {
		seen[t] = true
		switch u := t.(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Named:
			t = u.Underlying()
		case *types.Alias:
			t = types.Unalias(u)
		case *types.TypeParam:
			t = u.Constraint()
		case *types.Struct:
			return u
		default:
			next := t.Underlying()
			if next == t {
				return nil
			}
			t = next
		}
	}
	return nil
}

func listEngineApplyCallers(t *testing.T) []applyCaller {
	t.Helper()
	fset, files, info, pkg := typeCheckWorkflowPackage(t)
	applyObj := engineApplyObject(t, pkg)
	seen := map[token.Pos]bool{}
	var callers []applyCaller
	record := func(pos token.Pos) {
		if !pos.IsValid() || seen[pos] {
			return
		}
		seen[pos] = true
		p := fset.Position(pos)
		callers = append(callers, applyCaller{
			Func: attributeApplyUse(fileForPos(files, fset, pos), fset, pos),
			File: p.Filename,
			Line: p.Line,
		})
	}
	eng := pkg.Scope().Lookup("Engine")
	tn, ok := eng.(*types.TypeName)
	if !ok {
		t.Fatal("go/types did not resolve type Engine")
	}
	engType := tn.Type()
	engPtr := types.NewPointer(engType)
	for sel, s := range info.Selections {
		if s == nil {
			continue
		}
		if s.Obj() == applyObj {
			record(sel.Sel.Pos())
			continue
		}
		if !interfaceSelectionUsesEngineApply(s, engType, engPtr, pkg, applyObj) {
			continue
		}
		record(sel.Sel.Pos())
	}
	for id, obj := range info.Uses {
		if obj == applyObj {
			record(id.Pos())
		}
	}
	sort.Slice(callers, func(i, j int) bool {
		if callers[i].Func != callers[j].Func {
			return callers[i].Func < callers[j].Func
		}
		if callers[i].File != callers[j].File {
			return callers[i].File < callers[j].File
		}
		return callers[i].Line < callers[j].Line
	})
	return callers
}

func TestEngineApplyCallersAreAllowlisted(t *testing.T) {
	callers := listEngineApplyCallers(t)
	if len(callers) == 0 {
		t.Fatal("found no Engine.apply callers")
	}
	got := map[string][]applyCaller{}
	for _, c := range callers {
		got[c.Func] = append(got[c.Func], c)
		rel := c.File
		if w := workflowPackageDir(t); strings.HasPrefix(rel, w) {
			rel = filepath.Join("internal/workflow", filepath.Base(rel))
		}
		t.Logf("apply() caller %s at %s:%d", c.Func, rel, c.Line)
	}
	for name := range got {
		if _, ok := allowedEngineApplyCallers[name]; !ok {
			t.Errorf("new apply() caller %s: run PlanCredentialsAllowed before it and add it to the reviewed allowlist", name)
		}
	}
	for name := range allowedEngineApplyCallers {
		if _, ok := got[name]; !ok {
			t.Errorf("expected apply() caller %s was not found", name)
		}
	}
}

func TestReconcilePlanCredentialsAllowedPrecedesGuestWrites(t *testing.T) {
	// Source-position assertion: planCredentialsAllowed(st.Plan, ...) must
	// precede every call in Engine.Reconcile to w.namespaces, w.follow,
	// w.apply, w.DatabasePreparation, and w.MirrorPreparation.
	fset, files, _, _ := typeCheckWorkflowPackage(t)
	var reconcile *ast.FuncDecl
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "Reconcile" || fn.Body == nil || fn.Recv == nil || len(fn.Recv.List) == 0 {
				continue
			}
			if recvTypeName(fn.Recv.List[0].Type) != "Engine" {
				continue
			}
			reconcile = fn
			break
		}
	}
	if reconcile == nil {
		t.Fatal("Engine.Reconcile not found")
	}
	if reconcile.Recv == nil || len(reconcile.Recv.List) == 0 || len(reconcile.Recv.List[0].Names) == 0 {
		t.Fatal("Engine.Reconcile has no named receiver")
	}
	recv := reconcile.Recv.List[0].Names[0].Name
	guest := map[string]struct{}{
		"namespaces":          {},
		"follow":              {},
		"apply":               {},
		"DatabasePreparation": {},
		"MirrorPreparation":   {},
	}
	var check token.Pos
	ast.Inspect(reconcile.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		id, ok := call.Fun.(*ast.Ident)
		if ok && id.Name == "planCredentialsAllowed" {
			if !check.IsValid() || id.Pos() < check {
				check = id.Pos()
			}
		}
		return true
	})
	if !check.IsValid() {
		t.Fatal("Engine.Reconcile does not call planCredentialsAllowed")
	}
	checkPos := fset.Position(check)
	ast.Inspect(reconcile.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if _, ok := guest[sel.Sel.Name]; !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != recv {
			return true
		}
		if sel.Sel.Pos() < check {
			t.Errorf("Engine.Reconcile calls w.%s at %s before planCredentialsAllowed at %s", sel.Sel.Name, fset.Position(sel.Sel.Pos()), checkPos)
		}
		return true
	})
}

func TestReconcileDeniedPlanDoesNotApplyBeforeCredentialCheck(t *testing.T) {
	// Behavioral: a Ready runtime would reach apply() if the re-check were
	// missing or moved after the apply loop. A denied stored plan must be
	// Blocked with apply never invoked and no Secret writes, in both
	// Snapshot and Follow modes.
	denied := storedPlan(
		planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"),
		planSecret("fx-source-dev", "fx-chart-secret-unlisted", "fx-guest-lab", "Opaque", "helm"),
	)
	for _, mode := range []string{"Snapshot", "Follow"} {
		t.Run(mode, func(t *testing.T) {
			engine, obj, rt, cap, host := reconcileFixture(t, denied)
			obj.Spec.Replication.Secrets = mode
			attachReadyRuntime(t, engine, host, rt)
			var calls int
			engine.applyCalls = &calls
			if _, err := engine.Reconcile(context.Background(), obj); err != nil {
				t.Fatal(err)
			}
			phase, reason, message := conditionReason(t, obj)
			if calls != 0 {
				t.Fatalf("apply was invoked %d times on a denied stored plan before/without the credential re-check (mode=%s phase=%s reason=%s message=%q)", calls, mode, phase, reason, message)
			}
			if phase != "Blocked" || reason != "PlanCredentialNotAllowed" {
				t.Fatalf("got phase=%s reason=%s message=%q applyCalls=%d mode=%s", phase, reason, message, calls, mode)
			}
			if rt.ensure != 0 || cap.calls != 0 {
				t.Fatalf("denied plan issued runtime or capture work: ensure=%d capture=%d mode=%s", rt.ensure, cap.calls, mode)
			}
		})
	}
}
