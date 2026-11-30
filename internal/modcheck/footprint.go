package modcheck

import (
	"bufio"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
)

// FootprintOptions configures binary footprint analysis for a Go module.
type FootprintOptions struct {
	Dir   string
	Pkg   string
	MaxMB float64
	Top   int
}

// PackageFootprint summarizes the symbol bytes attributed to a single Go package.
type PackageFootprint struct {
	Package string
	Bytes   int64
}

// FootprintResult holds the measured binary footprint and package attribution.
type FootprintResult struct {
	ModulePath        string
	TargetPackage     string
	IsMain            bool
	StrippedBytes     int64
	StrippedMiB       float64
	MaxMB             float64
	BudgetExceeded    bool
	TotalSymbolBytes  int64
	TopPackages       []PackageFootprint
	HeavyweightStdlib []string
}

var notableHeavyStdlib = []string{
	"crypto/tls",
	"database/sql",
	"html/template",
	"net/http",
	"net/rpc",
	"text/template",
}

// linkerAggregateSymbols are whole-binary section markers under the runtime
// namespace that should not be attributed to the runtime package's own code/data.
var linkerAggregateSymbols = map[string]bool{
	"runtime.bss":             true,
	"runtime.data":            true,
	"runtime.ebss":            true,
	"runtime.edata":           true,
	"runtime.enoptrbss":       true,
	"runtime.enoptrdata":      true,
	"runtime.epclntab":        true,
	"runtime.esymtab":         true,
	"runtime.etext":           true,
	"runtime.etypes":          true,
	"runtime.findfunctab":     true,
	"runtime.firstmoduledata": true,
	"runtime.gcbss":           true,
	"runtime.gcdata":          true,
	"runtime.noptrbss":        true,
	"runtime.noptrdata":       true,
	"runtime.pclntab":         true,
	"runtime.rodata":          true,
	"runtime.symtab":          true,
	"runtime.text":            true,
	"runtime.types":           true,
}

// Footprint builds the target Go package (or a minimal synthetic external main
// wrapper for library packages), measures its stripped binary size, attributes
// top contributing packages via `go tool nm -size`, and highlights notable
// heavyweight stdlib pull-ins for libraries.
func Footprint(opts FootprintOptions) (FootprintResult, error) {
	if opts.MaxMB < 0 {
		return FootprintResult{}, fmt.Errorf("invalid --max-mb %.2f: must be >= 0", opts.MaxMB)
	}
	if opts.Top < 0 {
		return FootprintResult{}, fmt.Errorf("invalid --top %d: must be >= 0", opts.Top)
	}
	if opts.Dir == "" {
		opts.Dir = "."
	}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return FootprintResult{}, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return FootprintResult{}, err
	}
	modFilePath := filepath.Join(dir, "go.mod")
	rawMod, err := os.ReadFile(modFilePath)
	if err != nil {
		return FootprintResult{}, fmt.Errorf("read %s: %w", modFilePath, err)
	}
	mf, err := modfile.Parse(modFilePath, rawMod, nil)
	if err != nil {
		return FootprintResult{}, fmt.Errorf("parse %s: %w", modFilePath, err)
	}
	if mf.Module == nil || mf.Module.Mod.Path == "" {
		return FootprintResult{}, fmt.Errorf("%s: missing module declaration", modFilePath)
	}
	modPath := mf.Module.Mod.Path

	target, err := resolveFootprintTarget(dir, opts.Pkg)
	if err != nil {
		return FootprintResult{}, err
	}

	tmpDir, err := os.MkdirTemp("", "modguard-footprint-")
	if err != nil {
		return FootprintResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	strippedBin := filepath.Join(tmpDir, "target-stripped")
	symBin := filepath.Join(tmpDir, "target-syms")

	buildDir := dir
	buildPkg := target.ImportPath
	isMain := target.Name == "main"

	if !isMain {
		synthDir := filepath.Join(tmpDir, "harness")
		if err := createSyntheticMain(synthDir, dir, mf, target); err != nil {
			return FootprintResult{}, err
		}
		buildDir = synthDir
		buildPkg = "."
	}

	if _, err := runFootprintCmd(buildDir, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", strippedBin, buildPkg); err != nil {
		return FootprintResult{}, fmt.Errorf("build stripped binary: %w", err)
	}
	info, err := os.Stat(strippedBin)
	if err != nil {
		return FootprintResult{}, err
	}
	strippedBytes := info.Size()
	strippedMiB := float64(strippedBytes) / (1024 * 1024)

	if _, err := runFootprintCmd(buildDir, "go", "build", "-trimpath", "-o", symBin, buildPkg); err != nil {
		return FootprintResult{}, fmt.Errorf("build symbol binary: %w", err)
	}
	nmOut, err := runFootprintCmd(buildDir, "go", "tool", "nm", "-size", symBin)
	if err != nil {
		return FootprintResult{}, fmt.Errorf("go tool nm -size: %w", err)
	}

	topPkgs, totalSymBytes := aggregateNMByPackage(nmOut, opts.Top)

	var heavy []string
	if !isMain {
		heavy = findHeavyweightStdlib(target.Imports, target.Deps)
	}

	res := FootprintResult{
		ModulePath:        modPath,
		TargetPackage:     target.ImportPath,
		IsMain:            isMain,
		StrippedBytes:     strippedBytes,
		StrippedMiB:       strippedMiB,
		MaxMB:             opts.MaxMB,
		BudgetExceeded:    opts.MaxMB > 0 && strippedMiB > opts.MaxMB,
		TotalSymbolBytes:  totalSymBytes,
		TopPackages:       topPkgs,
		HeavyweightStdlib: heavy,
	}
	return res, nil
}

