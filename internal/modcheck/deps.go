package modcheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
)

type listModule struct {
	Path string `json:"Path"`
	Main bool   `json:"Main"`
	Dir  string `json:"Dir"`
}

type listError struct {
	Pos string `json:"Pos"`
	Err string `json:"Err"`
}

type listPackage struct {
	Dir        string       `json:"Dir"`
	ImportPath string       `json:"ImportPath"`
	Name       string       `json:"Name"`
	Standard   bool         `json:"Standard"`
	Incomplete bool         `json:"Incomplete"`
	Error      *listError   `json:"Error"`
	DepsErrors []*listError `json:"DepsErrors"`
	Match      []string     `json:"Match"`
	GoFiles    []string     `json:"GoFiles"`
	CgoFiles   []string     `json:"CgoFiles"`
	Imports    []string     `json:"Imports"`
	Deps       []string     `json:"Deps"`
	Module     *listModule  `json:"Module"`
}

func (p *listPackage) hasNonTestFiles() bool {
	return len(p.GoFiles)+len(p.CgoFiles) > 0
}

func (p *listPackage) isMainModule(modPath string) bool {
	if p.Module != nil {
		return p.Module.Main || p.Module.Path == modPath
	}
	return within(p.ImportPath, modPath)
}

func loadDepGraph(dir string) (map[string]*listPackage, error) {
	out, err := runCmd(dir, "go", "list", "-e", "-json", "-deps", "./...")
	if err != nil {
		return nil, err
	}
	return decodeListPackages(out)
}

func decodeListPackages(raw string) (map[string]*listPackage, error) {
	pkgs := make(map[string]*listPackage)
	dec := json.NewDecoder(strings.NewReader(raw))
	for {
		var p listPackage
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		if p.ImportPath == "" {
			continue
		}
		pkgs[p.ImportPath] = &p
	}
	return pkgs, nil
}

func (c *checker) checkDependencyRules(mf *modfile.File) error {
	needGraph := c.opts.StdlibOnly || len(c.opts.ForbidTransitiveImports) > 0 || c.opts.ForbidSubpkgOnlyDeps
	if !needGraph {
		return nil
	}
	graph, err := loadDepGraph(c.dir)
	if err != nil {
		return err
	}

	var modPkgs []*listPackage
	for _, p := range graph {
		if !p.isMainModule(c.modPath) {
			continue
		}
		if p.Error != nil {
			return fmt.Errorf("load package %s: %s", p.ImportPath, p.Error.Err)
		}
		if p.Incomplete {
			if len(p.DepsErrors) > 0 {
				return fmt.Errorf("incomplete dependency graph for %s: %s", p.ImportPath, p.DepsErrors[0].Err)
			}
			return fmt.Errorf("incomplete dependency graph for %s", p.ImportPath)
		}
		if p.hasNonTestFiles() {
			modPkgs = append(modPkgs, p)
		}
	}
	slices.SortFunc(modPkgs, func(a, b *listPackage) int {
		return strings.Compare(a.ImportPath, b.ImportPath)
	})

	if c.opts.StdlibOnly {
		c.checkStdlibOnly(modPkgs, graph)
	}
	if len(c.opts.ForbidTransitiveImports) > 0 {
		c.checkForbidTransitiveImports(modPkgs, graph)
	}
	if c.opts.ForbidSubpkgOnlyDeps {
		c.checkSubpkgOnlyDeps(mf, modPkgs, graph)
	}
	return nil
}

func isExternalPackage(pkgPath string, graph map[string]*listPackage, modPath string) bool {
	if pkgPath == "C" || within(pkgPath, modPath) {
		return false
	}
	if p, ok := graph[pkgPath]; ok {
		if p.Standard {
			return false
		}
		if p.Module != nil && (p.Module.Main || p.Module.Path == modPath) {
			return false
		}
		return true
	}
	first, _, _ := strings.Cut(pkgPath, "/")
	return strings.Contains(first, ".")
}

