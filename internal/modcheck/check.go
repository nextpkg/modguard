// Package modcheck validates standalone Go module boundaries, architectural
// rules, and out-of-repo exportability using composable strictness levels and rules.
package modcheck

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"
	"golang.org/x/tools/go/packages"

	"github.com/nextpkg/modguard/internal/staging"
)

// Level controls which built-in rules modguard check enables.
type Level string

const (
	LevelRelaxed  Level = "relaxed"
	LevelStandard Level = "standard"
	LevelStrict   Level = "strict"
)

// ParseLevel parses a strictness level string. Empty defaults to standard.
func ParseLevel(s string) (Level, error) {
	switch Level(strings.ToLower(strings.TrimSpace(s))) {
	case LevelRelaxed:
		return LevelRelaxed, nil
	case "", LevelStandard:
		return LevelStandard, nil
	case LevelStrict:
		return LevelStrict, nil
	default:
		return "", fmt.Errorf("unknown level %q (use relaxed, standard, or strict)", s)
	}
}

func (l Level) atLeast(other Level) bool {
	rank := map[Level]int{LevelRelaxed: 1, LevelStandard: 2, LevelStrict: 3}
	return rank[l] >= rank[other]
}

// Pair represents a directional rule such as fromDir:toDir or dir:pkgPattern.
type Pair struct {
	Left  string
	Right string
}

// Options configures a module boundary check.
type Options struct {
	Dir                     string
	Level                   Level
	AllowImports            []string
	ForbidImports           []string
	ForbidTransitiveImports []string
	OnlyImportIn            map[string]string
	ForbidLayers            []Pair
	ForbidCalls             []string
	AllowEnv                []string
	ForbidEnv               bool
	AllowInternalIn         []string
	ExcludeDirTests         []Pair
	StdlibOnly              bool
	ForbidSubpkgOnlyDeps    bool
	CheckAPIHygiene         bool
	Modernize               bool
	SkipStandalone          bool
	NoTestCache             bool
	WithTools               bool
	AllTools                bool
	Security                bool
	GCISpec                 string
	StaticcheckSpec         string
	DeadcodeSpec            string
	GovulncheckSpec         string
	GosecSpec               string
}

// Result holds the checked module path and any reported violations.
type Result struct {
	ModulePath string
	Problems   []string
}

var trashPackageNames = map[string]bool{
	"util":    true,
	"utils":   true,
	"common":  true,
	"helper":  true,
	"helpers": true,
	"misc":    true,
	"shared":  true,
	"pkg":     true,
}

var validPkgNameRe = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

var forbiddenInitCalls = map[string]map[string]bool{
	"os":           {"Getenv": true, "LookupEnv": true, "Environ": true},
	"net":          {"Dial": true, "DialTimeout": true, "Listen": true},
	"net/http":     {"Get": true, "Post": true, "Head": true, "ListenAndServe": true},
	"database/sql": {"Open": true},
}

