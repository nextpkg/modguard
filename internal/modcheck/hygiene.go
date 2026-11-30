package modcheck

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"
)

type objKey struct {
	pkgPath string
	name    string
}

func makeObjKey(obj types.Object) (objKey, bool) {
	if obj == nil || obj.Pkg() == nil {
		return objKey{}, false
	}
	return objKey{pkgPath: obj.Pkg().Path(), name: obj.Name()}, true
}

func (c *checker) checkAPIHygiene(pkgs []*packages.Package) {
	c.checkUnusedSentinels(pkgs)
	c.checkRedundantAliases(pkgs)
}

func (c *checker) checkUnusedSentinels(pkgs []*packages.Package) {
	errIface := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

	referenced := make(map[objKey]bool)
	reexportedVars := make(map[objKey]objKey)
	reexportedConsts := make(map[objKey]objKey)
	ignoredSamePkg := make(map[string]map[string]bool)
	ignoredSelectorIdents := make(map[string]bool)

	for _, pkg := range pkgs {
		if pkg.IllTyped || pkg.Types == nil || pkg.TypesInfo == nil {
			continue
		}
		scanIgnoredBuildTagFiles(pkg, ignoredSamePkg, ignoredSelectorIdents)

		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.GenDecl:
					switch d.Tok {
					case token.CONST:
						recordConstDeclRefs(pkg, d, referenced, reexportedConsts)
					case token.VAR:
						recordVarDeclRefs(pkg, d, errIface, referenced, reexportedVars)
					default:
						recordDeclRefs(pkg, d, nil, referenced)
					}
				default:
					ignoreEnumType := stringMethodReceiver(pkg, decl)
					recordDeclRefs(pkg, decl, ignoreEnumType, referenced)
				}
			}
		}
	}

	isDirectProdUse := func(k objKey) bool {
		if referenced[k] || ignoredSelectorIdents[k.name] {
			return true
		}
		if samePkg := ignoredSamePkg[k.pkgPath]; samePkg != nil && samePkg[k.name] {
			return true
		}
		return false
	}

	// Propagate production usage backward across cross-package re-exports:
	// if `pkg.Alias` re-exports `otherpkg.Target` and `pkg.Alias` is used in
	// non-test production code, `otherpkg.Target` is actively used as well.
	propagateReexportUses(reexportedConsts, isDirectProdUse, referenced)
	propagateReexportUses(reexportedVars, isDirectProdUse, referenced)

	isUsedInProd := isDirectProdUse

	// Track which package-local enum types have at least one constant referenced
	// in non-test production code. Pure wire/DTO/protocol enums with zero
	// in-module references are skipped to avoid false positives, while partial
	// zombie enums (some members produced, others dead) are flagged.
	enumTypeHasProdUse := make(map[objKey]bool)
	for _, pkg := range pkgs {
		if pkg.IllTyped || pkg.Types == nil {
			continue
		}
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			cn, ok := scope.Lookup(name).(*types.Const)
			if !ok {
				continue
			}
			named, ok := localEnumNamedType(cn, pkg.PkgPath)
			if !ok {
				continue
			}
			k, ok := makeObjKey(cn)
			if !ok {
				continue
			}
			if isUsedInProd(k) {
				if tk, ok := makeObjKey(named.Obj()); ok {
					enumTypeHasProdUse[tk] = true
				}
			}
		}
	}

	for _, pkg := range pkgs {
		if pkg.IllTyped || pkg.Types == nil {
			continue
		}
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			if !obj.Exported() {
				continue
			}
			k, ok := makeObjKey(obj)
			if !ok {
				continue
			}
			switch sym := obj.(type) {
			case *types.Var:
				if strings.HasPrefix(sym.Name(), "Err") && types.Implements(sym.Type(), errIface) {
					if !isUsedInProd(k) && !isValidReexport(k, c.modPath, reexportedVars, isUsedInProd) {
						rel, line := objRelPos(c.dir, pkg.Fset, sym.Pos())
						c.report(rel, line, "api/unused-sentinel",
							fmt.Sprintf("exported sentinel error %s is never referenced in non-test production code", sym.Name()))
					}
				}
			case *types.Const:
				named, ok := localEnumNamedType(sym, pkg.PkgPath)
				if !ok {
					continue
				}
				if isZeroEnumConst(sym) {
					continue
				}
				tk, ok := makeObjKey(named.Obj())
				if !ok || !enumTypeHasProdUse[tk] {
					continue
				}
				if !isUsedInProd(k) && !isValidReexport(k, c.modPath, reexportedConsts, isUsedInProd) {
					rel, line := objRelPos(c.dir, pkg.Fset, sym.Pos())
					c.report(rel, line, "api/unused-sentinel",
						fmt.Sprintf("exported enum constant %s (%s) is never referenced in non-test production code", sym.Name(), named.Obj().Name()))
				}
			}
		}
	}
}

