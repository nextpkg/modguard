package modcheck

import (
	"bytes"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestFootprintLibraryMinimalAndHeavyStdlib(t *testing.T) {
	// 1. Minimal pure stdlib library.
	minDir := t.TempDir()
	writeFiles(t, minDir, map[string]string{
		"go.mod": "module example.invalid/minlib\n\ngo 1.27.4\n",
		"lib.go": `package minlib

func Add(a, b int) int { return a + b }
`,
	})

	minRes, err := Footprint(FootprintOptions{
		Dir:   minDir,
		Pkg:   ".",
		MaxMB: 10.0,
		Top:   5,
	})
	if err != nil {
		t.Fatalf("Footprint(minlib): %v", err)
	}
	if minRes.IsMain {
		t.Fatalf("expected library (IsMain=false), got IsMain=true")
	}
	if minRes.StrippedBytes <= 0 || minRes.StrippedMiB <= 0 {
		t.Fatalf("expected positive stripped size, got %d bytes", minRes.StrippedBytes)
	}
	if minRes.BudgetExceeded {
		t.Fatalf("expected minlib %.2f MiB to be within 10.0 MiB budget", minRes.StrippedMiB)
	}
	if len(minRes.HeavyweightStdlib) != 0 {
		t.Fatalf("expected zero heavyweight stdlib pull-ins, got %v", minRes.HeavyweightStdlib)
	}
	if len(minRes.TopPackages) == 0 || len(minRes.TopPackages) > 5 {
		t.Fatalf("expected 1..5 top packages, got %d", len(minRes.TopPackages))
	}

	var report bytes.Buffer
	FormatFootprint(&report, minRes)
	out := report.String()
	for _, want := range []string{"modguard footprint: example.invalid/minlib (library, synthetic main)", "Stripped size:", "Budget (--max-mb):  10.00 MiB (PASS)", "Top "} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}

	// 2. Library pulling in net/http (and transitively crypto/tls) + tight budget failure.
	heavyDir := t.TempDir()
	writeFiles(t, heavyDir, map[string]string{
		"go.mod": "module example.invalid/heavylib\n\ngo 1.27.4\n",
		"fetch.go": `package heavylib

import "net/http"

func Fetch(u string) (*http.Response, error) {
	return http.Get(u)
}
`,
	})
	heavyRes, err := Footprint(FootprintOptions{
		Dir:   heavyDir,
		Pkg:   ".",
		MaxMB: 0.01,
		Top:   8,
	})
	if err != nil {
		t.Fatalf("Footprint(heavylib): %v", err)
	}
	if !heavyRes.BudgetExceeded {
		t.Fatalf("expected budget exceeded for 0.01 MiB limit, got %.2f MiB", heavyRes.StrippedMiB)
	}
	if !slices.Contains(heavyRes.HeavyweightStdlib, "net/http") {
		t.Fatalf("expected net/http in HeavyweightStdlib, got %v", heavyRes.HeavyweightStdlib)
	}
	if !slices.Contains(heavyRes.HeavyweightStdlib, "crypto/tls") {
		t.Fatalf("expected crypto/tls in HeavyweightStdlib, got %v", heavyRes.HeavyweightStdlib)
	}
	if heavyRes.StrippedBytes <= minRes.StrippedBytes {
		t.Fatalf("expected heavylib (%d bytes) to be larger than minlib (%d bytes)", heavyRes.StrippedBytes, minRes.StrippedBytes)
	}

	report.Reset()
	FormatFootprint(&report, heavyRes)
	if !strings.Contains(report.String(), "Heavyweight stdlib:") || !strings.Contains(report.String(), "EXCEEDED") {
		t.Fatalf("expected Heavyweight stdlib and EXCEEDED in report:\n%s", report.String())
	}
}