// Check runs all enabled rules for the standalone module at opts.Dir.
func Check(opts Options) (Result, error) {
	if opts.Level == "" {
		opts.Level = LevelStandard
	}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return Result{}, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return Result{}, err
	}
	modFilePath := filepath.Join(dir, "go.mod")
	rawMod, err := os.ReadFile(modFilePath)
	if err != nil {
		return Result{}, fmt.Errorf("read %s: %w", modFilePath, err)
	}
	mf, err := modfile.Parse(modFilePath, rawMod, nil)
	if err != nil {
		return Result{}, fmt.Errorf("parse %s: %w", modFilePath, err)
	}
	if mf.Module == nil || mf.Module.Mod.Path == "" {
		return Result{}, fmt.Errorf("%s: missing module declaration", modFilePath)
	}
	modPath := mf.Module.Mod.Path

	c := &checker{
		dir:      dir,
		modPath:  modPath,
		opts:     opts,
		allowEnv: toSet(opts.AllowEnv),
		forbCall: toSet(opts.ForbidCalls),
	}

	// Discover sibling/host modules in the enclosing repository.
	repo := findRepoRoot(dir)
	c.repoModules, err = discoverSiblingModules(repo, dir, modPath)
	if err != nil {
		return Result{}, err
	}

	// 1. Relaxed: forbid local replace directives in standalone go.mod.
	for _, r := range mf.Replace {
		if r.New.Version == "" {
			c.report("go.mod", 0, "mod/local-replace", fmt.Sprintf("standalone module go.mod must not use local replace %s => %s", r.Old.Path, r.New.Path))
		}
	}

	// 2. Standard+: forbid redundant top-level pkg/ directory (Go official layout).
	if opts.Level.atLeast(LevelStandard) && hasDir(dir, "pkg") {
		c.report("pkg", 0, "layout/no-pkg-dir", "avoid redundant top-level pkg/ directory; place public packages at semantic paths and private code under internal/")
	}

	// 3. Walk all files for symlinks, AST imports, layers, package naming, init() side effects, calls, and env reads.
	fset := token.NewFileSet()
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", ".deploy", "bin":
				return filepath.SkipDir
			}
			// Do not recurse into nested independent Go modules.
			if rel != "." {
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			c.report(rel, 0, "layout/symlink", "symlink cannot be verified as module-owned source")
			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			c.report(rel, 0, "syntax", err.Error())
			return nil
		}
		c.checkFile(fset, rel, f)
		return nil
	})
	if err != nil {
		return Result{}, err
	}

	// 4, 5, 6. Run independent read-only analyses concurrently:
	//   - Transitive & subpackage-only dependency rules (go list)
	//   - Type-checked public API leak & API hygiene rules (packages.Load)
	//   - Optional external and native tool checks (--with-tools, --modernize, etc.)
	needDeps := opts.StdlibOnly || len(opts.ForbidTransitiveImports) > 0 || opts.ForbidSubpkgOnlyDeps
	needTypes := opts.Level.atLeast(LevelStandard) || opts.CheckAPIHygiene
	toolTasks := c.externalToolTasks()

	var (
		wg      sync.WaitGroup
		depsErr error
		typeErr error
	)
	if needDeps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			depsErr = c.checkDependencyRules(mf)
		}()
	}
	if needTypes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pkgs, err := c.loadModulePackages()
			if err != nil {
				typeErr = err
				return
			}
			if opts.Level.atLeast(LevelStandard) {
				c.checkPublicAPILeaks(pkgs)
			}
			if opts.CheckAPIHygiene {
				c.checkAPIHygiene(pkgs)
			}
		}()
	}
	for _, task := range toolTasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task()
		}()
	}
	wg.Wait()
	if depsErr != nil {
		return Result{}, depsErr
	}
	if typeErr != nil {
		return Result{}, typeErr
	}

	// 7. Strict (or explicit --exclude-dir-test), unless --skip-standalone: out-of-repo standalone export verification.
	runStandalone := (opts.Level.atLeast(LevelStrict) || len(opts.ExcludeDirTests) > 0) && !opts.SkipStandalone
	if runStandalone && len(c.problems) == 0 {
		vetAlreadyRan := opts.WithTools || opts.AllTools
		if err := checkStandaloneModule(dir, repo, modPath, opts.ExcludeDirTests, opts.NoTestCache, vetAlreadyRan); err != nil {
			c.report(".", 0, "standalone/export", err.Error())
		}
	}

	slices.Sort(c.problems)
	return Result{
		ModulePath: modPath,
		Problems:   slices.Compact(c.problems),
	}, nil
}

type checker struct {
	dir         string
	modPath     string
	repoModules []string
	opts        Options
	allowEnv    map[string]bool
	forbCall    map[string]bool
	mu          sync.Mutex
	problems    []string
}

func (c *checker) report(rel string, line int, rule, msg string) {
	loc := filepath.ToSlash(rel)
	if line > 0 {
		loc = fmt.Sprintf("%s:%d", loc, line)
	}
	c.mu.Lock()
	c.problems = append(c.problems, fmt.Sprintf("%s [%s] %s", loc, rule, msg))
	c.mu.Unlock()
}