func localEnumNamedType(cn *types.Const, pkgPath string) (*types.Named, bool) {
	named, ok := types.Unalias(cn.Type()).(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != pkgPath {
		return nil, false
	}
	basic, ok := named.Underlying().(*types.Basic)
	if !ok || (basic.Info()&(types.IsInteger|types.IsString)) == 0 {
		return nil, false
	}
	return named, true
}

func isZeroEnumConst(cn *types.Const) bool {
	if cn.Val() == nil {
		return false
	}
	switch cn.Val().Kind() {
	case constant.Int:
		return constant.Sign(cn.Val()) == 0
	case constant.String:
		return constant.StringVal(cn.Val()) == ""
	}
	return false
}

func propagateReexportUses(reexports map[objKey]objKey, isUsed func(objKey) bool, referenced map[objKey]bool) {
	for alias := range reexports {
		if !isUsed(alias) {
			continue
		}
		seen := map[objKey]bool{alias: true}
		cur := alias
		for {
			target, ok := reexports[cur]
			if !ok {
				break
			}
			referenced[target] = true
			if seen[target] {
				break
			}
			seen[target] = true
			cur = target
		}
	}
}

func isValidReexport(start objKey, modPath string, reexportedFrom map[objKey]objKey, isUsed func(objKey) bool) bool {
	seen := map[objKey]bool{start: true}
	cur := start
	for {
		target, ok := reexportedFrom[cur]
		if !ok {
			return false
		}
		if !within(target.pkgPath, modPath) {
			return true
		}
		if isUsed(target) {
			return true
		}
		if seen[target] {
			return false
		}
		seen[target] = true
		cur = target
	}
}

func recordDeclRefs(pkg *packages.Package, decl ast.Decl, ignoreEnumType *types.Named, referenced map[objKey]bool) {
	ast.Inspect(decl, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := pkg.TypesInfo.Uses[ident]
		if obj == nil {
			return true
		}
		if ignoreEnumType != nil {
			if cn, ok := obj.(*types.Const); ok && types.Identical(types.Unalias(cn.Type()), ignoreEnumType) {
				return true
			}
		}
		if k, ok := makeObjKey(obj); ok {
			referenced[k] = true
		}
		return true
	})
}

// recordConstDeclRefs records references inside a `const` declaration, tracks
// direct cross-package constant re-exports (`const Alias = otherpkg.Target`),
// and excludes intra-package same-type enum constant references on the RHS
// (e.g. `B Mode = A + 1`) so defining derived constants does not falsely count
// as executable production usage.
func recordConstDeclRefs(pkg *packages.Package, gd *ast.GenDecl, referenced map[objKey]bool, reexportedConsts map[objKey]objKey) {
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, val := range vs.Values {
			var lhsConst *types.Const
			var lhsType types.Type
			if i < len(vs.Names) {
				if def, ok := pkg.TypesInfo.Defs[vs.Names[i]].(*types.Const); ok {
					lhsConst = def
					lhsType = types.Unalias(def.Type())
				}
			}
			if lhsConst != nil {
				if sel, ok := val.(*ast.SelectorExpr); ok {
					if rhsConst, ok := pkg.TypesInfo.Uses[sel.Sel].(*types.Const); ok &&
						rhsConst.Pkg() != nil &&
						rhsConst.Pkg().Path() != pkg.PkgPath {
						lk, okL := makeObjKey(lhsConst)
						rk, okR := makeObjKey(rhsConst)
						if okL && okR {
							reexportedConsts[lk] = rk
							continue
						}
					}
				}
			}
			ast.Inspect(val, func(n ast.Node) bool {
				ident, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				obj := pkg.TypesInfo.Uses[ident]
				if obj == nil {
					return true
				}
				if cn, ok := obj.(*types.Const); ok && lhsType != nil && types.Identical(types.Unalias(cn.Type()), lhsType) {
					return true
				}
				if k, ok := makeObjKey(obj); ok {
					referenced[k] = true
				}
				return true
			})
		}
	}
}

