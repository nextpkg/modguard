package modcheck

import (
	"bufio"
	"errors"
	"fmt"
	"go/types"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/tools/go/packages"
)

// FootprintOptions configures binary footprint analysis for a Go module.
type FootprintOptions struct {
	Dir   string
	Pkg   string
	Tags  string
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
	TargetOS          string
	TargetArch        string
	IsMain            bool
	BuildTags         string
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
	"runtime.egcbss":          true,
	"runtime.egcdata":         true,
	"runtime.eitablink":       true,
	"runtime.end":             true,
	"runtime.enoptrbss":       true,
	"runtime.enoptrdata":      true,
	"runtime.epclntab":        true,
	"runtime.erodata":         true,
	"runtime.esymtab":         true,
	"runtime.etext":           true,
	"runtime.etypelink":       true,
	"runtime.etypes":          true,
	"runtime.findfunctab":     true,
	"runtime.firstmoduledata": true,
	"runtime.gcbss":           true,
	"runtime.gcdata":          true,
	"runtime.itablink":        true,
	"runtime.noptrbss":        true,
	"runtime.noptrdata":       true,
	"runtime.pclntab":         true,
	"runtime.rodata":          true,
	"runtime.symtab":          true,
	"runtime.text":            true,
	"runtime.typelink":        true,
	"runtime.types":           true,
}

