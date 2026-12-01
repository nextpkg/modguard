package staging

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAcquireDeterministicAndLockContentionFallback(t *testing.T) {
	cacheRoot := t.TempDir()
	repoRoot := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheRoot)

	key := filepath.Join(repoRoot, "svc")
	d1, err := Acquire("standalone", key, repoRoot)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if !d1.persistent {
		if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
			t.Fatalf("expected persistent staging dir on %s, got ephemeral %s", runtime.GOOS, d1.Path)
		}
	}
	resolvedCache, err := resolvePath(cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	if d1.persistent && !strings.HasPrefix(d1.Path, filepath.Join(resolvedCache, "modguard", "standalone")+string(os.PathSeparator)) {
		t.Fatalf("unexpected deterministic path: %s (cache root %s)", d1.Path, resolvedCache)
	}

	// While d1 holds the lock, a second Acquire for the same key must fall back to an ephemeral temp dir.
	d2, err := Acquire("standalone", key, repoRoot)
	if err != nil {
		_ = d1.Close()
		t.Fatalf("contended Acquire: %v", err)
	}
	if d1.persistent && d2.persistent {
		_ = d2.Close()
		_ = d1.Close()
		t.Fatalf("expected contended Acquire to fall back to ephemeral temp dir, got persistent %s", d2.Path)
	}
	if d2.Path == d1.Path {
		_ = d2.Close()
		_ = d1.Close()
		t.Fatalf("contended Acquire returned same path as active lock holder: %s", d2.Path)
	}
	ephemeralPath := d2.Path
	if err := d2.Close(); err != nil {
		_ = d1.Close()
		t.Fatalf("close d2: %v", err)
	}
	if !d2.persistent {
		if _, err := os.Stat(ephemeralPath); !os.IsNotExist(err) {
			_ = d1.Close()
			t.Fatalf("expected ephemeral fallback dir %s to be removed on Close, stat err=%v", ephemeralPath, err)
		}
	}

	firstPath := d1.Path
	if err := d1.Close(); err != nil {
		t.Fatalf("close d1: %v", err)
	}

	// After d1 releases its lock, a subsequent Acquire must reuse the exact same deterministic path.
	if d1.persistent {
		d3, err := Acquire("standalone", key, repoRoot)
		if err != nil {
			t.Fatalf("third Acquire: %v", err)
		}
		defer d3.Close()
		if !d3.persistent || d3.Path != firstPath {
			t.Fatalf("expected deterministic reuse of %s, got persistent=%v path=%s", firstPath, d3.persistent, d3.Path)
		}
	}
}

func TestAcquireRejectsInRepoXDGCacheHome(t *testing.T) {
	repoRoot := t.TempDir()
	inRepoCache := filepath.Join(repoRoot, ".cache")
	t.Setenv("XDG_CACHE_HOME", inRepoCache)

	d, err := Acquire("standalone", filepath.Join(repoRoot, "mod"), repoRoot)
	if err != nil {
		t.Fatalf("Acquire with in-repo XDG_CACHE_HOME: %v", err)
	}
	defer d.Close()

	if d.persistent {
		t.Fatalf("expected fallback to ephemeral temp dir when XDG_CACHE_HOME is inside repo, got persistent %s", d.Path)
	}
	resolvedRepo, err := resolvePath(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	if isInsideDir(d.Path, resolvedRepo) {
		t.Fatalf("staging dir %s must not be inside repo %s", d.Path, resolvedRepo)
	}
	if _, err := os.Stat(inRepoCache); !os.IsNotExist(err) {
		t.Fatalf("in-repo XDG_CACHE_HOME %s must not be created", inRepoCache)
	}
}

func TestAcquireFailsWhenBothCacheAndTempAreInsideRepo(t *testing.T) {
	repoRoot := t.TempDir()
	inRepoCache := filepath.Join(repoRoot, ".cache")
	inRepoTmp := filepath.Join(repoRoot, ".tmp")
	if err := os.MkdirAll(inRepoTmp, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", inRepoCache)
	t.Setenv("TMPDIR", inRepoTmp)

	if _, err := Acquire("standalone", filepath.Join(repoRoot, "mod"), repoRoot); err == nil {
		t.Fatal("expected error when both cache dir and TMPDIR are inside repo")
	}
}

func TestSyncTreeStaleCleanupMtimePreservationAndSameLengthEdits(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "stage")

	write := func(root, rel, content string, mtime time.Time) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		if !mtime.IsZero() {
			if err := os.Chtimes(full, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
	}

	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	write(src, "go.mod", "module example.invalid/sync\n\ngo 1.27.4\n", past)
	write(src, "keep.go", "package sync\nconst Val = 1\n", past)
	write(src, "obsolete/old.go", "package obsolete\n", past)
	write(src, "nested/go.mod", "module example.invalid/nested\n", past)
	write(src, "nested/n.go", "package nested\n", past)
	write(src, ".git/HEAD", "ref: refs/heads/main\n", past)

	opts := SyncOptions{
		SkipDirs:          map[string]bool{".git": true},
		SkipNestedModules: true,
		Keep:              map[string]bool{"synthetic.txt": true},
	}
	write(dst, "synthetic.txt", "keep-me", past)
	write(dst, "stale_root.go", "package stale\n", past)

	if err := SyncTree(src, dst, opts); err != nil {
		t.Fatalf("first SyncTree: %v", err)
	}

	// Verify skipped dirs, nested modules, and stale files are absent, while Keep is preserved.
	for _, absent := range []string{".git", "nested", "stale_root.go"} {
		if _, err := os.Stat(filepath.Join(dst, absent)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be absent in dst, stat err=%v", absent, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "synthetic.txt")); err != nil {
		t.Fatalf("expected Keep file synthetic.txt to remain: %v", err)
	}
	info1, err := os.Stat(filepath.Join(dst, "keep.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !info1.ModTime().Equal(past) {
		t.Fatalf("expected preserved mtime %v, got %v", past, info1.ModTime())
	}

	// Remove obsolete/ from src and apply a same-length content edit with identical mtime to keep.go.
	if err := os.RemoveAll(filepath.Join(src, "obsolete")); err != nil {
		t.Fatal(err)
	}
	write(src, "keep.go", "package sync\nconst Val = 2\n", past)

	if err := SyncTree(src, dst, opts); err != nil {
		t.Fatalf("second SyncTree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "obsolete")); !os.IsNotExist(err) {
		t.Fatalf("expected deleted directory obsolete/ to be pruned from dst, stat err=%v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "keep.go"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "package sync\nconst Val = 2\n" {
		t.Fatalf("same-length content edit not synced; got %q", string(got))
	}
}