// FormatFootprint writes a concise, human-readable footprint report to w.
func FormatFootprint(w io.Writer, res FootprintResult) {
	kind := "library, synthetic main"
	if res.IsMain {
		kind = "main"
	}
	fmt.Fprintf(w, "modguard footprint: %s (%s)\n", res.TargetPackage, kind)
	fmt.Fprintf(w, "  Stripped size:      %.2f MiB (%d bytes)\n", res.StrippedMiB, res.StrippedBytes)
	if res.MaxMB > 0 {
		status := "PASS"
		if res.BudgetExceeded {
			status = "EXCEEDED"
		}
		fmt.Fprintf(w, "  Budget (--max-mb):  %.2f MiB (%s)\n", res.MaxMB, status)
	}
	if len(res.HeavyweightStdlib) > 0 {
		fmt.Fprintf(w, "  Heavyweight stdlib: %s\n", strings.Join(res.HeavyweightStdlib, ", "))
	}
	if len(res.TopPackages) > 0 {
		fmt.Fprintf(w, "  Top %d packages (attributed symbol size: %.2f MiB):\n",
			len(res.TopPackages), float64(res.TotalSymbolBytes)/(1024*1024))
		for i, entry := range res.TopPackages {
			pct := 0.0
			if res.TotalSymbolBytes > 0 {
				pct = float64(entry.Bytes) * 100 / float64(res.TotalSymbolBytes)
			}
			fmt.Fprintf(w, "    %2d. %-42s %8.1f KiB (%4.1f%%)\n",
				i+1, entry.Package, float64(entry.Bytes)/1024, pct)
		}
	}
}

