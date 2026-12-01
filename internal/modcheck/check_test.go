package modcheck

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGenerateServicePassesStrictCheck(t *testing.T) {
	parent := t.TempDir()
	target, err := GenerateModule(ScaffoldOptions{
		ParentDir:  parent,
		Kind:       "service",
		Name:       "demo-svc",
		ModulePath: "example.invalid/demo-svc",
		GoVersion:  "1.27.4",
	})
	if err != nil {
		t.Fatalf("GenerateModule(service): %v", err)
	}
	res, err := Check(Options{
		Dir:       target,
		Level:     LevelStrict,
		AllowEnv:  []string{"LISTEN_ADDR"},
		WithTools: true,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(res.Problems) > 0 {
		t.Fatalf("expected generated service to pass strict check, got:\n%s", strings.Join(res.Problems, "\n"))
	}
}

func TestGenerateLibPassesStrictWithToolsCheck(t *testing.T) {
	parent := t.TempDir()
	target, err := GenerateModule(ScaffoldOptions{
		ParentDir:  parent,
		Kind:       "lib",
		Name:       "retry-kit",
		ModulePath: "example.invalid/retrykit",
		GoVersion:  "1.27.4",
	})
	if err != nil {
		t.Fatalf("GenerateModule(lib): %v", err)
	}
	res, err := Check(Options{
		Dir:       target,
		Level:     LevelStrict,
		ForbidEnv: true,
		WithTools: true,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(res.Problems) > 0 {
		t.Fatalf("expected generated lib to pass strict --forbid-env --with-tools check, got:\n%s", strings.Join(res.Problems, "\n"))
	}
}

func TestLevelsAndRules(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, repo, map[string]string{
		"host/go.mod": "module example.invalid/host\n\ngo 1.27.4\n",
		"mod/go.mod":  "module example.invalid/mod\n\ngo 1.27.4\n\nreplace example.invalid/other => ../other\n",
		"mod/internal/core/core.go": `package core
import (
	"os"
	_ "example.invalid/mod/domain/flow"
)
type Secret struct{}
func init() { _ = os.Getenv("LEAKED") }
`,
		"mod/domain/flow/flow.go": `package flow
import _ "example.invalid/host/biz"
func Run() {}
`,
		"mod/utils/utils.go": `package utils
import "example.invalid/mod/internal/core"
func Leak() core.Secret { return core.Secret{} }
`,
		"mod/cmd/app/main.go": `package main
import "os"
func main() { _ = os.Getenv("FORBIDDEN_KEY") }
`,
	})

	modDir := filepath.Join(repo, "mod")

	// Relaxed catches local replace and cross-module import, but NOT trash pkg or init side effects.
	relaxed, err := Check(Options{Dir: modDir, Level: LevelRelaxed, SkipStandalone: true})
	if err != nil {
		t.Fatalf("relaxed Check: %v", err)
	}
	joinedRelaxed := strings.Join(relaxed.Problems, "\n")
	for _, want := range []string{"[mod/local-replace]", "[import/cross-module]"} {
		if !strings.Contains(joinedRelaxed, want) {
			t.Errorf("relaxed missing %s in:\n%s", want, joinedRelaxed)
		}
	}
	if strings.Contains(joinedRelaxed, "[layout/no-trash-pkg]") {
		t.Errorf("relaxed should not report trash package:\n%s", joinedRelaxed)
	}

	// Standard adds trash package and init side effects; explicit --forbid-layer enforces layer isolation.
	std, err := Check(Options{
		Dir:            modDir,
		Level:          LevelStandard,
		ForbidLayers:   []Pair{{Left: "internal", Right: "domain"}},
		SkipStandalone: true,
	})
	if err != nil {
		t.Fatalf("standard Check: %v", err)
	}
	joinedStd := strings.Join(std.Problems, "\n")
	for _, want := range []string{
		"[layer/isolation]",
		"[layout/no-trash-pkg]",
		"[init/no-side-effects]",
	} {
		if !strings.Contains(joinedStd, want) {
			t.Errorf("standard missing %s in:\n%s", want, joinedStd)
		}
	}

	// Explicit --allow-env and --forbid-env work regardless of level.
	envAllow, err := Check(Options{
		Dir:            modDir,
		Level:          LevelRelaxed,
		AllowEnv:       []string{"PORT"},
		SkipStandalone: true,
	})
	if err != nil {
		t.Fatalf("allow-env Check: %v", err)
	}
	if !strings.Contains(strings.Join(envAllow.Problems, "\n"), "[env/allowlist]") {
		t.Errorf("expected [env/allowlist], got:\n%s", strings.Join(envAllow.Problems, "\n"))
	}

	envForbid, err := Check(Options{
		Dir:            modDir,
		Level:          LevelRelaxed,
		ForbidEnv:      true,
		SkipStandalone: true,
	})
	if err != nil {
		t.Fatalf("forbid-env Check: %v", err)
	}
	if !strings.Contains(strings.Join(envForbid.Problems, "\n"), "[env/forbidden]") {
		t.Errorf("expected [env/forbidden], got:\n%s", strings.Join(envForbid.Problems, "\n"))
	}
}

func TestPublicAPILeakAndAllowInternalIn(t *testing.T) {
	leakDir := t.TempDir()
	writeFiles(t, leakDir, map[string]string{
		"go.mod":                   "module example.invalid/leak\n\ngo 1.27.4\n",
		"internal/secret/types.go": "package secret\ntype Token struct{}\n",
		"pub.go":                   "package leak\nimport \"example.invalid/leak/internal/secret\"\nfunc Expose() secret.Token { return secret.Token{} }\n",
		"app/app.go":               "package app\nimport \"example.invalid/leak/internal/secret\"\nfunc Run() secret.Token { return secret.Token{} }\n",
	})
	res, err := Check(Options{Dir: leakDir, Level: LevelStandard, SkipStandalone: true})
	if err != nil {
		t.Fatalf("leak Check: %v", err)
	}
	joined := strings.Join(res.Problems, "\n")
	if !strings.Contains(joined, "pub.go:3 [api/no-internal-leak]") || !strings.Contains(joined, "app/app.go:3 [api/no-internal-leak]") {
		t.Fatalf("expected api/no-internal-leak on both pub.go and app/app.go, got:\n%s", joined)
	}

	// Exempting app/ via AllowInternalIn still catches root pub.go.
	res2, err := Check(Options{Dir: leakDir, Level: LevelStandard, AllowInternalIn: []string{"app"}, SkipStandalone: true})
	if err != nil {
		t.Fatalf("leak Check with AllowInternalIn: %v", err)
	}
	joined2 := strings.Join(res2.Problems, "\n")
	if strings.Contains(joined2, "app/app.go") {
		t.Errorf("expected app/ to be exempted, got:\n%s", joined2)
	}
	if !strings.Contains(joined2, "pub.go:3 [api/no-internal-leak]") {
		t.Errorf("expected root pub.go leak to remain reported, got:\n%s", joined2)
	}
}

func TestLayoutRules(t *testing.T) {
	layoutDir := t.TempDir()
	writeFiles(t, layoutDir, map[string]string{
		"go.mod":             "module example.invalid/layout\n\ngo 1.27.4\n",
		"pkg/foo/foo.go":     "package foo\n",
		"bad_dir/wrong.go":   "package bad_name\n",
		"mismatch/actual.go": "package other\n",
	})
	layoutRes, err := Check(Options{Dir: layoutDir, Level: LevelStandard, SkipStandalone: true})
	if err != nil {
		t.Fatalf("layout Check: %v", err)
	}
	joinedLayout := strings.Join(layoutRes.Problems, "\n")
	for _, want := range []string{"[layout/no-pkg-dir]", "[layout/pkg-naming]", "[layout/pkg-dir-match]"} {
		if !strings.Contains(joinedLayout, want) {
			t.Errorf("expected %s in:\n%s", want, joinedLayout)
		}
	}
}

func TestCustomRestrictions(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.invalid/agent\n\ngo 1.27.4\n",
		"domain/scene/scene.go": `package scene
import _ "example.invalid/agent/internal/storage/pg"
type runner interface{ InvokableRun() }
func Call(r runner) { r.InvokableRun() }
`,
		"internal/storage/pg/pg.go": "package pg\n",
	})
	res, err := Check(Options{
		Dir:          dir,
		Level:        LevelStandard,
		ForbidLayers: []Pair{{Left: "domain", Right: "internal/storage"}},
		ForbidCalls:  []string{"InvokableRun"},
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	joined := strings.Join(res.Problems, "\n")
	for _, want := range []string{"[layer/isolation]", "[call/forbidden]"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s in:\n%s", want, joined)
		}
	}
}

func TestGCIToolSpec(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.invalid/gcimod\n\ngo 1.27.4\n",
		"doc.go": "package gcimod\n",
	})
	fakeBin := filepath.Join(t.TempDir(), "fake-gci")
	script := `#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "prefix(example.invalid/gcimod)" ]; then
    echo "doc.go"
    exit 0
  fi
done
echo "missing expected prefix arg: $*" >&2
exit 2
`
	if err := os.WriteFile(fakeBin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	res, err := Check(Options{
		Dir:            dir,
		Level:          LevelStandard,
		GCISpec:        fakeBin,
		SkipStandalone: true,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	joined := strings.Join(res.Problems, "\n")
	if !strings.Contains(joined, "[tools/gci]") || !strings.Contains(joined, "doc.go") {
		t.Fatalf("expected [tools/gci] reporting doc.go, got:\n%s", joined)
	}
}

func TestDeepAPILeaksAndPackageVarInit(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":                   "module example.invalid/deep\n\ngo 1.27.4\n",
		"internal/secret/types.go": "package secret\ntype Token struct{}\n",
		"pub.go": `package deep
import (
	"os"
	"example.invalid/deep/internal/secret"
)
var leakedEnv = os.Getenv("SECRET")
type Safe struct { hidden *secret.Token }
type BadStruct struct { Visible *secret.Token }
type BadMethod struct{}
func (*BadMethod) Get() *secret.Token { return nil }
type BadList []secret.Token
type BadGeneric[T interface{ *secret.Token }] struct{}
`,
	})
	res, err := Check(Options{Dir: dir, Level: LevelStandard, ForbidEnv: true, SkipStandalone: true})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	joined := strings.Join(res.Problems, "\n")
	for _, want := range []string{
		"[init/no-side-effects]",
		"[env/forbidden]",
		"exported BadStruct exposes internal type",
		"exported BadMethod exposes internal type",
		"exported BadList exposes internal type",
		"exported BadGeneric exposes internal type",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "exported Safe") {
		t.Errorf("unexported field on Safe should not trigger leak:\n%s", joined)
	}
}

func TestExcludeDirTraversalAndReservedScaffoldName(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.invalid/safe\n\ngo 1.27.4\n",
		"doc.go": "package safe\n",
	})
	res, err := Check(Options{
		Dir:             dir,
		Level:           LevelStrict,
		ExcludeDirTests: []Pair{{Left: "../escape", Right: "./..."}},
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !strings.Contains(strings.Join(res.Problems, "\n"), "invalid --exclude-dir-test directory") {
		t.Fatalf("expected path traversal rejection, got:\n%s", strings.Join(res.Problems, "\n"))
	}

	// Reserved package names must be rejected by GenerateModule.
	for _, bad := range []string{"main", "internal", "vendor", "testdata"} {
		if _, err := GenerateModule(ScaffoldOptions{
			ParentDir:  filepath.Join(t.TempDir(), "nested"),
			Kind:       "lib",
			Name:       bad,
			ModulePath: "example.invalid/" + bad,
		}); err == nil {
			t.Errorf("expected reserved name %q to be rejected", bad)
		}
	}
	// Non-existent --dir parent should be created automatically.
	nestedParent := filepath.Join(t.TempDir(), "new-parent", "services")
	if _, err := GenerateModule(ScaffoldOptions{
		ParentDir:  nestedParent,
		Kind:       "service",
		Name:       "billing",
		ModulePath: "example.invalid/billing",
	}); err != nil {
		t.Fatalf("expected nested parent dir creation to succeed: %v", err)
	}
}

func TestStdlibOnlyAndForbidTransitiveImport(t *testing.T) {
	ws := t.TempDir()
	writeFiles(t, ws, map[string]string{
		"ext/go.mod": "module example.invalid/ext\n\ngo 1.27.4\n",
		"ext/ext.go": "package ext\nfunc Ping() string { return \"ok\" }\n",

		// Pure runtime library whose only external dependency is test-only.
		"clean/go.mod": "module example.invalid/clean\n\ngo 1.27.4\n\nrequire example.invalid/ext v0.0.0\n\nreplace example.invalid/ext => ../ext\n",
		"clean/clean.go": `package clean

func Greet(name string) string { return "hi " + name }
`,
		"clean/clean_test.go": `package clean_test

import (
	"testing"

	"example.invalid/clean"
	"example.invalid/ext"
)

func TestGreet(t *testing.T) {
	if clean.Greet(ext.Ping()) == "" {
		t.Fatal("empty")
	}
}
`,

		// Module with transitive non-stdlib dep and transitive net/http import.
		"dirty/go.mod": "module example.invalid/dirty\n\ngo 1.27.4\n\nrequire example.invalid/ext v0.0.0\n\nreplace example.invalid/ext => ../ext\n",
		"dirty/root.go": `package dirty

import "example.invalid/dirty/internal/mid"

func Run() string { return mid.Call() }
`,
		"dirty/internal/mid/mid.go": `package mid

import (
	"net/http"

	"example.invalid/ext"
)

func Call() string {
	_ = http.MethodGet
	return ext.Ping()
}
`,
	})

	// Test-only external dep must NOT trigger --stdlib-only.
	cleanRes, err := Check(Options{
		Dir:            filepath.Join(ws, "clean"),
		Level:          LevelRelaxed,
		StdlibOnly:     true,
		SkipStandalone: true,
	})
	if err != nil {
		t.Fatalf("Check(clean): %v", err)
	}
	if strings.Contains(strings.Join(cleanRes.Problems, "\n"), "[deps/stdlib-only]") {
		t.Fatalf("test-only dep should not trigger [deps/stdlib-only], got:\n%s", strings.Join(cleanRes.Problems, "\n"))
	}

	// Non-test transitive external dep + forbidden transitive stdlib import.
	dirtyRes, err := Check(Options{
		Dir:                     filepath.Join(ws, "dirty"),
		Level:                   LevelRelaxed,
		StdlibOnly:              true,
		ForbidTransitiveImports: []string{"net/http", "example.invalid/ext"},
		SkipStandalone:          true,
	})
	if err != nil {
		t.Fatalf("Check(dirty): %v", err)
	}
	joined := strings.Join(dirtyRes.Problems, "\n")
	for _, want := range []string{
		". [deps/stdlib-only] non-stdlib transitive dependency example.invalid/ext (example.invalid/dirty -> example.invalid/dirty/internal/mid -> example.invalid/ext)",
		"internal/mid [deps/stdlib-only] non-stdlib transitive dependency example.invalid/ext (example.invalid/dirty/internal/mid -> example.invalid/ext)",
		". [import/forbidden-transitive] transitively imports forbidden package net/http: example.invalid/dirty -> example.invalid/dirty/internal/mid -> net/http",
		". [import/forbidden-transitive] transitively imports forbidden package example.invalid/ext: example.invalid/dirty -> example.invalid/dirty/internal/mid -> example.invalid/ext",
		"internal/mid [import/forbidden-transitive] transitively imports forbidden package net/http: example.invalid/dirty/internal/mid -> net/http",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}

	// Broken unresolved import must return an error instead of silently passing --stdlib-only.
	brokenDir := filepath.Join(ws, "broken")
	writeFiles(t, brokenDir, map[string]string{
		"go.mod":    "module example.invalid/broken\n\ngo 1.27.4\n",
		"broken.go": "package broken\nimport _ \"example.invalid/doesnotexist\"\n",
	})
	if _, err := Check(Options{
		Dir:            brokenDir,
		Level:          LevelRelaxed,
		StdlibOnly:     true,
		SkipStandalone: true,
	}); err == nil {
		t.Fatal("expected error when main-module package has unresolved imports under --stdlib-only")
	}
}

func TestForbidSubpkgOnlyDeps(t *testing.T) {
	ws := t.TempDir()
	writeFiles(t, ws, map[string]string{
		"extroot/go.mod":     "module example.invalid/extroot\n\ngo 1.27.4\n",
		"extroot/extroot.go": "package extroot\nfunc V() int { return 1 }\n",

		"extsub/go.mod":    "module example.invalid/extsub\n\ngo 1.27.4\n",
		"extsub/extsub.go": "package extsub\nfunc V() int { return 2 }\n",

		"extshared/go.mod":       "module example.invalid/extshared\n\ngo 1.27.4\n",
		"extshared/extshared.go": "package extshared\nfunc V() int { return 3 }\n",

		"extint/go.mod":    "module example.invalid/extint\n\ngo 1.27.4\n",
		"extint/extint.go": "package extint\nfunc V() int { return 4 }\n",

		"exttest/go.mod":     "module example.invalid/exttest\n\ngo 1.27.4\n",
		"exttest/exttest.go": "package exttest\nfunc V() int { return 5 }\n",

		"mod/go.mod": `module example.invalid/mod

go 1.27.4

require (
	example.invalid/extint v0.0.0
	example.invalid/extroot v0.0.0
	example.invalid/extshared v0.0.0
	example.invalid/extsub v0.0.0
	example.invalid/exttest v0.0.0
)

replace (
	example.invalid/extint => ../extint
	example.invalid/extroot => ../extroot
	example.invalid/extshared => ../extshared
	example.invalid/extsub => ../extsub
	example.invalid/exttest => ../exttest
)
`,
		"mod/root.go": `package mod

import "example.invalid/extroot"

func Root() int { return extroot.V() }
`,
		"mod/root_test.go": `package mod_test

import (
	"testing"

	"example.invalid/exttest"
)

func TestRoot(t *testing.T) { _ = exttest.V() }
`,
		// Single peripheral subpackage subtree: MUST be flagged.
		"mod/adapters/extra/extra.go": `package extra

import "example.invalid/extsub"

func Run() int { return extsub.V() }
`,
		"mod/adapters/extra/sub/sub.go": `package sub

import "example.invalid/mod/adapters/extra"

func Run() int { return extra.Run() }
`,
		// Example main binary using the peripheral subpackage must NOT mask [mod/subpkg-only-dep].
		"mod/example/extra/main.go": `package main

import (
	"example.invalid/extsub"
	"example.invalid/mod/adapters/extra"
)

func main() { _, _ = extra.Run(), extsub.V() }
`,
		// Shared across two independent subpackages: MUST NOT be flagged.
		"mod/sub1/sub1.go": `package sub1

import "example.invalid/extshared"

func V() int { return extshared.V() }
`,
		"mod/sub2/sub2.go": `package sub2

import "example.invalid/extshared"

func V() int { return extshared.V() }
`,
		// Used under internal/: MUST NOT be flagged.
		"mod/internal/core/core.go": `package core

import "example.invalid/extint"

func V() int { return extint.V() }
`,

		// Module with NO root non-test package: MUST NOT be flagged.
		"noroot/go.mod": "module example.invalid/noroot\n\ngo 1.27.4\n\nrequire example.invalid/extsub v0.0.0\n\nreplace example.invalid/extsub => ../extsub\n",
		"noroot/adapters/extra/extra.go": `package extra

import "example.invalid/extsub"

func Run() int { return extsub.V() }
`,
	})

	res, err := Check(Options{
		Dir:                  filepath.Join(ws, "mod"),
		Level:                LevelRelaxed,
		ForbidSubpkgOnlyDeps: true,
		SkipStandalone:       true,
	})
	if err != nil {
		t.Fatalf("Check(mod): %v", err)
	}
	joined := strings.Join(res.Problems, "\n")
	want := "go.mod [mod/subpkg-only-dep] direct dependency example.invalid/extsub is not used by root package and is only used under adapters/extra/"
	if !strings.Contains(joined, want) {
		t.Fatalf("missing expected subpkg-only dep warning %q in:\n%s", want, joined)
	}
	for _, unexpected := range []string{"extroot", "extshared", "extint", "exttest"} {
		if strings.Contains(joined, "[mod/subpkg-only-dep]") && strings.Contains(joined, "direct dependency example.invalid/"+unexpected) {
			t.Errorf("unexpected [mod/subpkg-only-dep] for %s in:\n%s", unexpected, joined)
		}
	}

	noRootRes, err := Check(Options{
		Dir:                  filepath.Join(ws, "noroot"),
		Level:                LevelRelaxed,
		ForbidSubpkgOnlyDeps: true,
		SkipStandalone:       true,
	})
	if err != nil {
		t.Fatalf("Check(noroot): %v", err)
	}
	if strings.Contains(strings.Join(noRootRes.Problems, "\n"), "[mod/subpkg-only-dep]") {
		t.Fatalf("module without root package should not trigger [mod/subpkg-only-dep], got:\n%s", strings.Join(noRootRes.Problems, "\n"))
	}
}

func TestCheckAPIHygiene(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.invalid/hygiene\n\ngo 1.27.4\n",
		"internal/inner/inner.go": `package inner

import "errors"

var (
	ErrActiveInner = errors.New("active inner")
	ErrDeadInner   = errors.New("dead inner")
)

func Check() error { return ErrActiveInner }
`,
		"api.go": `package hygiene

import (
	"errors"
	"io/fs"
	"strings"
	"time"

	"example.invalid/hygiene/internal/inner"
)

var (
	ErrUsed        = errors.New("used")
	ErrUnused      = errors.New("unused")
	ErrOnlyInTest  = errors.New("only in test")
	ErrNotExist    = fs.ErrNotExist       // external re-export: exempt
	ErrActiveAlias = inner.ErrActiveInner // internal re-export whose target is used: exempt
	ErrDeadAlias   = inner.ErrDeadInner   // internal re-export whose target is unused: flagged
	ErrOtherOS     = errors.New("other os")
	ErrorCount     = 0 // not an error type
)

const (
	DefaultTimeout = 5 * time.Second
	MaxItems       = 10
)

type Mode int

type ModeAlias = Mode

const (
	ModeZero        Mode      = 0 // zero value without iota: exempt
	ModeActive      Mode      = 1
	ModeZombie      Mode      = 2
	ModeDerivedBase Mode      = 10
	ModeDerivedNext Mode      = ModeDerivedBase + 1 // const RHS must not mark ModeDerivedBase used
	ModeAliasZombie ModeAlias = 20
	ModeOtherOS     Mode      = 30
)

func (m Mode) String() string {
	switch m {
	case ModeZero:
		return "zero"
	case ModeActive:
		return "active"
	case ModeZombie:
		return "zombie"
	case ModeDerivedBase:
		return "base"
	case ModeDerivedNext:
		return "next"
	case ModeAliasZombie:
		return "alias"
	case ModeOtherOS:
		return "otheros"
	default:
		return "other"
	}
}

type Kind string

const (
	KindEmpty  Kind = "" // zero string value: exempt
	KindUsed   Kind = "used"
	KindZombie Kind = "zombie"
)

func (k Kind) String() string {
	switch k {
	case KindEmpty:
		return ""
	case KindUsed:
		return "used"
	case KindZombie:
		return "zombie"
	default:
		return ""
	}
}

// Pure wire/DTO enum: zero constants referenced in module production code -> exempt.
type WireOp string

const (
	WireOpPing WireOp = "ping"
	WireOpPong WireOp = "pong"
)

func MustLoad(paths ...string) (string, error) {
	if len(paths) == 0 {
		_ = inner.Check()
		return "", ErrUsed
	}
	_ = ModeActive
	_ = KindUsed
	return strings.Join(paths, ","), nil
}

// Redundant alias forwarding identical variadic params verbatim.
func MustBuild(paths ...string) (string, error) {
	return MustLoad(paths...)
}

// OldMustBuild builds config.
//
// Deprecated: use MustLoad instead.
func OldMustBuild(paths ...string) (string, error) {
	return MustLoad(paths...)
}

// Void redundant alias.
func ClearAll(limit int) {
	_ = limit
}

func ResetAll(limit int) {
	ClearAll(limit)
}

// Generic redundant alias (inferred) vs non-redundant swapped type args.
func Identity[A, B any](a A, b B) (A, B) { return a, b }

func IdentityDup[A, B any](a A, b B) (A, B) { return Identity(a, b) }

func SwapPair[A, B any](a A, b B) (B, A) { return Identity[B, A](b, a) }

// Legitimate non-redundant wrappers (must NOT be flagged).
func LoadDefault() (string, error) {
	return MustLoad("default")
}

func LoadOne(path string) (string, error) {
	return MustLoad(path)
}

func WrapHelper(v int) int {
	return privateHelper(v)
}

func TrimExternal(s string) string {
	return strings.TrimSpace(s)
}

func privateHelper(v int) int { return v + 1 }
`,
		"platform_other.go": `//go:build ignore

package hygiene

func otherPlatform() (Mode, error) {
	return ModeOtherOS, ErrOtherOS
}
`,
		"api_test.go": `package hygiene_test

import (
	"testing"

	"example.invalid/hygiene"
)

func TestAPI(t *testing.T) {
	_ = hygiene.ErrOnlyInTest
	_ = hygiene.ModeZombie
	_ = hygiene.KindZombie
}
`,
	})

	res, err := Check(Options{
		Dir:             dir,
		Level:           LevelStandard,
		CheckAPIHygiene: true,
		SkipStandalone:  true,
	})
	if err != nil {
		t.Fatalf("Check(hygiene): %v", err)
	}
	joined := strings.Join(res.Problems, "\n")
	for _, want := range []string{
		"[api/unused-sentinel] exported sentinel error ErrUnused",
		"[api/unused-sentinel] exported sentinel error ErrOnlyInTest",
		"[api/unused-sentinel] exported sentinel error ErrDeadInner",
		"[api/unused-sentinel] exported sentinel error ErrDeadAlias",
		"[api/unused-sentinel] exported enum constant ModeZombie (Mode)",
		"[api/unused-sentinel] exported enum constant ModeDerivedBase (Mode)",
		"[api/unused-sentinel] exported enum constant ModeDerivedNext (Mode)",
		"[api/unused-sentinel] exported enum constant ModeAliasZombie (Mode)",
		"[api/unused-sentinel] exported enum constant KindZombie (Kind)",
		"[api/redundant-alias] exported function MustBuild is a redundant alias of MustLoad",
		"[api/redundant-alias] exported function ResetAll is a redundant alias of ClearAll",
		"[api/redundant-alias] exported function IdentityDup is a redundant alias of Identity",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	for _, unexpected := range []string{
		"ErrUsed",
		"ErrNotExist",
		"ErrActiveInner",
		"ErrActiveAlias",
		"ErrOtherOS",
		"ErrorCount",
		"DefaultTimeout",
		"MaxItems",
		"ModeZero",
		"ModeActive",
		"ModeOtherOS",
		"KindEmpty",
		"KindUsed",
		"WireOpPing",
		"WireOpPong",
		"OldMustBuild",
		"SwapPair",
		"LoadDefault",
		"LoadOne",
		"WrapHelper",
		"TrimExternal",
	} {
		if strings.Contains(joined, unexpected) {
			t.Errorf("unexpected report mentioning %q in:\n%s", unexpected, joined)
		}
	}
}