func (c *checker) checkFile(fset *token.FileSet, rel string, f *ast.File) {
	pkgDir := filepath.ToSlash(filepath.Dir(rel))
	isTest := strings.HasSuffix(rel, "_test.go")
	pkgName := f.Name.Name

	// Standard+: forbid trash package names, non-idiomatic package names, and dir/package mismatch.
	if c.opts.Level.atLeast(LevelStandard) && !isTest && pkgName != "main" {
		pkgLine := fset.Position(f.Name.Pos()).Line
		if trashPackageNames[pkgName] {
			c.report(rel, pkgLine, "layout/no-trash-pkg",
				fmt.Sprintf("avoid generic package name %q; name packages by responsibility", pkgName))
		} else if !validPkgNameRe.MatchString(pkgName) {
			c.report(rel, pkgLine, "layout/pkg-naming",
				fmt.Sprintf("package name %q must be lowercase ASCII letters/digits without underscores", pkgName))
		}
		if pkgDir != "." && !within(pkgDir, "testdata") {
			dirBase := filepath.Base(pkgDir)
			if pkgName != dirBase {
				c.report(rel, pkgLine, "layout/pkg-dir-match",
					fmt.Sprintf("package name %q does not match directory name %q", pkgName, dirBase))
			}
		}
	}

	// Map import aliases -> import path for init/env checks.
	importAlias := map[string]string{}
	for _, imp := range f.Imports {
		dep, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			c.report(rel, fset.Position(imp.Pos()).Line, "import/syntax", err.Error())
			continue
		}
		line := fset.Position(imp.Pos()).Line
		localName := filepath.Base(dep)
		if imp.Name != nil {
			localName = imp.Name.Name
		}
		importAlias[localName] = dep

		// Relaxed: no relative imports.
		if dep == "." || dep == ".." || strings.HasPrefix(dep, "./") || strings.HasPrefix(dep, "../") {
			c.report(rel, line, "import/relative", "relative package import is forbidden: "+dep)
			continue
		}

		// Relaxed: no importing sibling/host repo modules unless explicitly allowed.
		if !isTest && !within(dep, c.modPath) && !matchesAny(dep, c.opts.AllowImports) {
			for _, sibling := range c.repoModules {
				if within(dep, sibling) {
					c.report(rel, line, "import/cross-module", "module imports sibling/host package: "+dep)
					break
				}
			}
		}

		// Explicit forbidden imports (--forbid-import).
		if !isTest && matchesAny(dep, c.opts.ForbidImports) {
			c.report(rel, line, "import/forbidden", "forbidden import: "+dep)
		}

		// Explicit layer boundaries (--forbid-layer).
		for _, layer := range c.opts.ForbidLayers {
			if within(pkgDir, layer.Left) && within(dep, c.modPath+"/"+layer.Right) {
				c.report(rel, line, "layer/isolation",
					fmt.Sprintf("package in %s/ must not import %s/ (%s)", layer.Left, layer.Right, dep))
			}
		}

		// Explicit restricted external imports (--only-import-in).
		if !isTest {
			for pkgPrefix, allowedDir := range c.opts.OnlyImportIn {
				if matchesPrefix(dep, pkgPrefix) && !within(pkgDir, allowedDir) {
					c.report(rel, line, "import/restricted",
						fmt.Sprintf("import %s is only allowed under %s/", dep, allowedDir))
				}
			}
		}
	}

	if isTest {
		return
	}

	checkInit := c.opts.Level.atLeast(LevelStandard) && pkgName != "main"
	checkCalls := len(c.forbCall) > 0
	checkEnv := c.opts.ForbidEnv || len(c.allowEnv) > 0
	if !checkInit && !checkCalls && !checkEnv {
		return
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body == nil {
				continue
			}
			if checkInit && d.Recv == nil && d.Name.Name == "init" {
				c.checkInitNode(fset, rel, d.Body, importAlias)
			}
			if checkCalls || checkEnv {
				c.checkCallsAndEnv(fset, rel, d.Body, importAlias, checkCalls, checkEnv)
			}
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
					if checkInit {
						c.checkInitNode(fset, rel, val, importAlias)
					}
					if checkCalls || checkEnv {
						c.checkCallsAndEnv(fset, rel, val, importAlias, checkCalls, checkEnv)
					}
				}
			}
		}
	}
}