func TestFootprintAutoSelectCmdMain(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.invalid/cliapp\n\ngo 1.27.4\n",
		"cmd/alpha/main.go": `package main

func main() { println("alpha") }
`,
		"cmd/beta/main.go": `package main

func main() { println("beta") }
`,
	})

	// Root has no Go files; default --pkg=. should deterministically auto-select ./cmd/alpha.
	res, err := Footprint(FootprintOptions{
		Dir: dir,
		Pkg: ".",
		Top: 5,
	})
	if err != nil {
		t.Fatalf("Footprint(auto cmd): %v", err)
	}
	if !res.IsMain {
		t.Fatalf("expected IsMain=true")
	}
	if res.TargetPackage != "example.invalid/cliapp/cmd/alpha" {
		t.Fatalf("TargetPackage = %q, want example.invalid/cliapp/cmd/alpha", res.TargetPackage)
	}
	if res.StrippedBytes <= 0 || len(res.TopPackages) == 0 {
		t.Fatalf("expected valid size and top packages, got %+v", res)
	}

	// Explicit --pkg selects ./cmd/beta.
	resBeta, err := Footprint(FootprintOptions{
		Dir: dir,
		Pkg: "./cmd/beta",
		Top: 3,
	})
	if err != nil {
		t.Fatalf("Footprint(cmd/beta): %v", err)
	}
	if resBeta.TargetPackage != "example.invalid/cliapp/cmd/beta" {
		t.Fatalf("TargetPackage = %q, want example.invalid/cliapp/cmd/beta", resBeta.TargetPackage)
	}

	// Empty module without root Go files or ./cmd/... fails cleanly.
	emptyDir := t.TempDir()
	writeFiles(t, emptyDir, map[string]string{
		"go.mod": "module example.invalid/empty\n\ngo 1.27.4\n",
	})
	if _, err := Footprint(FootprintOptions{Dir: emptyDir, Pkg: "."}); err == nil {
		t.Fatal("expected error for module with no buildable packages")
	}
}

func TestFootprintLibraryWithExternalReplace(t *testing.T) {
	ws := t.TempDir()
	writeFiles(t, ws, map[string]string{
		"dep/go.mod": "module example.invalid/dep\n\ngo 1.27.4\n",
		"dep/dep.go": "package dep\nfunc Value() string { return \"dep\" }\n",
		"lib/go.mod": "module example.invalid/lib\n\ngo 1.27.4\n\nrequire example.invalid/dep v0.0.0\n\nreplace example.invalid/dep => ../dep\n",
		"lib/lib.go": "package lib\nimport \"example.invalid/dep\"\nfunc Read() string { return dep.Value() }\n",
	})

	res, err := Footprint(FootprintOptions{
		Dir: filepath.Join(ws, "lib"),
		Pkg: ".",
		Top: 5,
	})
	if err != nil {
		t.Fatalf("Footprint(lib with replace): %v", err)
	}
	if res.StrippedBytes <= 0 {
		t.Fatalf("expected positive stripped size, got %d", res.StrippedBytes)
	}
}

func TestExtractPackageFromSymbol(t *testing.T) {
	cases := []struct {
		sym  string
		want string
	}{
		{"go/types.(*Checker).builtin", "go/types"},
		{"golang.org/x/mod/modfile.(*File).add", "golang.org/x/mod/modfile"},
		{"internal/sync..dict.entry[*internal/abi.Type,interface {}]", "internal/sync"},
		{"gopkg.in/yaml%2ev3.Unmarshal", "gopkg.in/yaml.v3"},
		{"crypto/internal/entropy/v1%2e0%2e0._K", "crypto/internal/entropy/v1.0.0"},
		{"main.main", "main"},
		{"runtime.mallocgc", "runtime"},
		{"runtime.pclntab", ""},
		{"runtime.rodata", ""},
		{"runtime.egcdata", ""},
		{"runtime.erodata", ""},
		{"runtime.typelink", ""},
		{"runtime.itablink", ""},
		{"runtime.end", ""},
		{"runtime.gcbits.01", ""},
		{"type:.eq.foo/bar.Baz", ""},
		{"go:func.*", ""},
		{"$f32.358637bd", ""},
		{"_type:*", ""},
	}
	for _, tc := range cases {
		if got := extractPackageFromSymbol(tc.sym); got != tc.want {
			t.Errorf("extractPackageFromSymbol(%q) = %q, want %q", tc.sym, got, tc.want)
		}
	}
}