func TestCheckAPIHygieneCrossPackageConstReexports(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.invalid/reexp\n\ngo 1.27.4\n",
		"model/errors.go": `package model

type Error string

const (
	InvalidCursor Error = "invalid_cursor"
	Zombie        Error = "zombie"
)
`,
		"catalog/catalog.go": `package catalog

import "example.invalid/reexp/model"

const (
	InvalidCursor = model.InvalidCursor
	Zombie        = model.Zombie
)

func Validate(cursor string) model.Error {
	if cursor == "" {
		return InvalidCursor
	}
	return ""
}
`,
		"derived/derived.go": `package derived

type Mode int

const (
	ModeUsed Mode = 1
	ModeA    Mode = 10
	ModeB    Mode = ModeA + 1
)

func Active() Mode { return ModeUsed }
`,
	})

	res, err := Check(Options{
		Dir:             dir,
		Level:           LevelStandard,
		CheckAPIHygiene: true,
		SkipStandalone:  true,
	})
	if err != nil {
		t.Fatalf("Check(reexp): %v", err)
	}
	joined := strings.Join(res.Problems, "\n")
	for _, want := range []string{
		"model/errors.go:7 [api/unused-sentinel] exported enum constant Zombie (Error)",
		"derived/derived.go:7 [api/unused-sentinel] exported enum constant ModeA (Mode)",
		"derived/derived.go:8 [api/unused-sentinel] exported enum constant ModeB (Mode)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	for _, unexpected := range []string{"InvalidCursor", "ModeUsed"} {
		if strings.Contains(joined, unexpected) {
			t.Errorf("unexpected report mentioning %q in:\n%s", unexpected, joined)
		}
	}
}