func (c *checker) checkCallsAndEnv(fset *token.FileSet, rel string, root ast.Node, aliases map[string]string, checkCalls, checkEnv bool) {
	ast.Inspect(root, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if checkCalls && c.forbCall[sel.Sel.Name] {
			c.report(rel, fset.Position(sel.Sel.Pos()).Line, "call/forbidden",
				fmt.Sprintf("forbidden direct call %s", sel.Sel.Name))
		}
		if checkEnv {
			c.checkEnvCall(fset, rel, call, sel, aliases)
		}
		return true
	})
}

func (c *checker) checkInitNode(fset *token.FileSet, rel string, root ast.Node, aliases map[string]string) {
	ast.Inspect(root, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		impPath := aliases[ident.Name]
		if funcs, ok := forbiddenInitCalls[impPath]; ok && funcs[sel.Sel.Name] {
			c.report(rel, fset.Position(call.Pos()).Line, "init/no-side-effects",
				fmt.Sprintf("package initialization in non-main package must not call %s.%s", filepath.Base(impPath), sel.Sel.Name))
		}
		return true
	})
}

func (c *checker) checkEnvCall(fset *token.FileSet, rel string, call *ast.CallExpr, sel *ast.SelectorExpr, aliases map[string]string) {
	ident, ok := sel.X.(*ast.Ident)
	if !ok || aliases[ident.Name] != "os" {
		return
	}
	line := fset.Position(call.Pos()).Line
	switch sel.Sel.Name {
	case "Environ":
		if c.opts.ForbidEnv {
			c.report(rel, line, "env/forbidden", "os.Environ() is forbidden by --forbid-env")
		} else {
			c.report(rel, line, "env/allowlist", "os.Environ() is forbidden when --allow-env is enforced")
		}
	case "Getenv", "LookupEnv":
		if c.opts.ForbidEnv {
			c.report(rel, line, "env/forbidden", "os."+sel.Sel.Name+" is forbidden by --forbid-env")
			return
		}
		if len(call.Args) != 1 {
			return
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			c.report(rel, line, "env/allowlist", "os."+sel.Sel.Name+" must use a string literal key in --allow-env")
			return
		}
		key, err := strconv.Unquote(lit.Value)
		if err != nil {
			return
		}
		if !c.allowEnv[key] {
			c.report(rel, line, "env/allowlist", fmt.Sprintf("environment variable %q is not in --allow-env", key))
		}
	}
}

func (c *checker) loadModulePackages() ([]*packages.Package, error) {
	cfg := &packages.Config{
		Dir:  c.dir,
		Mode: packages.LoadSyntax,
		Env:  append(os.Environ(), "GOWORK=off"),
	}
	return packages.Load(cfg, "./...")
}

func (c *checker) checkPublicAPILeaks(pkgs []*packages.Package) {
	for _, pkg := range pkgs {
		if pkg.IllTyped || pkg.Types == nil || pkg.Name == "main" {
			continue
		}
		if within(pkg.PkgPath, c.modPath+"/internal") {
			continue
		}
		relPkg := "."
		if pkg.PkgPath != c.modPath {
			relPkg = strings.TrimPrefix(pkg.PkgPath, c.modPath+"/")
		}
		if matchesAny(relPkg, c.opts.AllowInternalIn) {
			continue
		}
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			if !obj.Exported() {
				continue
			}
			if leak := findInternalType(obj.Type(), c.modPath, c.modPath+"/internal", make(map[types.Type]bool)); leak != "" {
				pos := pkg.Fset.Position(obj.Pos())
				rel, err := filepath.Rel(c.dir, pos.Filename)
				if err != nil {
					rel = pos.Filename
				}
				c.report(rel, pos.Line, "api/no-internal-leak", fmt.Sprintf("exported %s exposes internal type %s", name, leak))
			}
		}
	}
}

