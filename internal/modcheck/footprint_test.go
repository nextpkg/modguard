package modcheck

import (
	"bytes"
	"path/filepath"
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