func TestDiscoverModules(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.mod":                    "module example.invalid/root\n\ngo 1.27.4\n",
		"services/b/go.mod":         "module example.invalid/b\n\ngo 1.27.4\n",
		"libs/a/go.mod":             "module example.invalid/a\n\ngo 1.27.4\n",
		".git/nested/go.mod":        "module example.invalid/git\n\ngo 1.27.4\n",
		"vendor/dep/go.mod":         "module example.invalid/vendor\n\ngo 1.27.4\n",
		"testdata/fixture/go.mod":   "module example.invalid/testdata\n\ngo 1.27.4\n",
		".module-check.1234/go.mod": "module example.invalid/hidden\n\ngo 1.27.4\n",
		".hidden/sub/go.mod":        "module example.invalid/hidden2\n\ngo 1.27.4\n",
	})

	got, err := DiscoverModules([]string{root, filepath.Join(root, "libs/a")})
	if err != nil {
		t.Fatalf("DiscoverModules: %v", err)
	}
	want := []string{
		filepath.Clean(root),
		filepath.Join(root, "libs", "a"),
		filepath.Join(root, "services", "b"),
	}
	if len(got) != len(want) {
		t.Fatalf("DiscoverModules got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d]=%q, want %q", i, got[i], want[i])
		}
	}

	// Symlinked root directory must be traversed cleanly.
	linkParent := t.TempDir()
	symlinkRoot := filepath.Join(linkParent, "repo-link")
	if err := os.Symlink(root, symlinkRoot); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}
	gotSym, err := DiscoverModules([]string{symlinkRoot})
	if err != nil {
		t.Fatalf("DiscoverModules(symlink): %v", err)
	}
	wantSym := []string{
		symlinkRoot,
		filepath.Join(symlinkRoot, "libs", "a"),
		filepath.Join(symlinkRoot, "services", "b"),
	}
	if len(gotSym) != len(wantSym) {
		t.Fatalf("DiscoverModules(symlink) got %v, want %v", gotSym, wantSym)
	}
	for i := range wantSym {
		if gotSym[i] != wantSym[i] {
			t.Errorf("gotSym[%d]=%q, want %q", i, gotSym[i], wantSym[i])
		}
	}

	if _, err := DiscoverModules([]string{t.TempDir()}); err == nil {
		t.Fatal("expected error when no go.mod files are found")
	}
}