// Footprint builds the target Go package (or a minimal synthetic external main
// wrapper for library packages), measures its stripped binary size, attributes
// top contributing packages via `go tool nm -size`, and highlights notable
// heavyweight stdlib pull-ins for libraries.
func Footprint(opts FootprintOptions) (FootprintResult, error) {
	if math.IsNaN(opts.MaxMB) || math.IsInf(opts.MaxMB, 0) || opts.MaxMB < 0 {
		return FootprintResult{}, fmt.Errorf("invalid --max-mb %v: must be a finite number >= 0", opts.MaxMB)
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

	tags := strings.TrimSpace(opts.Tags)
	target, err := resolveFootprintTarget(dir, opts.Pkg, tags)
	if err != nil {
		return FootprintResult{}, err
	}

	isMain := target.Name == "main"
	if !isMain && isInternalImportPath(target.ImportPath) {
		return FootprintResult{}, fmt.Errorf("cannot analyze footprint of internal package %q from a synthetic external main; target a public package or a cmd/... main package via --pkg", target.ImportPath)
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

	if !isMain {
		synthDir := filepath.Join(tmpDir, "harness")
		if err := createSyntheticMain(synthDir, dir, mf, target, tags); err != nil {
			return FootprintResult{}, err
		}
		buildDir = synthDir
		buildPkg = "."
	}

	strippedArgs := append([]string{"build", "-trimpath"}, buildTagFlags(tags)...)
	strippedArgs = append(strippedArgs, "-ldflags=-s -w", "-o", strippedBin, buildPkg)
	if _, err := runFootprintCmd(buildDir, "go", strippedArgs...); err != nil {
		return FootprintResult{}, fmt.Errorf("build stripped binary: %w", err)
	}
	info, err := os.Stat(strippedBin)
	if err != nil {
		return FootprintResult{}, err
	}
	strippedBytes := info.Size()
	strippedMiB := float64(strippedBytes) / (1024 * 1024)

	symArgs := append([]string{"build", "-trimpath"}, buildTagFlags(tags)...)
	symArgs = append(symArgs, "-o", symBin, buildPkg)
	if _, err := runFootprintCmd(buildDir, "go", symArgs...); err != nil {
		return FootprintResult{}, fmt.Errorf("build symbol binary: %w", err)
	}
	nmOut, err := runFootprintCmd(buildDir, "go", "tool", "nm", "-size", symBin)
	if err != nil {
		return FootprintResult{}, fmt.Errorf("go tool nm -size: %w", err)
	}

	topPkgs, totalSymBytes := aggregateNMByPackage(nmOut, opts.Top)

	targetOS, targetArch := resolveFootprintPlatform(dir)

	var heavy []string
	if !isMain {
		heavy = findHeavyweightStdlib(target.Imports, target.Deps)
	}

	res := FootprintResult{
		ModulePath:        modPath,
		TargetPackage:     target.ImportPath,
		TargetOS:          targetOS,
		TargetArch:        targetArch,
		IsMain:            isMain,
		BuildTags:         tags,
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
	if res.TargetOS != "" && res.TargetArch != "" {
		fmt.Fprintf(w, "  Target:             %s/%s\n", res.TargetOS, res.TargetArch)
	}
	if res.BuildTags != "" {
		fmt.Fprintf(w, "  Build tags:         %s\n", res.BuildTags)
	}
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

func isInternalImportPath(importPath string) bool {
	for seg := range strings.SplitSeq(importPath, "/") {
		if seg == "internal" {
			return true
		}
	}
	return false
}

func buildTagFlags(tags string) []string {
	if tags == "" {
		return nil
	}
	return []string{"-tags=" + tags}
}

func resolveFootprintTarget(dir, pkgPattern, tags string) (*listPackage, error) {
	pattern := strings.TrimSpace(pkgPattern)
	autoSelect := pattern == "" || pattern == "."
	if pattern == "" {
		pattern = "."
	}

	listArgs := append([]string{"list", "-e", "-json"}, buildTagFlags(tags)...)
	listArgs = append(listArgs, pattern)
	out, err := runFootprintCmd(dir, "go", listArgs...)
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
		cmdArgs := append([]string{"list", "-e", "-json"}, buildTagFlags(tags)...)
		cmdArgs = append(cmdArgs, "./cmd/...")
		cmdOut, cmdErr := runFootprintCmd(dir, "go", cmdArgs...)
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

func syntheticRequireVersion(modPath string) string {
	if _, majorVer, ok := module.SplitPathVersion(modPath); ok && len(majorVer) >= 2 && (majorVer[0] == '/' || majorVer[0] == '.') && majorVer[1] == 'v' {
		return majorVer[1:] + ".0.0"
	}
	return "v0.0.0"
}

func createSyntheticMain(synthDir, modDir string, mf *modfile.File, target *listPackage, tags string) error {
	if err := os.MkdirAll(synthDir, 0755); err != nil {
		return err
	}

	goVer := "1.27.4"
	if mf.Go != nil && mf.Go.Version != "" {
		goVer = mf.Go.Version
	}
	modPath := mf.Module.Mod.Path

	var synth modfile.File
	if err := synth.AddModuleStmt("example.invalid/modguardfootprint"); err != nil {
		return err
	}
	if err := synth.AddGoStmt(goVer); err != nil {
		return err
	}
	if err := synth.AddRequire(modPath, syntheticRequireVersion(modPath)); err != nil {
		return err
	}
	for _, req := range mf.Require {
		if req.Mod.Path == modPath {
			continue
		}
		if err := synth.AddRequire(req.Mod.Path, req.Mod.Version); err != nil {
			return err
		}
	}
	if err := synth.AddReplace(modPath, "", modDir, ""); err != nil {
		return err
	}
	for _, rep := range mf.Replace {
		if rep.Old.Path == modPath && rep.Old.Version == "" {
			continue
		}
		newPath := rep.New.Path
		if rep.New.Version == "" && !filepath.IsAbs(newPath) {
			newPath = filepath.Join(modDir, newPath)
		}
		if err := synth.AddReplace(rep.Old.Path, rep.Old.Version, newPath, rep.New.Version); err != nil {
			return err
		}
	}
	for _, exc := range mf.Exclude {
		if err := synth.AddExclude(exc.Mod.Path, exc.Mod.Version); err != nil {
			return err
		}
	}
	rawSynth, err := synth.Format()
	if err != nil {
		return fmt.Errorf("format synthetic go.mod: %w", err)
	}
	if err := os.WriteFile(filepath.Join(synthDir, "go.mod"), rawSynth, 0644); err != nil {
		return err
	}
	if sumData, err := os.ReadFile(filepath.Join(modDir, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(synthDir, "go.sum"), sumData, 0644); err != nil {
			return err
		}
	}

	mainSrc := synthesizeMainSource(modDir, target, tags)
	return os.WriteFile(filepath.Join(synthDir, "main.go"), []byte(mainSrc), 0644)
}

func synthesizeMainSource(modDir string, target *listPackage, tags string) string {
	exprs := pickExportedAnchorExprs(modDir, target, tags)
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

// pickExportedAnchorExprs inspects the type-checked package scope of target and
// returns anchor expressions referencing all exported non-generic functions,
// variables, and non-constraint types under package alias `target`.
func pickExportedAnchorExprs(modDir string, target *listPackage, tags string) []string {
	cfg := &packages.Config{
		Dir:        modDir,
		Mode:       packages.NeedName | packages.NeedTypes,
		Env:        footprintEnv(),
		BuildFlags: buildTagFlags(tags),
	}
	pkgs, err := packages.Load(cfg, target.ImportPath)
	if err != nil || len(pkgs) == 0 {
		return nil
	}
	var loaded *packages.Package
	for _, p := range pkgs {
		if p.PkgPath == target.ImportPath && p.Types != nil {
			loaded = p
			break
		}
	}
	if loaded == nil {
		return nil
	}

	scope := loaded.Types.Scope()
	var exprs []string
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		switch sym := obj.(type) {
		case *types.Func:
			if sig, ok := sym.Type().(*types.Signature); ok && sig.TypeParams().Len() == 0 {
				exprs = append(exprs, "target."+name)
			}
		case *types.Var:
			exprs = append(exprs, "&target."+name)
		case *types.TypeName:
			if isGenericType(sym.Type()) {
				continue
			}
			// Skip type-constraint interfaces (e.g. `~int | ~float64`, `comparable`, or embedded constraints)
			// which cannot be instantiated as value/pointer types outside a type parameter list.
			if iface, ok := types.Unalias(sym.Type()).Underlying().(*types.Interface); ok && !iface.IsMethodSet() {
				continue
			}
			exprs = append(exprs, "(*target."+name+")(nil)")
		}
	}
	slices.Sort(exprs)
	return slices.Compact(exprs)
}

func isGenericType(t types.Type) bool {
	switch x := t.(type) {
	case *types.Named:
		return x.TypeParams().Len() > 0
	case *types.Alias:
		return x.TypeParams().Len() > 0
	}
	return false
}

func aggregateNMByPackage(nmOutput string, topN int) ([]PackageFootprint, int64) {
	type addrKey struct {
		section string
		addr    string
	}
	byPkg := make(map[string]int64)
	seenAddr := make(map[addrKey]bool)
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
		section := strings.ToUpper(symType)
		switch section {
		case "T", "D", "R":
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
		ak := addrKey{section: section, addr: fields[0]}
		if seenAddr[ak] {
			continue
		}
		seenAddr[ak] = true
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
	for _, skip := range []string{"$", "_", "go:", "type:", "itab.", "go.buildid", "go.info.", "runtime.gcbits."} {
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

func footprintEnv() []string {
	env := append(os.Environ(), "GOWORK=off")
	cgoVal, cgoSet := os.LookupEnv("CGO_ENABLED")
	if !cgoSet {
		env = append(env, "CGO_ENABLED=0")
	}
	effectiveCGO0 := !cgoSet || strings.TrimSpace(cgoVal) == "0"
	if goos, goosSet := os.LookupEnv("GOOS"); (!goosSet || strings.TrimSpace(goos) == "") && effectiveCGO0 {
		env = append(env, "GOOS=linux")
	}
	return env
}

func resolveFootprintPlatform(dir string) (string, string) {
	if out, err := runFootprintCmd(dir, "go", "env", "GOOS", "GOARCH"); err == nil {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) >= 2 {
			goos := strings.TrimSpace(lines[0])
			goarch := strings.TrimSpace(lines[1])
			if goos != "" && goarch != "" {
				return goos, goarch
			}
		}
	}
	goos := strings.TrimSpace(os.Getenv("GOOS"))
	if goos == "" {
		cgoVal, cgoSet := os.LookupEnv("CGO_ENABLED")
		if !cgoSet || strings.TrimSpace(cgoVal) == "0" {
			goos = "linux"
		} else {
			goos = runtime.GOOS
		}
	}
	goarch := strings.TrimSpace(os.Getenv("GOARCH"))
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
}

func runFootprintCmd(dir, bin string, args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = footprintEnv()
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", fmt.Errorf("%s %s: %w\n%s%s", bin, strings.Join(args, " "), err, out, exit.Stderr)
		}
		return "", err
	}
	return string(out), nil
}