// recordVarDeclRefs records references inside a `var` declaration and detects
// direct cross-package sentinel error re-exports (`var ErrX = otherpkg.ErrY`)
// without counting the re-export RHS itself as executable production usage.
func recordVarDeclRefs(pkg *packages.Package, gd *ast.GenDecl, errIface *types.Interface, referenced map[objKey]bool, reexportedFrom map[objKey]objKey) {
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, val := range vs.Values {
			if i < len(vs.Names) {
				if lhs, ok := pkg.TypesInfo.Defs[vs.Names[i]].(*types.Var); ok &&
					lhs.Exported() &&
					strings.HasPrefix(lhs.Name(), "Err") &&
					types.Implements(lhs.Type(), errIface) {
					if sel, ok := val.(*ast.SelectorExpr); ok {
						if rhsVar, ok := pkg.TypesInfo.Uses[sel.Sel].(*types.Var); ok &&
							rhsVar.Pkg() != nil &&
							rhsVar.Pkg().Path() != pkg.PkgPath &&
							types.Implements(rhsVar.Type(), errIface) {
							lk, okL := makeObjKey(lhs)
							rk, okR := makeObjKey(rhsVar)
							if okL && okR {
								reexportedFrom[lk] = rk
								continue
							}
						}
					}
				}
			}
			ast.Inspect(val, func(n ast.Node) bool {
				ident, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if obj := pkg.TypesInfo.Uses[ident]; obj != nil {
					if k, ok := makeObjKey(obj); ok {
						referenced[k] = true
					}
				}
				return true
			})
		}
	}
}

// scanIgnoredBuildTagFiles parses non-test .go files excluded by build tags
// (e.g. //go:build linux on macOS) and collects identifier occurrences in
// executable code so platform-specific sentinel/enum usage is not flagged.
func scanIgnoredBuildTagFiles(pkg *packages.Package, samePkg map[string]map[string]bool, selectorIdents map[string]bool) {
	fset := token.NewFileSet()
	for _, filename := range pkg.IgnoredFiles {
		if filepath.Ext(filename) != ".go" || strings.HasSuffix(filename, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filename, nil, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body == nil || isASTStringMethod(d) {
					continue
				}
				collectIgnoredIdents(d.Body, pkg.PkgPath, samePkg, selectorIdents)
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, val := range vs.Values {
						collectIgnoredIdents(val, pkg.PkgPath, samePkg, selectorIdents)
					}
				}
			}
		}
	}
}

func isASTStringMethod(fn *ast.FuncDecl) bool {
	if fn.Recv == nil || fn.Name.Name != "String" {
		return false
	}
	if fn.Type.Params != nil && len(fn.Type.Params.List) != 0 {
		return false
	}
	if fn.Type.Results == nil || len(fn.Type.Results.List) != 1 {
		return false
	}
	res := fn.Type.Results.List[0]
	if len(res.Names) > 1 {
		return false
	}
	id, ok := res.Type.(*ast.Ident)
	return ok && id.Name == "string"
}

func collectIgnoredIdents(root ast.Node, pkgPath string, samePkg map[string]map[string]bool, selectorIdents map[string]bool) {
	ast.Inspect(root, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if x.Sel != nil {
				selectorIdents[x.Sel.Name] = true
			}
			// Continue inspecting X (e.g. ErrFoo.Error() or nested selectors).
			collectIgnoredIdents(x.X, pkgPath, samePkg, selectorIdents)
			return false
		case *ast.Ident:
			if samePkg[pkgPath] == nil {
				samePkg[pkgPath] = make(map[string]bool)
			}
			samePkg[pkgPath][x.Name] = true
		}
		return true
	})
}

// stringMethodReceiver returns the receiver's *types.Named type if decl is a
// `String() string` method on a named type (value or pointer receiver).
func stringMethodReceiver(pkg *packages.Package, decl ast.Decl) *types.Named {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok || fn.Recv == nil || fn.Name.Name != "String" {
		return nil
	}
	fnObj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func)
	if !ok {
		return nil
	}
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok || sig.Recv() == nil || sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return nil
	}
	resBasic, ok := sig.Results().At(0).Type().(*types.Basic)
	if !ok || resBasic.Kind() != types.String {
		return nil
	}
	recvType := sig.Recv().Type()
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = ptr.Elem()
	}
	named, _ := types.Unalias(recvType).(*types.Named)
	return named
}