func TestModernizeCheck(t *testing.T) {
	cleanDir := t.TempDir()
	writeFiles(t, cleanDir, map[string]string{
		"go.mod": "module example.invalid/modern\n\ngo 1.27.4\n",
		"lib.go": "package modern\n\nfunc Identity(v any) any { return v }\n",
	})
	cleanRes, err := Check(Options{
		Dir:            cleanDir,
		Level:          LevelStandard,
		Modernize:      true,
		SkipStandalone: true,
	})
	if err != nil {
		t.Fatalf("Check(clean modernize): %v", err)
	}
	if len(cleanRes.Problems) != 0 {
		t.Fatalf("expected clean modernize pass, got:\n%s", strings.Join(cleanRes.Problems, "\n"))
	}

	legacyDir := t.TempDir()
	writeFiles(t, legacyDir, map[string]string{
		"go.mod": "module example.invalid/legacy\n\ngo 1.27.4\n",
		"lib.go": `package legacy

func Identity(v interface{}) interface{} { return v }
`,
	})
	legacyRes, err := Check(Options{
		Dir:            legacyDir,
		Level:          LevelStandard,
		Modernize:      true,
		SkipStandalone: true,
	})
	if err != nil {
		t.Fatalf("Check(legacy modernize): %v", err)
	}
	joined := strings.Join(legacyRes.Problems, "\n")
	if !strings.Contains(joined, "[tools/modernize]") {
		t.Fatalf("expected [tools/modernize] for interface{}, got:\n%s", joined)
	}
}