func findInternalType(t types.Type, modPath, internalPrefix string, seen map[types.Type]bool) string {
	if t == nil || seen[t] {
		return ""
	}
	seen[t] = true
	var next []types.Type
	switch x := t.(type) {
	case *types.Named:
		if obj := x.Obj(); obj.Pkg() != nil {
			pkgPath := obj.Pkg().Path()
			if within(pkgPath, internalPrefix) {
				return pkgPath + "." + obj.Name()
			}
			if within(pkgPath, modPath) {
				next = append(next, x.Underlying())
				mset := types.NewMethodSet(types.NewPointer(x))
				for i := 0; i < mset.Len(); i++ {
					m := mset.At(i).Obj()
					if m.Exported() {
						next = append(next, m.Type())
					}
				}
			}
		}
		for a := range x.TypeArgs().Types() {
			next = append(next, a)
		}
		for tp := range x.TypeParams().TypeParams() {
			next = append(next, tp.Constraint())
		}
	case *types.Alias:
		if obj := x.Obj(); obj.Pkg() != nil && within(obj.Pkg().Path(), internalPrefix) {
			return obj.Pkg().Path() + "." + obj.Name()
		}
		next = append(next, x.Rhs())
	case *types.TypeParam:
		next = append(next, x.Constraint())
	case *types.Union:
		for term := range x.Terms() {
			next = append(next, term.Type())
		}
	case *types.Pointer:
		next = append(next, x.Elem())
	case *types.Array:
		next = append(next, x.Elem())
	case *types.Slice:
		next = append(next, x.Elem())
	case *types.Chan:
		next = append(next, x.Elem())
	case *types.Map:
		next = append(next, x.Key(), x.Elem())
	case *types.Struct:
		for f := range x.Fields() {
			if f.Exported() {
				next = append(next, f.Type())
			}
		}
	case *types.Signature:
		for tp := range x.TypeParams().TypeParams() {
			next = append(next, tp.Constraint())
		}
		for v := range x.Params().Variables() {
			next = append(next, v.Type())
		}
		for v := range x.Results().Variables() {
			next = append(next, v.Type())
		}
	case *types.Interface:
		for i := 0; i < x.NumEmbeddeds(); i++ {
			next = append(next, x.EmbeddedType(i))
		}
		for m := range x.Methods() {
			if m.Exported() {
				next = append(next, m.Type())
			}
		}
	}
	for _, child := range next {
		if leak := findInternalType(child, modPath, internalPrefix, seen); leak != "" {
			return leak
		}
	}
	return ""
}

const (
	defaultGCISpec         = "github.com/daixiang0/gci@v0.13.7"
	defaultStaticcheckSpec = "honnef.co/go/tools/cmd/staticcheck@v0.8.2"
	defaultDeadcodeSpec    = "golang.org/x/tools/cmd/deadcode@v0.52.0"
	defaultGovulncheckSpec = "golang.org/x/vuln/cmd/govulncheck@v1.10.0"
	defaultGosecSpec       = "github.com/securego/gosec/v2/cmd/gosec@v2.30.0"
)