func TestFootprintV2SpacesConstraintsInternalAndValidation(t *testing.T) {
	// 1. v2 module inside a directory containing spaces, with exclude directive,
	// generic type-constraint interfaces, and a struct method alongside a helper func.
	v2Dir := filepath.Join(t.TempDir(), "path with spaces", "v2mod")
	writeFiles(t, v2Dir, map[string]string{
		"go.mod": "module example.invalid/v2lib/v2\n\ngo 1.27.4\n\nexclude example.invalid/broken v1.0.0\n",
		"lib.go": `package v2lib

type Number interface {
	~int | ~float64
}

type Comp interface {
	comparable
}

type NumberAlias = Number

type Box[T Number] struct{ V T }

type Worker struct{}

func (Worker) Run() string { return "work" }

func Helper() int { return 1 }

var DefaultWorker Worker
`,
	})
	res, err := Footprint(FootprintOptions{
		Dir: v2Dir,
		Pkg: ".",
		Top: 5,
	})
	if err != nil {
		t.Fatalf("Footprint(v2 + spaces + constraints): %v", err)
	}
	if res.TargetPackage != "example.invalid/v2lib/v2" || res.StrippedBytes <= 0 {
		t.Fatalf("unexpected v2 footprint result: %+v", res)
	}

	// 2. Targeting a non-main internal/ package must return a clear error.
	intDir := t.TempDir()
	writeFiles(t, intDir, map[string]string{
		"go.mod":                "module example.invalid/intmod\n\ngo 1.27.4\n",
		"internal/core/core.go": "package core\nfunc Run() {}\n",
		"cmd/tool/main.go":      "package main\nimport \"example.invalid/intmod/internal/core\"\nfunc main() { core.Run() }\n",
	})
	if _, err := Footprint(FootprintOptions{Dir: intDir, Pkg: "./internal/core"}); err == nil || !strings.Contains(err.Error(), "internal package") {
		t.Fatalf("expected internal package error, got: %v", err)
	}

	// 3. Reject NaN, +Inf, -Inf, and negative --max-mb.
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -0.5} {
		if _, err := Footprint(FootprintOptions{Dir: v2Dir, MaxMB: bad}); err == nil {
			t.Errorf("expected error for --max-mb=%v", bad)
		}
	}
}

func TestAggregateNMByPackageDedupAndMarkers(t *testing.T) {
	nmOut := strings.Join([]string{
		// Duplicate addresses in the same section must only be counted once.
		"100001000 1000 T pkg/alpha.FuncA",
		"100001000 1000 T pkg/alpha.FuncAAlias",
		// Real ELF rodata symbol (including generic dict with accurate st_size) is counted normally.
		"100002000 64 R pkg/gamma..dict.Box[int]",
		// Runtime section markers must be filtered out and not swallow a real symbol at same addr.
		"100003000 2000 R runtime.erodata",
		"100003000 500 R pkg/beta.Table",
		// BSS must be ignored.
		"100004000 33554432 B crypto/internal/fips140/drbg.memory",
	}, "\n")

	top, total := aggregateNMByPackage(nmOut, 10)
	if total != 1564 {
		t.Fatalf("total=%d, want 1564 (top=%+v)", total, top)
	}
	if len(top) != 3 ||
		top[0].Package != "pkg/alpha" || top[0].Bytes != 1000 ||
		top[1].Package != "pkg/beta" || top[1].Bytes != 500 ||
		top[2].Package != "pkg/gamma" || top[2].Bytes != 64 {
		t.Fatalf("unexpected top packages: %+v", top)
	}
}

