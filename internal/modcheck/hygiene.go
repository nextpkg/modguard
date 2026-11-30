package modcheck

import (
	"fmt"
	"go/ast"
	"go/constant"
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
	referenced := make(map[objKey]bool)
	iotaZero := make(map[objKey]bool)

	for _, pkg := range pkgs {
		if pkg.IllTyped || pkg.Types == nil || pkg.TypesInfo == nil {
			continue
		}
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				collectIotaZeroConsts(pkg, decl, iotaZero)
				ignoreEnumType := stringMethodReceiver(pkg, decl)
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
						if cn, ok := obj.(*types.Const); ok && types.Identical(cn.Type(), ignoreEnumType) {
							return true
						}
					}
					if k, ok := makeObjKey(obj); ok {
						referenced[k] = true
					}
					return true
				})
			}
		}
	}

	errIface := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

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
					if !referenced[k] {
						rel, line := objRelPos(c.dir, pkg.Fset, sym.Pos())
						c.report(rel, line, "api/unused-sentinel",
							fmt.Sprintf("exported sentinel error %s is never referenced in non-test production code", sym.Name()))
					}
				}
			case *types.Const:
				named, ok := sym.Type().(*types.Named)
				if !ok || named.Obj() == nil || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != pkg.PkgPath {
					continue
				}
				basic, ok := named.Underlying().(*types.Basic)
				if !ok || (basic.Info()&(types.IsInteger|types.IsString)) == 0 {
					continue
				}
				if iotaZero[k] {
					continue
				}
				if !referenced[k] {
					rel, line := objRelPos(c.dir, pkg.Fset, sym.Pos())
					c.report(rel, line, "api/unused-sentinel",
						fmt.Sprintf("exported enum constant %s (%s) is never referenced in non-test production code", sym.Name(), named.Obj().Name()))
				}
			}
		}
	}
}

func collectIotaZeroConsts(pkg *packages.Package, decl ast.Decl, out map[objKey]bool) {
	gd, ok := decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.CONST {
		return
	}
	iotaObj := types.Universe.Lookup("iota")
	usesIota := false
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, val := range vs.Values {
			ast.Inspect(val, func(n ast.Node) bool {
				ident, ok := n.(*ast.Ident)
				if ok && ident.Name == "iota" && pkg.TypesInfo.Uses[ident] == iotaObj {
					usesIota = true
					return false
				}
				return !usesIota
			})
		}
	}
	if !usesIota {
		return
	}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, ident := range vs.Names {
			cn, ok := pkg.TypesInfo.Defs[ident].(*types.Const)
			if !ok || cn.Val() == nil {
				continue
			}
			if cn.Val().Kind() == constant.Int && constant.Sign(cn.Val()) == 0 {
				if k, ok := makeObjKey(cn); ok {
					out[k] = true
				}
			}
		}
	}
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
	named, _ := recvType.(*types.Named)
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
				call := extractSingleForwardCall(fn)
				if call == nil {
					continue
				}
				calleeIdent, typeArgs := splitCalleeExpr(call.Fun)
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
				if !forwardsIdenticalTypeParams(pkg, fnSig, typeArgs) {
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

func splitCalleeExpr(fun ast.Expr) (*ast.Ident, []ast.Expr) {
	switch x := fun.(type) {
	case *ast.Ident:
		return x, nil
	case *ast.IndexExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			return id, []ast.Expr{x.Index}
		}
	case *ast.IndexListExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			return id, x.Indices
		}
	}
	return nil, nil
}

func forwardsIdenticalTypeParams(pkg *packages.Package, fnSig *types.Signature, typeArgs []ast.Expr) bool {
	tps := fnSig.TypeParams()
	if tps.Len() == 0 {
		return len(typeArgs) == 0
	}
	if len(typeArgs) == 0 {
		// Implicit type argument inference is only identical if types match.
		return true
	}
	if len(typeArgs) != tps.Len() {
		return false
	}
	for i, arg := range typeArgs {
		id, ok := arg.(*ast.Ident)
		if !ok || pkg.TypesInfo.Uses[id] != tps.At(i).Obj() {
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