func resolveFootprintTarget(dir, pkgPattern string) (*listPackage, error) {
	pattern := strings.TrimSpace(pkgPattern)
	autoSelect := pattern == "" || pattern == "."
	if pattern == "" {
		pattern = "."
	}

	out, err := runFootprintCmd(dir, "go", "list", "-e", "-json", pattern)
	if err == nil {
		pkgs, decErr := decodeListPackages(out)
		if decErr != nil {
			return nil, decErr
		}
		var valid []*listPackage
		for _, p := range pkgs {
			if p.hasNonTestFiles() {
				valid = append(valid, p)
			}
		}
		slices.SortFunc(valid, func(a, b *listPackage) int {
			return strings.Compare(a.ImportPath, b.ImportPath)
		})
		if len(valid) == 1 {
			return valid[0], nil
		}
		if len(valid) > 1 {
			return nil, fmt.Errorf("pattern %q matched %d packages; specify a single package with --pkg", pattern, len(valid))
		}
	}

	if autoSelect && hasDir(dir, "cmd") {
		cmdOut, cmdErr := runFootprintCmd(dir, "go", "list", "-e", "-json", "./cmd/...")
		if cmdErr == nil {
			pkgs, decErr := decodeListPackages(cmdOut)
			if decErr != nil {
				return nil, decErr
			}
			var mains []*listPackage
			for _, p := range pkgs {
				if p.Name == "main" && p.hasNonTestFiles() {
					mains = append(mains, p)
				}
			}
			slices.SortFunc(mains, func(a, b *listPackage) int {
				return strings.Compare(a.ImportPath, b.ImportPath)
			})
			if len(mains) > 0 {
				return mains[0], nil
			}
		}
	}

	return nil, fmt.Errorf("no buildable non-test Go package found for %q (specify a target package with --pkg)", pattern)
}

func createSyntheticMain(synthDir, modDir string, mf *modfile.File, target *listPackage) error {
	if err := os.MkdirAll(synthDir, 0755); err != nil {
		return err
	}

	goVer := "1.27.4"
	if mf.Go != nil && mf.Go.Version != "" {
		goVer = mf.Go.Version
	}
	modPath := mf.Module.Mod.Path

	var gm strings.Builder
	fmt.Fprintf(&gm, "module example.invalid/modguardfootprint\n\ngo %s\n\n", goVer)
	fmt.Fprintf(&gm, "require %s v0.0.0\n", modPath)
	for _, req := range mf.Require {
		if req.Mod.Path == modPath {
			continue
		}
		if req.Indirect {
			fmt.Fprintf(&gm, "require %s %s // indirect\n", req.Mod.Path, req.Mod.Version)
		} else {
			fmt.Fprintf(&gm, "require %s %s\n", req.Mod.Path, req.Mod.Version)
		}
	}
	fmt.Fprintf(&gm, "\nreplace %s => %s\n", modPath, modDir)
	for _, rep := range mf.Replace {
		newPath := rep.New.Path
		if rep.New.Version == "" && !filepath.IsAbs(newPath) {
			newPath = filepath.Join(modDir, newPath)
		}
		if rep.Old.Version != "" {
			if rep.New.Version != "" {
				fmt.Fprintf(&gm, "replace %s %s => %s %s\n", rep.Old.Path, rep.Old.Version, newPath, rep.New.Version)
			} else {
				fmt.Fprintf(&gm, "replace %s %s => %s\n", rep.Old.Path, rep.Old.Version, newPath)
			}
		} else if rep.New.Version != "" {
			fmt.Fprintf(&gm, "replace %s => %s %s\n", rep.Old.Path, newPath, rep.New.Version)
		} else {
			fmt.Fprintf(&gm, "replace %s => %s\n", rep.Old.Path, newPath)
		}
	}
	if err := os.WriteFile(filepath.Join(synthDir, "go.mod"), []byte(gm.String()), 0644); err != nil {
		return err
	}
	if sumData, err := os.ReadFile(filepath.Join(modDir, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(synthDir, "go.sum"), sumData, 0644); err != nil {
			return err
		}
	}

	mainSrc := synthesizeMainSource(target)
	return os.WriteFile(filepath.Join(synthDir, "main.go"), []byte(mainSrc), 0644)
}

func synthesizeMainSource(target *listPackage) string {
	exprs := pickExportedAnchorExprs(target)
	if len(exprs) == 0 {
		return fmt.Sprintf("package main\n\nimport _ %q\n\nfunc main() {}\n", target.ImportPath)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "package main\n\nimport target %q\n\nvar sink = []any{\n", target.ImportPath)
	for _, expr := range exprs {
		fmt.Fprintf(&b, "\t%s,\n", expr)
	}
	b.WriteString("}\n\nfunc main() {\n\tif len(sink) == 0 {\n\t\tpanic(\"unreachable\")\n\t}\n}\n")
	return b.String()
}