func TestFootprintDefaultLinuxAndGOOSOverride(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.invalid/platformlib\n\ngo 1.27.4\n",
		"lib.go": "package platformlib\n\nfunc Hello() string { return \"hi\" }\n",
	})

	// 1. Default (GOOS unset, CGO_ENABLED unset) targets linux (ELF).
	t.Setenv("GOOS", "")
	t.Setenv("CGO_ENABLED", "0")
	defaultRes, err := Footprint(FootprintOptions{Dir: dir, Pkg: ".", Top: 5})
	if err != nil {
		t.Fatalf("Footprint(default linux): %v", err)
	}
	if defaultRes.TargetOS != "linux" {
		t.Fatalf("TargetOS = %q, want linux", defaultRes.TargetOS)
	}
	if defaultRes.TargetArch == "" {
		t.Fatal("expected non-empty TargetArch")
	}
	var report bytes.Buffer
	FormatFootprint(&report, defaultRes)
	if !strings.Contains(report.String(), "Target:             linux/"+defaultRes.TargetArch) {
		t.Fatalf("expected Target line in report:\n%s", report.String())
	}

	// 2. Explicit GOOS override is honored.
	t.Setenv("GOOS", runtime.GOOS)
	overrideRes, err := Footprint(FootprintOptions{Dir: dir, Pkg: ".", Top: 5})
	if err != nil {
		t.Fatalf("Footprint(GOOS=%s): %v", runtime.GOOS, err)
	}
	if overrideRes.TargetOS != runtime.GOOS {
		t.Fatalf("TargetOS = %q, want %s", overrideRes.TargetOS, runtime.GOOS)
	}

	// 3. Explicit CGO_ENABLED=1 with unset GOOS does not force GOOS=linux.
	t.Setenv("CGO_ENABLED", "1")
	t.Setenv("GOOS", "")
	env := footprintEnv()
	for _, kv := range env {
		if kv == "GOOS=linux" {
			t.Fatalf("footprintEnv() must not force GOOS=linux when CGO_ENABLED=1")
		}
	}
}

func TestFootprintBuildTags(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.invalid/taggedlib\n\ngo 1.27.4\n",
		"core.go": `package taggedlib

func Base(a, b int) int { return a + b }
`,
		"extra.go": `//go:build extra

package taggedlib

import "net/http"

func ExtraFetch(u string) (*http.Response, error) {
	return http.Get(u)
}
`,
	})

	baseRes, err := Footprint(FootprintOptions{
		Dir: dir,
		Pkg: ".",
		Top: 5,
	})
	if err != nil {
		t.Fatalf("Footprint(base): %v", err)
	}
	if baseRes.BuildTags != "" {
		t.Fatalf("expected empty BuildTags, got %q", baseRes.BuildTags)
	}
	if len(baseRes.HeavyweightStdlib) != 0 {
		t.Fatalf("expected zero heavyweight stdlib without tags, got %v", baseRes.HeavyweightStdlib)
	}

	taggedRes, err := Footprint(FootprintOptions{
		Dir:  dir,
		Pkg:  ".",
		Tags: "extra",
		Top:  5,
	})
	if err != nil {
		t.Fatalf("Footprint(tags=extra): %v", err)
	}
	if taggedRes.BuildTags != "extra" {
		t.Fatalf("BuildTags = %q, want extra", taggedRes.BuildTags)
	}
	if !slices.Contains(taggedRes.HeavyweightStdlib, "net/http") {
		t.Fatalf("expected net/http in HeavyweightStdlib with --tags extra, got %v", taggedRes.HeavyweightStdlib)
	}
	if taggedRes.StrippedBytes <= baseRes.StrippedBytes {
		t.Fatalf("expected tagged binary (%d bytes) to be larger than base binary (%d bytes)", taggedRes.StrippedBytes, baseRes.StrippedBytes)
	}

	var report bytes.Buffer
	FormatFootprint(&report, taggedRes)
	if !strings.Contains(report.String(), "Build tags:         extra") {
		t.Fatalf("expected Build tags line in report:\n%s", report.String())
	}
}
