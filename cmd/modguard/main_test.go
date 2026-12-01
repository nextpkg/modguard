package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIVersionAndHelp(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.HasPrefix(out.String(), "modguard ") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	for _, topic := range [][]string{{"help"}, {"help", "check"}, {"help", "footprint"}, {"help", "new"}, {"help", "sdk"}, {"help", "sdk", "check"}, {"check", "-h"}, {"footprint", "-h"}} {
		out.Reset()
		errBuf.Reset()
		if code := run(topic, &out, &errBuf); code != 0 {
			t.Fatalf("help %v exit=%d stderr=%s", topic, code, errBuf.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"nonexistent"}, &out, &errBuf); code != 2 {
		t.Fatalf("unknown command exit=%d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--bogus-flag"}, &out, &errBuf); code != 2 {
		t.Fatalf("unknown flag exit=%d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"help", "sdk", "bogus"}, &out, &errBuf); code != 2 {
		t.Fatalf("help sdk bogus exit=%d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--jobs", "-1"}, &out, &errBuf); code != 2 {
		t.Fatalf("check --jobs -1 exit=%d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"sdk", "check", "--jobs", "-1"}, &out, &errBuf); code != 2 {
		t.Fatalf("sdk check --jobs -1 exit=%d, want 2", code)
	}
}

func TestCLINewAndMultiDirInterleavedCheck(t *testing.T) {
	tmp := t.TempDir()
	var out, errBuf bytes.Buffer

	// Scaffold a service and a library.
	if code := run([]string{"new", "--kind", "service", "--dir", tmp, "--name", "alpha", "--module", "example.invalid/alpha"}, &out, &errBuf); code != 0 {
		t.Fatalf("new service exit=%d stderr=%s", code, errBuf.String())
	}
	if code := run([]string{"new", "--kind", "lib", "--dir", tmp, "--name", "beta", "--module", "example.invalid/beta"}, &out, &errBuf); code != 0 {
		t.Fatalf("new lib exit=%d stderr=%s", code, errBuf.String())
	}

	// Interleaved flags + multi-dir + repeated --allow-env flags.
	out.Reset()
	errBuf.Reset()
	alphaDir := filepath.Join(tmp, "alpha")
	betaDir := filepath.Join(tmp, "beta")
	code := run([]string{
		"check",
		alphaDir, betaDir,
		"--level", "strict",
		"--jobs", "2",
		"--no-test-cache",
		"--allow-env", "LISTEN_ADDR",
		"--allow-env", "EXTRA_KEY",
		"--with-tools",
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("check exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "example.invalid/alpha (strict) passed") || !strings.Contains(out.String(), "example.invalid/beta (strict) passed") {
		t.Fatalf("unexpected stdout:\n%s", out.String())
	}
}

func TestCLISDKNewAndCheck(t *testing.T) {
	tmp := t.TempDir()
	sdksDir := filepath.Join(tmp, "sdks")
	if err := os.MkdirAll(sdksDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdksDir, "go.mod"), []byte("module example.invalid/sdks\n\ngo 1.27.4\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := run([]string{"sdk", "new", "--kind", "single", "--name", "ping", "--op", "Send", sdksDir}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("sdk new exit=%d stderr=%s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"sdk", "check", "--skip-standalone", "--jobs", "2", "--no-test-cache", sdksDir}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("sdk check exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "1 SDK(s) passed") {
		t.Fatalf("unexpected sdk check stdout: %q", out.String())
	}
}

func TestCLISkillLifecycle(t *testing.T) {
	repo := t.TempDir()
	var out, errBuf bytes.Buffer

	if code := run([]string{"skill", "install", repo}, &out, &errBuf); code != 0 {
		t.Fatalf("skill install exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "installed modguard skill") {
		t.Fatalf("unexpected install stdout: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"skill", "update", repo}, &out, &errBuf); code != 0 {
		t.Fatalf("skill update exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "updated modguard skill") {
		t.Fatalf("unexpected update stdout: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"skill", "remove", repo}, &out, &errBuf); code != 0 {
		t.Fatalf("skill remove exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "removed modguard skill") {
		t.Fatalf("unexpected remove stdout: %q", out.String())
	}
}

func TestCLIDiscoverHygieneAndFootprint(t *testing.T) {
	tmp := t.TempDir()
	var out, errBuf bytes.Buffer

	if code := run([]string{"new", "--kind", "lib", "--dir", tmp, "--name", "alpha", "--module", "example.invalid/alpha"}, &out, &errBuf); code != 0 {
		t.Fatalf("new alpha exit=%d stderr=%s", code, errBuf.String())
	}
	if code := run([]string{"new", "--kind", "lib", "--dir", tmp, "--name", "beta", "--module", "example.invalid/beta"}, &out, &errBuf); code != 0 {
		t.Fatalf("new beta exit=%d stderr=%s", code, errBuf.String())
	}

	// Hidden dir module must be ignored by --discover.
	hiddenMod := filepath.Join(tmp, ".module-check.999")
	if err := os.MkdirAll(hiddenMod, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hiddenMod, "go.mod"), []byte("module example.invalid/hidden\n\ngo 1.27.4\n"), 0644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	code := run([]string{
		"check",
		"--discover",
		"--level", "standard",
		"--stdlib-only",
		"--forbid-transitive-import", "net/http,database/sql",
		"--forbid-subpkg-only-deps",
		"--check-api-hygiene",
		"--modernize",
		tmp,
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("discover check exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "example.invalid/alpha (standard) passed") || !strings.Contains(out.String(), "example.invalid/beta (standard) passed") {
		t.Fatalf("unexpected discover stdout:\n%s", out.String())
	}
	if strings.Contains(out.String(), "example.invalid/hidden") {
		t.Fatalf("hidden module should not have been discovered:\n%s", out.String())
	}

	// Footprint pass within budget.
	alphaDir := filepath.Join(tmp, "alpha")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"footprint", "--max-mb", "10", "--top", "5", alphaDir}, &out, &errBuf); code != 0 {
		t.Fatalf("footprint pass exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "modguard footprint: example.invalid/alpha") || !strings.Contains(out.String(), "(PASS)") {
		t.Fatalf("unexpected footprint stdout:\n%s", out.String())
	}

	// Footprint fails with exit 1 when budget is exceeded.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"footprint", "--max-mb", "0.01", alphaDir}, &out, &errBuf); code != 1 {
		t.Fatalf("footprint budget fail exit=%d, want 1; stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "footprint budget exceeded") {
		t.Fatalf("expected budget exceeded error, got stderr=%q", errBuf.String())
	}

	// Non-finite --max-mb values must exit with usage code 2.
	for _, bad := range []string{"NaN", "+Inf", "-Inf"} {
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"footprint", "--max-mb", bad, alphaDir}, &out, &errBuf); code != 2 {
			t.Fatalf("footprint --max-mb=%s exit=%d, want 2; stderr=%s", bad, code, errBuf.String())
		}
	}

	// Invalid check flags with --discover must exit 2 before filesystem discovery fails.
	emptyDir := t.TempDir()
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--discover", "--level", "bogus", emptyDir}, &out, &errBuf); code != 2 {
		t.Fatalf("check --discover --level bogus exit=%d, want 2; stderr=%s", code, errBuf.String())
	}

	// Footprint --tags passes build tags through to list, symbol inspection, and build.
	taggedDir := filepath.Join(tmp, "tagged")
	if err := os.MkdirAll(taggedDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taggedDir, "go.mod"), []byte("module example.invalid/tagged\n\ngo 1.27.4\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taggedDir, "base.go"), []byte("package tagged\nfunc Base() int { return 1 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taggedDir, "extra.go"), []byte("//go:build extra\n\npackage tagged\nimport \"net/http\"\nfunc Fetch(u string) (*http.Response, error) { return http.Get(u) }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"footprint", "--tags", "extra", "--top", "5", taggedDir}, &out, &errBuf); code != 0 {
		t.Fatalf("footprint --tags extra exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "Build tags:         extra") || !strings.Contains(out.String(), "Heavyweight stdlib:") || !strings.Contains(out.String(), "net/http") {
		t.Fatalf("unexpected footprint --tags stdout:\n%s", out.String())
	}
}