func (c *checker) checkRedundantAliases(pkgs []*packages.Package) {
	for _, pkg := range pkgs {
		if pkg.IllTyped || pkg.Types == nil || pkg.TypesInfo == nil {
			continue
		}
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || !fn.Name.IsExported() || fn.Body == nil || len(fn.Body.List) != 1 {
					continue
				}
				if isDeprecatedDoc(fn.Doc) {
					continue
				}
				call := extractSingleForwardCall(fn)
				if call == nil {
					continue
				}
				calleeIdent := extractCalleeIdent(call.Fun)
				if calleeIdent == nil {
					continue
				}
				fnObj, ok := pkg.TypesInfo.Defs[fn.Name].(*types.Func)
				if !ok {
					continue
				}
				calleeObj, ok := pkg.TypesInfo.Uses[calleeIdent].(*types.Func)
				if !ok || calleeObj == fnObj || !calleeObj.Exported() || calleeObj.Pkg() != pkg.Types {
					continue
				}
				fnSig, ok1 := fnObj.Type().(*types.Signature)
				calleeSig, ok2 := calleeObj.Type().(*types.Signature)
				if !ok1 || !ok2 || calleeSig.Recv() != nil {
					continue
				}
				if !types.Identical(fnSig, calleeSig) {
					continue
				}
				if !forwardsIdenticalTypeParams(pkg, fnSig, calleeIdent) {
					continue
				}
				if !forwardsIdenticalParams(pkg, fn, fnSig, call) {
					continue
				}
				rel, line := objRelPos(c.dir, pkg.Fset, fn.Name.Pos())
				c.report(rel, line, "api/redundant-alias",
					fmt.Sprintf("exported function %s is a redundant alias of %s", fn.Name.Name, calleeObj.Name()))
			}
		}
	}
}

func isDeprecatedDoc(doc *ast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	for line := range strings.SplitSeq(doc.Text(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Deprecated:") {
			return true
		}
	}
	return false
}

func extractSingleForwardCall(fn *ast.FuncDecl) *ast.CallExpr {
	hasResults := fn.Type.Results != nil && len(fn.Type.Results.List) > 0
	if hasResults {
		ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			return nil
		}
		call, _ := ret.Results[0].(*ast.CallExpr)
		return call
	}
	es, ok := fn.Body.List[0].(*ast.ExprStmt)
	if !ok {
		return nil
	}
	call, _ := es.X.(*ast.CallExpr)
	return call
}

func extractCalleeIdent(fun ast.Expr) *ast.Ident {
	switch x := fun.(type) {
	case *ast.Ident:
		return x
	case *ast.IndexExpr:
		id, _ := x.X.(*ast.Ident)
		return id
	case *ast.IndexListExpr:
		id, _ := x.X.(*ast.Ident)
		return id
	}
	return nil
}

func forwardsIdenticalTypeParams(pkg *packages.Package, fnSig *types.Signature, calleeIdent *ast.Ident) bool {
	tps := fnSig.TypeParams()
	if tps.Len() == 0 {
		return true
	}
	inst, ok := pkg.TypesInfo.Instances[calleeIdent]
	if !ok || inst.TypeArgs == nil || inst.TypeArgs.Len() != tps.Len() {
		return false
	}
	for i := range tps.Len() {
		if !types.Identical(inst.TypeArgs.At(i), tps.At(i)) {
			return false
		}
	}
	return true
}

func forwardsIdenticalParams(pkg *packages.Package, fn *ast.FuncDecl, fnSig *types.Signature, call *ast.CallExpr) bool {
	var paramObjs []*types.Var
	if fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			if len(field.Names) == 0 {
				return false
			}
			for _, nameIdent := range field.Names {
				if nameIdent.Name == "_" {
					return false
				}
				v, ok := pkg.TypesInfo.Defs[nameIdent].(*types.Var)
				if !ok {
					return false
				}
				paramObjs = append(paramObjs, v)
			}
		}
	}
	if len(call.Args) != len(paramObjs) {
		return false
	}
	if fnSig.Variadic() != call.Ellipsis.IsValid() {
		return false
	}
	for i, arg := range call.Args {
		argIdent, ok := arg.(*ast.Ident)
		if !ok || pkg.TypesInfo.Uses[argIdent] != paramObjs[i] {
			return false
		}
	}
	return true
}

func objRelPos(modDir string, fset *token.FileSet, pos token.Pos) (string, int) {
	p := fset.Position(pos)
	rel, err := filepath.Rel(modDir, p.Filename)
	if err != nil {
		rel = p.Filename
	}
	return filepath.ToSlash(rel), p.Line
}