func (c *checker) externalToolTasks() []func() {
	var tasks []func()
	if c.opts.WithTools || c.opts.AllTools {
		tasks = append(tasks, func() {
			if out, err := runCmd(c.dir, "gofmt", "-l", "."); err != nil {
				c.report(".", 0, "tools/gofmt", err.Error())
			} else if trimmed := strings.TrimSpace(out); trimmed != "" {
				c.report(".", 0, "tools/gofmt", "unformatted Go files: "+strings.ReplaceAll(trimmed, "\n", ", "))
			}
		})
		tasks = append(tasks, func() {
			if _, err := runCmd(c.dir, "go", "vet", "./..."); err != nil {
				c.report(".", 0, "tools/vet", err.Error())
			}
		})
	}
	if c.opts.Modernize {
		tasks = append(tasks, func() {
			if out, err := runCmd(c.dir, "go", "fix", "-diff", "./..."); err != nil {
				c.report(".", 0, "tools/modernize", err.Error())
			} else if trimmed := strings.TrimSpace(out); trimmed != "" {
				c.report(".", 0, "tools/modernize", "suggested modernization fixes:\n"+trimmed)
			}
		})
	}
	if spec := resolveToolSpec(c.opts.GCISpec, c.opts.AllTools, defaultGCISpec); spec != "" {
		tasks = append(tasks, func() {
			if out, err := runToolSpec(c.dir, spec,
				"list", "--skip-generated", "--skip-vendor",
				"-s", "standard", "-s", "default", "-s", "prefix("+c.modPath+")", ".",
			); err != nil {
				c.report(".", 0, "tools/gci", err.Error())
			} else if trimmed := strings.TrimSpace(out); trimmed != "" {
				c.report(".", 0, "tools/gci", "ungrouped Go imports: "+strings.ReplaceAll(trimmed, "\n", ", "))
			}
		})
	}
	if spec := resolveToolSpec(c.opts.StaticcheckSpec, c.opts.AllTools, defaultStaticcheckSpec); spec != "" {
		tasks = append(tasks, func() {
			if _, err := runToolSpec(c.dir, spec, "-checks=all", "./..."); err != nil {
				c.report(".", 0, "tools/staticcheck", err.Error())
			}
		})
	}
	if spec := resolveToolSpec(c.opts.DeadcodeSpec, c.opts.AllTools, defaultDeadcodeSpec); spec != "" {
		tasks = append(tasks, func() {
			if out, err := runToolSpec(c.dir, spec, "./..."); err != nil {
				c.report(".", 0, "tools/deadcode", err.Error())
			} else if trimmed := strings.TrimSpace(out); trimmed != "" {
				c.report(".", 0, "tools/deadcode", "unreachable functions:\n"+trimmed)
			}
		})
	}
	if spec := resolveToolSpec(c.opts.GovulncheckSpec, c.opts.Security, defaultGovulncheckSpec); spec != "" {
		tasks = append(tasks, func() {
			if _, err := runToolSpec(c.dir, spec, "./..."); err != nil {
				c.report(".", 0, "security/govulncheck", err.Error())
			}
		})
	}
	if spec := resolveToolSpec(c.opts.GosecSpec, c.opts.Security, defaultGosecSpec); spec != "" {
		tasks = append(tasks, func() {
			if _, err := runToolSpec(c.dir, spec, "-quiet", "-exclude=G104", "./..."); err != nil {
				c.report(".", 0, "security/gosec", err.Error())
			}
		})
	}
	return tasks
}

// resolveToolSpec resolves an explicit tool spec or auto-enables it when enabled
// is true. "auto"/"default" uses the verified pinned go run spec so it always
// builds with the active Go toolchain (avoiding stale binaries on PATH).
func resolveToolSpec(spec string, enabled bool, fallbackSpec string) string {
	s := strings.TrimSpace(spec)
	if s == "" {
		if !enabled {
			return ""
		}
		return fallbackSpec
	}
	if strings.EqualFold(s, "auto") || strings.EqualFold(s, "default") {
		return fallbackSpec
	}
	return s
}

// runToolSpec runs either `go run <spec> <args...>` when spec contains '@'
// (versioned Go package spec), or executes spec directly as a binary path/name.
func runToolSpec(dir, spec string, args ...string) (string, error) {
	if strings.Contains(spec, "@") {
		goArgs := append([]string{"run", spec}, args...)
		return runCmd(dir, "go", goArgs...)
	}
	return runCmd(dir, spec, args...)
}

func hasDir(root, name string) bool {
	info, err := os.Stat(filepath.Join(root, name))
	return err == nil && info.IsDir()
}

var standaloneSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".deploy":      true,
	"bin":          true,
}

func standaloneTestArgs(noTestCache, vetOff bool, pattern string) []string {
	args := []string{"test", "-trimpath", "-mod=readonly"}
	if vetOff {
		args = append(args, "-vet=off")
	}
	if noTestCache {
		args = append(args, "-count=1")
	}
	return append(args, pattern)
}