func TestStandaloneTestArgsFlags(t *testing.T) {
	if got, want := standaloneTestArgs(false, false, "./..."), []string{"test", "-trimpath", "-mod=readonly", "./..."}; !slices.Equal(got, want) {
		t.Fatalf("default args = %v, want %v", got, want)
	}
	if got, want := standaloneTestArgs(true, false, "./..."), []string{"test", "-trimpath", "-mod=readonly", "-count=1", "./..."}; !slices.Equal(got, want) {
		t.Fatalf("noTestCache args = %v, want %v", got, want)
	}
	if got, want := standaloneTestArgs(false, true, "./internal/..."), []string{"test", "-trimpath", "-mod=readonly", "-vet=off", "./internal/..."}; !slices.Equal(got, want) {
		t.Fatalf("vetOff args = %v, want %v", got, want)
	}
	if got, want := standaloneTestArgs(true, true, "./..."), []string{"test", "-trimpath", "-mod=readonly", "-vet=off", "-count=1", "./..."}; !slices.Equal(got, want) {
		t.Fatalf("noTestCache+vetOff args = %v, want %v", got, want)
	}
}

func TestStandaloneTestCacheAndNoTestCache(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	modDir := t.TempDir()
	writeFiles(t, modDir, map[string]string{
		"go.mod":            "module example.invalid/cachedmod\n\ngo 1.27.4\n",
		"testdata/seed.txt": "v1\n",
		"lib.go":            "package cachedmod\n\nfunc Value() int { return 1 }\n",
		"lib_test.go": fmt.Sprintf(`package cachedmod

import (
	"net/http"
	"os"
	"testing"
)

func TestPing(t *testing.T) {
	t.Log(Value())
	if _, err := os.ReadFile("testdata/seed.txt"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(%q)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}
`, srv.URL),
	})

	// Backdate fixture mtimes so Go's test cache does not reject testdata as "too new".
	past := time.Now().Add(-time.Minute)
	_ = filepath.WalkDir(modDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			_ = os.Chtimes(path, past, past)
		}
		return nil
	})

	// Run 1 (cold): executes the standalone test once.
	if res, err := Check(Options{Dir: modDir, Level: LevelStrict}); err != nil || len(res.Problems) != 0 {
		t.Fatalf("run 1 failed: res=%+v err=%v", res, err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("after run 1: hits=%d, want 1", got)
	}

	// Run 2 (warm, default): hits Go's content-addressed test cache.
	if res, err := Check(Options{Dir: modDir, Level: LevelStrict}); err != nil || len(res.Problems) != 0 {
		t.Fatalf("run 2 failed: res=%+v err=%v", res, err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("after warm cached run 2: hits=%d, want 1", got)
	}

	// Run 3 (--no-test-cache): passes -count=1 and re-executes the test.
	if res, err := Check(Options{Dir: modDir, Level: LevelStrict, NoTestCache: true}); err != nil || len(res.Problems) != 0 {
		t.Fatalf("run 3 failed: res=%+v err=%v", res, err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("after --no-test-cache run 3: hits=%d, want 2", got)
	}

	// Run 4 (source edit): invalidates cache automatically even with caching enabled.
	writeFiles(t, modDir, map[string]string{
		"lib.go": "package cachedmod\n\nfunc Value() int { return 2 }\n",
	})
	if res, err := Check(Options{Dir: modDir, Level: LevelStrict}); err != nil || len(res.Problems) != 0 {
		t.Fatalf("run 4 failed: res=%+v err=%v", res, err)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("after source edit run 4: hits=%d, want 3", got)
	}
}

func TestStandaloneExcludeDirTestSingleAndMulti(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	modDir := t.TempDir()
	writeFiles(t, modDir, map[string]string{
		"go.mod":                     "module example.invalid/excl\n\ngo 1.27.4\n",
		"app/app.go":                 "package app\nfunc Name() string { return \"app\" }\n",
		"app/app_test.go":            "package app\nimport \"testing\"\nfunc TestApp(t *testing.T) { if Name() != \"app\" { t.Fatal() } }\n",
		"extra/extra.go":             "package extra\nfunc Tag() string { return \"extra\" }\n",
		"internal/core/core.go":      "package core\nfunc OK() bool { return true }\n",
		"internal/core/core_test.go": "package core\nimport \"testing\"\nfunc TestOK(t *testing.T) { if !OK() { t.Fatal() } }\n",
	})

	// Single --exclude-dir-test reuses staging in-place; running twice proves app/ is cleanly restored on run 2.
	for run := 1; run <= 2; run++ {
		res, err := Check(Options{
			Dir:             modDir,
			Level:           LevelStrict,
			ExcludeDirTests: []Pair{{Left: "app", Right: "./internal/..."}},
		})
		if err != nil || len(res.Problems) != 0 {
			t.Fatalf("single exclude run %d failed: res=%+v err=%v", run, res, err)
		}
	}

	// Multiple --exclude-dir-test rules run in isolated staging copies.
	res, err := Check(Options{
		Dir:   modDir,
		Level: LevelStrict,
		ExcludeDirTests: []Pair{
			{Left: "app", Right: "./internal/..."},
			{Left: "extra", Right: "./internal/..."},
		},
	})
	if err != nil || len(res.Problems) != 0 {
		t.Fatalf("multi exclude pass failed: res=%+v err=%v", res, err)
	}

	// Introduce a coupling from internal/core to extra/: single exclude of app/ still passes,
	// while multi exclude including extra/ must catch the violation.
	writeFiles(t, modDir, map[string]string{
		"internal/core/core.go": "package core\nimport \"example.invalid/excl/extra\"\nfunc OK() bool { return extra.Tag() == \"extra\" }\n",
	})
	res, err = Check(Options{
		Dir:   modDir,
		Level: LevelStrict,
		ExcludeDirTests: []Pair{
			{Left: "app", Right: "./internal/..."},
			{Left: "extra", Right: "./internal/..."},
		},
	})
	if err != nil {
		t.Fatalf("multi exclude fail check err: %v", err)
	}
	if joined := strings.Join(res.Problems, "\n"); !strings.Contains(joined, "standalone export without extra") {
		t.Fatalf("expected failure when excluding extra/, got:\n%s", joined)
	}
}