func (c *checker) checkStdlibOnly(modPkgs []*listPackage, graph map[string]*listPackage) {
	for _, start := range modPkgs {
		relDir := relPkgDir(c.dir, start.Dir)
		chains := bfsExternalEntries(start.ImportPath, graph, c.modPath)
		for _, chain := range chains {
			target := chain[len(chain)-1]
			c.report(relDir, 0, "deps/stdlib-only",
				fmt.Sprintf("non-stdlib transitive dependency %s (%s)", target, strings.Join(chain, " -> ")))
		}
	}
}

// bfsExternalEntries finds the shortest import chains from startPath to each
// entry-point external (non-stdlib, non-self-module) package, without traversing
// further inside external packages.
func bfsExternalEntries(startPath string, graph map[string]*listPackage, modPath string) [][]string {
	type node struct {
		path  string
		chain []string
	}
	visited := map[string]bool{startPath: true}
	queue := []node{{path: startPath, chain: []string{startPath}}}
	var found [][]string

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		pkg := graph[cur.path]
		if pkg == nil {
			continue
		}
		imports := slices.Clone(pkg.Imports)
		slices.Sort(imports)
		for _, imp := range imports {
			if visited[imp] {
				continue
			}
			visited[imp] = true
			nextChain := append(slices.Clone(cur.chain), imp)
			if isExternalPackage(imp, graph, modPath) {
				found = append(found, nextChain)
				continue
			}
			if depPkg, ok := graph[imp]; ok && depPkg.Standard {
				continue
			}
			queue = append(queue, node{path: imp, chain: nextChain})
		}
	}
	return found
}

func (c *checker) checkForbidTransitiveImports(modPkgs []*listPackage, graph map[string]*listPackage) {
	prefixes := slices.Clone(c.opts.ForbidTransitiveImports)
	slices.Sort(prefixes)
	prefixes = slices.Compact(prefixes)

	for _, start := range modPkgs {
		relDir := relPkgDir(c.dir, start.Dir)
		matched := bfsShortestPrefixChains(start.ImportPath, graph, prefixes)
		for _, pref := range prefixes {
			if chain, ok := matched[pref]; ok {
				target := chain[len(chain)-1]
				c.report(relDir, 0, "import/forbidden-transitive",
					fmt.Sprintf("transitively imports forbidden package %s: %s", target, strings.Join(chain, " -> ")))
			}
		}
	}
}

// bfsShortestPrefixChains finds the shortest non-empty import chain from startPath
// to a package matching each prefix in prefixes.
func bfsShortestPrefixChains(startPath string, graph map[string]*listPackage, prefixes []string) map[string][]string {
	type node struct {
		path  string
		chain []string
	}
	visited := map[string]bool{startPath: true}
	queue := []node{{path: startPath, chain: []string{startPath}}}
	matched := make(map[string][]string, len(prefixes))

	for len(queue) > 0 && len(matched) < len(prefixes) {
		cur := queue[0]
		queue = queue[1:]
		pkg := graph[cur.path]
		if pkg == nil {
			continue
		}
		imports := slices.Clone(pkg.Imports)
		slices.Sort(imports)
		for _, imp := range imports {
			if visited[imp] {
				continue
			}
			visited[imp] = true
			nextChain := append(slices.Clone(cur.chain), imp)
			for _, pref := range prefixes {
				if _, ok := matched[pref]; !ok && matchesPrefix(imp, pref) {
					matched[pref] = nextChain
				}
			}
			queue = append(queue, node{path: imp, chain: nextChain})
		}
	}
	return matched
}

