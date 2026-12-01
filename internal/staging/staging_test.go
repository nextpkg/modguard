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

func TestSyncTreeSymlinksAndTypeTransitions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "precious.txt")
	if err := os.WriteFile(outsideFile, []byte("untouched-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideDir := filepath.Join(outside, "precious-dir")
	outsideDirFile := filepath.Join(outsideDir, "nested.txt")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideDirFile, []byte("untouched-dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "stage")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}

	// Pre-populate dst with symlinks pointing to outside file and outside dir,
	// plus entries that will transition file <-> dir.
	if err := os.Symlink(outsideFile, filepath.Join(dst, "file.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(dst, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(dst, "stale-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dst, "dir-to-file"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "dir-to-file", "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "file-to-dir"), []byte("was-file"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Populate src with regular file, directory, and flipped types.
	if err := os.WriteFile(filepath.Join(src, "file.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "in.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "dir-to-file"), []byte("now-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "file-to-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "file-to-dir", "child.go"), []byte("package child\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SyncTree(src, dst, SyncOptions{}); err != nil {
		t.Fatalf("SyncTree: %v", err)
	}

	// Verify symlinks were replaced by real files/dirs and outside targets were NOT modified or deleted.
	if fi, err := os.Lstat(filepath.Join(dst, "file.go")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("expected dst/file.go to be regular file, info=%v err=%v", fi, err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "sub")); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected dst/sub to be real dir, info=%v err=%v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "stale-link")); !os.IsNotExist(err) {
		t.Fatalf("expected stale-link to be pruned, err=%v", err)
	}
	if got, err := os.ReadFile(outsideFile); err != nil || string(got) != "untouched-file" {
		t.Fatalf("outside file was modified/deleted: got=%q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(outsideDirFile); err != nil || string(got) != "untouched-dir" {
		t.Fatalf("outside dir file was modified/deleted: got=%q err=%v", string(got), err)
	}

	// Verify file <-> dir transitions succeeded cleanly.
	if got, err := os.ReadFile(filepath.Join(dst, "dir-to-file")); err != nil || string(got) != "now-file" {
		t.Fatalf("dir-to-file transition failed: got=%q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "file-to-dir", "child.go")); err != nil || string(got) != "package child\n" {
		t.Fatalf("file-to-dir transition failed: got=%q err=%v", string(got), err)
	}
}

func TestSyncTreeReadOnlyAndSimultaneousModeContentChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are not enforced on Windows")
	}

	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "stage")
	past := time.Now().Add(-time.Hour).Truncate(time.Second)

	roSrc := filepath.Join(src, "ro.txt")
	if err := os.WriteFile(roSrc, []byte("ro-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(roSrc, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roSrc, 0o444); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(roSrc, 0o600) }()

	scriptSrc := filepath.Join(src, "run.sh")
	if err := os.WriteFile(scriptSrc, []byte("#!/bin/sh\necho v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(scriptSrc, past, past); err != nil {
		t.Fatal(err)
	}

	// Initial sync creates read-only ro.txt (preserving mtime and 0444 mode) and 0644 run.sh.
	if err := SyncTree(src, dst, SyncOptions{}); err != nil {
		t.Fatalf("first SyncTree: %v", err)
	}
	roDst := filepath.Join(dst, "ro.txt")
	roInfo, err := os.Stat(roDst)
	if err != nil {
		t.Fatal(err)
	}
	if roInfo.Mode().Perm() != 0o444 {
		t.Fatalf("expected ro.txt mode 0444, got %04o", roInfo.Mode().Perm())
	}
	if !roInfo.ModTime().Equal(past) {
		t.Fatalf("expected ro.txt mtime %v, got %v", past, roInfo.ModTime())
	}

	// Replace read-only ro.txt content (still 0444) AND simultaneously change run.sh content + mode 0644 -> 0755.
	if err := os.Chmod(roSrc, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(roSrc, []byte("ro-v2-updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roSrc, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scriptSrc, []byte("#!/bin/sh\necho v2-exec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scriptSrc, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := SyncTree(src, dst, SyncOptions{}); err != nil {
		t.Fatalf("second SyncTree: %v", err)
	}
	if got, err := os.ReadFile(roDst); err != nil || string(got) != "ro-v2-updated" {
		t.Fatalf("read-only replacement failed: got=%q err=%v", string(got), err)
	}
	if fi, err := os.Stat(roDst); err != nil || fi.Mode().Perm() != 0o444 {
		t.Fatalf("expected replaced ro.txt mode 0444, got %04o err=%v", fi.Mode().Perm(), err)
	}

	scriptDst := filepath.Join(dst, "run.sh")
	if got, err := os.ReadFile(scriptDst); err != nil || string(got) != "#!/bin/sh\necho v2-exec\n" {
		t.Fatalf("script content update failed: got=%q err=%v", string(got), err)
	}
	if fi, err := os.Stat(scriptDst); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("expected simultaneous content+mode update to 0755, got %04o err=%v", fi.Mode().Perm(), err)
	}

	// Remove ro.txt from src and verify read-only file is cleanly pruned from dst.
	if err := os.Chmod(roSrc, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(roSrc); err != nil {
		t.Fatal(err)
	}
	if err := SyncTree(src, dst, SyncOptions{}); err != nil {
		t.Fatalf("third SyncTree (prune read-only): %v", err)
	}
	if _, err := os.Stat(roDst); !os.IsNotExist(err) {
		t.Fatalf("expected pruned ro.txt to be removed, stat err=%v", err)
	}
}

func TestAcquireCacheBoundaryHardeningAndPermissions(t *testing.T) {
	base := t.TempDir()

	// 1. Sibling prefix /repo vs /repo-cache must NOT collide (persistent staging allowed + 0700 perms).
	repoDir := filepath.Join(base, "repo")
	siblingCache := filepath.Join(base, "repo-cache")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", siblingCache)
	d, err := Acquire("standalone", filepath.Join(repoDir, "mod"), repoDir)
	if err != nil {
		t.Fatalf("sibling cache Acquire: %v", err)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if !d.persistent {
			_ = d.Close()
			t.Fatalf("expected sibling cache %s to be accepted as persistent for repo %s", siblingCache, repoDir)
		}
		if fi, err := os.Stat(d.Path); err != nil || fi.Mode().Perm() != 0o700 {
			_ = d.Close()
			t.Fatalf("expected persistent staging dir mode 0700, got %04o err=%v", fi.Mode().Perm(), err)
		}
		if fi, err := os.Stat(filepath.Dir(d.Path)); err != nil || fi.Mode().Perm() != 0o700 {
			_ = d.Close()
			t.Fatalf("expected persistent namespace dir mode 0700, got %04o err=%v", fi.Mode().Perm(), err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Ancestor XDG_CACHE_HOME where repoRoot == <cache>/modguard must be rejected.
	ancestorCache := filepath.Join(base, "ancestor")
	modguardRepo := filepath.Join(ancestorCache, "modguard")
	if err := os.MkdirAll(modguardRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", ancestorCache)
	d2, err := Acquire("standalone", filepath.Join(modguardRepo, "svc"), modguardRepo)
	if err != nil {
		t.Fatalf("ancestor cache Acquire: %v", err)
	}
	defer d2.Close()
	if d2.persistent {
		t.Fatalf("expected fallback when <cache>/modguard == repoRoot, got persistent %s", d2.Path)
	}
	resolvedModguardRepo, err := resolvePath(modguardRepo)
	if err != nil {
		t.Fatal(err)
	}
	if isInsideDir(d2.Path, resolvedModguardRepo) {
		t.Fatalf("staging dir %s must not be inside repo %s", d2.Path, resolvedModguardRepo)
	}

	// 3. Symlinked XDG_CACHE_HOME pointing into repoRoot must be rejected.
	if runtime.GOOS != "windows" {
		inRepoTarget := filepath.Join(repoDir, "hidden-cache")
		if err := os.MkdirAll(inRepoTarget, 0o755); err != nil {
			t.Fatal(err)
		}
		symlinkCache := filepath.Join(base, "cache-link")
		if err := os.Symlink(inRepoTarget, symlinkCache); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CACHE_HOME", symlinkCache)
		d3, err := Acquire("standalone", filepath.Join(repoDir, "mod"), repoDir)
		if err != nil {
			t.Fatalf("symlinked cache Acquire: %v", err)
		}
		defer d3.Close()
		if d3.persistent {
			t.Fatalf("expected fallback when symlinked XDG_CACHE_HOME points into repo, got persistent %s", d3.Path)
		}
		resolvedRepo, err := resolvePath(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		if isInsideDir(d3.Path, resolvedRepo) {
			t.Fatalf("staging dir %s must not be inside repo %s", d3.Path, resolvedRepo)
		}
	}

	// 4. Empty repoRoot must not accidentally resolve to CWD and reject a valid cache dir.
	validCache := filepath.Join(base, "empty-repo-cache")
	t.Setenv("XDG_CACHE_HOME", validCache)
	d4, err := Acquire("standalone", "empty-repo-key", "")
	if err != nil {
		t.Fatalf("empty repoRoot Acquire: %v", err)
	}
	defer d4.Close()
	if (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && !d4.persistent {
		t.Fatalf("expected persistent dir with empty repoRoot, got ephemeral %s", d4.Path)
	}
}

func TestSyncTreeNonLocalKeepEntriesTerminateCleanly(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "stage")
	if err := os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "keep.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "stale.txt"), []byte("bye"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := SyncOptions{
		Keep: map[string]bool{
			"/":        true,
			"/abs/foo": true,
			"../up":    true,
			".":        true,
			"":         true,
			"keep.txt": true,
		},
	}
	if err := SyncTree(src, dst, opts); err != nil {
		t.Fatalf("SyncTree with non-local Keep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "keep.txt")); err != nil {
		t.Fatalf("valid Keep entry keep.txt missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected stale.txt to be pruned, stat err=%v", err)
	}
}