// pickExportedAnchorExprs inspects the build-matched non-test Go files of target
// and returns expressions referencing its exported non-generic functions (or, if
// none exist, exported variables or non-generic types) under package alias `target`.
func pickExportedAnchorExprs(target *listPackage) []string {
	fset := token.NewFileSet()
	var funcs, vars, typNames []string
	for _, name := range target.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(target.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.IsExported() && (d.Type.TypeParams == nil || len(d.Type.TypeParams.List) == 0) {
					funcs = append(funcs, "target."+d.Name.Name)
				}
			case *ast.GenDecl:
				switch d.Tok {
				case token.VAR:
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for _, ident := range vs.Names {
							if ident.IsExported() {
								vars = append(vars, "&target."+ident.Name)
							}
						}
					}
				case token.TYPE:
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok {
							continue
						}
						if ts.Name.IsExported() && (ts.TypeParams == nil || len(ts.TypeParams.List) == 0) {
							typNames = append(typNames, "(*target."+ts.Name.Name+")(nil)")
						}
					}
				}
			}
		}
	}
	slices.Sort(funcs)
	funcs = slices.Compact(funcs)
	if len(funcs) > 0 {
		return funcs
	}
	slices.Sort(vars)
	vars = slices.Compact(vars)
	if len(vars) > 0 {
		return vars
	}
	slices.Sort(typNames)
	typNames = slices.Compact(typNames)
	return typNames
}

func aggregateNMByPackage(nmOutput string, topN int) ([]PackageFootprint, int64) {
	byPkg := make(map[string]int64)
	var total int64

	sc := bufio.NewScanner(strings.NewReader(nmOutput))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		// `go tool nm -size` emits: <addr> <size> <type> <name...>
		if len(fields) < 4 {
			continue
		}
		symType := fields[2]
		switch symType {
		case "T", "t", "D", "d", "R", "r":
		default:
			continue
		}
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || size <= 0 {
			continue
		}
		symName := strings.Join(fields[3:], " ")
		pkg := extractPackageFromSymbol(symName)
		if pkg == "" {
			continue
		}
		byPkg[pkg] += size
		total += size
	}

	items := make([]PackageFootprint, 0, len(byPkg))
	for pkg, size := range byPkg {
		items = append(items, PackageFootprint{Package: pkg, Bytes: size})
	}
	slices.SortFunc(items, func(a, b PackageFootprint) int {
		if a.Bytes != b.Bytes {
			if a.Bytes > b.Bytes {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Package, b.Package)
	})
	if topN > 0 && len(items) > topN {
		items = items[:topN]
	} else if topN == 0 {
		items = nil
	}
	return items, total
}

func extractPackageFromSymbol(sym string) string {
	if sym == "" || linkerAggregateSymbols[sym] {
		return ""
	}
	for _, skip := range []string{"$", "_", "go:", "type:", "itab.", "go.buildid", "go.info."} {
		if strings.HasPrefix(sym, skip) {
			return ""
		}
	}
	if bracket := strings.IndexByte(sym, '['); bracket >= 0 {
		sym = sym[:bracket]
	}
	lastSlash := strings.LastIndexByte(sym, '/')
	tail := sym[lastSlash+1:]
	dot := strings.IndexByte(tail, '.')
	if dot <= 0 {
		return ""
	}
	rawPkg := sym[:lastSlash+1+dot]
	if unescaped, err := url.PathUnescape(rawPkg); err == nil {
		rawPkg = unescaped
	}
	return rawPkg
}

func findHeavyweightStdlib(imports, deps []string) []string {
	depSet := make(map[string]bool, len(imports)+len(deps))
	for _, p := range imports {
		depSet[p] = true
	}
	for _, p := range deps {
		depSet[p] = true
	}
	var found []string
	for _, heavy := range notableHeavyStdlib {
		if depSet[heavy] {
			found = append(found, heavy)
		}
	}
	return found
}

func runFootprintCmd(dir, bin string, args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", fmt.Errorf("%s %s: %w\n%s%s", bin, strings.Join(args, " "), err, out, exit.Stderr)
		}
		return "", err
	}
	return string(out), nil
}