func (c *checker) checkSubpkgOnlyDeps(mf *modfile.File, modPkgs []*listPackage, graph map[string]*listPackage) {
	var rootPkg *listPackage
	for _, p := range modPkgs {
		if p.ImportPath == c.modPath {
			rootPkg = p
			break
		}
	}
	if rootPkg == nil {
		return
	}

	var directMods []string
	for _, req := range mf.Require {
		if !req.Indirect && req.Mod.Path != "" {
			directMods = append(directMods, req.Mod.Path)
		}
	}
	slices.Sort(directMods)
	directMods = slices.Compact(directMods)

	for _, depMod := range directMods {
		if packageUsesModule(rootPkg, depMod, graph) {
			continue
		}
		var userRels []string
		usesInternal := false
		for _, p := range modPkgs {
			if p.ImportPath == c.modPath || p.Name == "main" {
				continue
			}
			if !packageUsesModule(p, depMod, graph) {
				continue
			}
			rel := strings.TrimPrefix(p.ImportPath, c.modPath+"/")
			if within(rel, "internal") {
				usesInternal = true
				break
			}
			userRels = append(userRels, rel)
		}
		if usesInternal || len(userRels) == 0 {
			continue
		}
		subtree := longestCommonDirPrefix(userRels)
		if subtree == "" {
			continue
		}
		c.report("go.mod", 0, "mod/subpkg-only-dep",
			fmt.Sprintf("direct dependency %s is not used by root package and is only used under %s/; extract %s/ into its own module or remove the dependency", depMod, subtree, subtree))
	}
}

func packageUsesModule(pkg *listPackage, depMod string, graph map[string]*listPackage) bool {
	for _, dep := range pkg.Deps {
		if dp, ok := graph[dep]; ok && dp.Module != nil {
			if dp.Module.Path == depMod {
				return true
			}
			continue
		}
		if within(dep, depMod) {
			return true
		}
	}
	for _, imp := range pkg.Imports {
		if dp, ok := graph[imp]; ok && dp.Module != nil {
			if dp.Module.Path == depMod {
				return true
			}
			continue
		}
		if within(imp, depMod) {
			return true
		}
	}
	return false
}

func longestCommonDirPrefix(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	parts := strings.Split(paths[0], "/")
	for _, p := range paths[1:] {
		cur := strings.Split(p, "/")
		limit := min(len(parts), len(cur))
		i := 0
		for i < limit && parts[i] == cur[i] {
			i++
		}
		parts = parts[:i]
		if len(parts) == 0 {
			return ""
		}
	}
	return strings.Join(parts, "/")
}

func relPkgDir(modRoot, pkgDir string) string {
	if pkgDir == "" {
		return "."
	}
	rel, err := filepath.Rel(modRoot, pkgDir)
	if err != nil {
		return filepath.ToSlash(pkgDir)
	}
	return filepath.ToSlash(rel)
}

// DiscoverModules recursively walks roots to find all directories containing a go.mod
// file, skipping .git, vendor, testdata, node_modules, and hidden subdirectories.
// Results are deduplicated and returned in deterministic sorted order.
func DiscoverModules(roots []string) ([]string, error) {
	if len(roots) == 0 {
		roots = []string{"."}
	}
	seen := make(map[string]bool)
	var discovered []string

	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		walkRoot := cleanRoot
		if info, err := os.Lstat(cleanRoot); err == nil && info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(cleanRoot)
			if err != nil {
				return nil, fmt.Errorf("discover modules under %s: %w", root, err)
			}
			walkRoot = resolved
		}
		err := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if path != walkRoot {
					name := d.Name()
					if name == ".git" || name == "vendor" || name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") {
						return filepath.SkipDir
					}
				}
				return nil
			}
			if d.Name() != "go.mod" {
				return nil
			}
			modDir := filepath.Dir(path)
			displayDir := filepath.Clean(modDir)
			if walkRoot != cleanRoot {
				if rel, err := filepath.Rel(walkRoot, modDir); err == nil {
					if rel == "." {
						displayDir = cleanRoot
					} else {
						displayDir = filepath.Join(cleanRoot, rel)
					}
				}
			}
			absDir, err := filepath.Abs(modDir)
			if err != nil {
				return err
			}
			if evalDir, err := filepath.EvalSymlinks(absDir); err == nil {
				absDir = evalDir
			}
			if !seen[absDir] {
				seen[absDir] = true
				discovered = append(discovered, displayDir)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("discover modules under %s: %w", root, err)
		}
	}

	slices.Sort(discovered)
	if len(discovered) == 0 {
		var buf bytes.Buffer
		for i, r := range roots {
			if i > 0 {
				buf.WriteString(", ")
			}
			buf.WriteString(r)
		}
		return nil, fmt.Errorf("no go.mod files discovered under %s", buf.String())
	}
	return discovered, nil
}