func checkStandaloneModule(dir, repo, modPath string, excludeTests []Pair, noTestCache, vetAlreadyRan bool) error {
	cleanExcludes := make([]Pair, len(excludeTests))
	for i, pair := range excludeTests {
		relDir := filepath.Clean(filepath.FromSlash(pair.Left))
		if relDir == "." || !filepath.IsLocal(relDir) {
			return fmt.Errorf("invalid --exclude-dir-test directory %q: must be a relative path inside module", pair.Left)
		}
		cleanExcludes[i] = Pair{Left: relDir, Right: pair.Right}
	}

	stage, err := staging.Acquire("standalone", dir, repo)
	if err != nil {
		return err
	}
	defer stage.Close()

	dest := filepath.Join(stage.Path, "mod")
	syncOpts := staging.SyncOptions{
		SkipDirs:          standaloneSkipDirs,
		SkipNestedModules: true,
	}
	if err := staging.SyncTree(dir, dest, syncOpts); err != nil {
		return err
	}
	if _, err := runCmd(dest, "go", standaloneTestArgs(noTestCache, vetAlreadyRan, "./...")...); err != nil {
		return fmt.Errorf("standalone export of %s failed: %w", modPath, err)
	}
	if len(cleanExcludes) == 0 {
		return nil
	}
	if len(cleanExcludes) == 1 {
		relDir := cleanExcludes[0].Left
		pattern := cleanExcludes[0].Right
		if err := os.RemoveAll(filepath.Join(dest, relDir)); err != nil {
			return fmt.Errorf("standalone export without %s (%s) failed: %w", excludeTests[0].Left, pattern, err)
		}
		// Full standalone go test ./... above already ran vet on all remaining packages.
		if _, err := runCmd(dest, "go", standaloneTestArgs(noTestCache, true, pattern)...); err != nil {
			return fmt.Errorf("standalone export without %s (%s) failed: %w", excludeTests[0].Left, pattern, err)
		}
		return nil
	}

	errs := make([]error, len(cleanExcludes))
	sem := make(chan struct{}, min(len(cleanExcludes), max(1, runtime.GOMAXPROCS(0))))
	var wg sync.WaitGroup
	for i, pair := range cleanExcludes {
		wg.Add(1)
		go func(idx int, origLeft, relDir, pattern string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			subStage, err := staging.Acquire("exclude", dir+"\x00"+relDir, repo)
			if err != nil {
				errs[idx] = fmt.Errorf("standalone export without %s (%s) failed: %w", origLeft, pattern, err)
				return
			}
			defer subStage.Close()

			subDest := filepath.Join(subStage.Path, "mod")
			subOpts := syncOpts
			subOpts.SkipRel = relDir
			if err := staging.SyncTree(dir, subDest, subOpts); err != nil {
				errs[idx] = fmt.Errorf("standalone export without %s (%s) failed: %w", origLeft, pattern, err)
				return
			}
			if _, err := runCmd(subDest, "go", standaloneTestArgs(noTestCache, true, pattern)...); err != nil {
				errs[idx] = fmt.Errorf("standalone export without %s (%s) failed: %w", origLeft, pattern, err)
			}
		}(i, excludeTests[i].Left, pair.Left, pair.Right)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func discoverSiblingModules(repo, selfDir, selfMod string) ([]string, error) {
	var mods []string
	err := filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "go.mod" {
			return nil
		}
		modDir := filepath.Dir(path)
		if modDir == selfDir {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name := modfile.ModulePath(data)
		if name != "" && name != selfMod {
			mods = append(mods, name)
		}
		return nil
	})
	return mods, err
}

func findRepoRoot(dir string) string {
	for p := dir; ; p = filepath.Dir(p) {
		if _, err := os.Stat(filepath.Join(p, ".git")); err == nil {
			return p
		}
		if filepath.Dir(p) == p {
			return dir
		}
	}
}

func runCmd(dir, bin string, args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("%s %s: %w\n%s%s", bin, strings.Join(args, " "), err, out, exit.Stderr)
		}
		return "", err
	}
	return string(out), nil
}

func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+"/")
}

func matchesPrefix(dep, prefix string) bool {
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(dep, prefix)
	}
	return within(dep, prefix)
}

func matchesAny(dep string, prefixes []string) bool {
	for _, p := range prefixes {
		if matchesPrefix(dep, p) {
			return true
		}
	}
	return false
}

func toSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		m[it] = true
	}
	return m
}
