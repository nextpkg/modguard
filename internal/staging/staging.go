// Package staging manages deterministic, locked, out-of-repo staging
// directories and content-verified tree mirroring for standalone Go checks.
package staging

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Dir represents an acquired out-of-repo staging directory.
// Call Close when finished to release the advisory lock (for persistent cache
// directories) or remove the temporary directory (for fallback directories).
type Dir struct {
	Path       string
	persistent bool
	lockFile   *os.File
}

// Close releases the staging directory lock or removes an ephemeral directory.
func (d *Dir) Close() error {
	if d == nil {
		return nil
	}
	if d.persistent {
		f := d.lockFile
		d.lockFile = nil
		return unlockFile(f)
	}
	if d.Path != "" {
		return os.RemoveAll(d.Path)
	}
	return nil
}

// Acquire obtains an exclusive out-of-repo staging directory for (namespace, key).
//
// It prefers a deterministic directory under <userCacheDir>/modguard/<namespace>/<sha256(key)[:16]>
// guarded by a non-blocking exclusive advisory file lock so Go's build and test
// caches stay warm across runs. If the cache directory is unavailable, resides
// inside repoRoot, or is currently locked by another process, Acquire falls back
// to a fresh os.MkdirTemp directory outside repoRoot.
func Acquire(namespace, key, repoRoot string) (*Dir, error) {
	var resolvedRepo string
	if repoRoot != "" {
		var err error
		resolvedRepo, err = resolvePath(repoRoot)
		if err != nil {
			resolvedRepo = filepath.Clean(repoRoot)
		}
	}

	if d, ok := tryAcquirePersistent(namespace, key, resolvedRepo); ok {
		return d, nil
	}

	tempRoot, err := resolvePath(os.TempDir())
	if err != nil {
		return nil, err
	}
	if isInsideDir(tempRoot, resolvedRepo) {
		return nil, errors.New("standalone checks require a temporary directory outside the repository")
	}
	tmp, err := os.MkdirTemp("", "modguard-"+namespace+"-")
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	return &Dir{Path: tmp, persistent: false}, nil
}

func tryAcquirePersistent(namespace, key, resolvedRepo string) (*Dir, bool) {
	cacheDir, err := userCacheDir()
	if err != nil || strings.TrimSpace(cacheDir) == "" {
		return nil, false
	}
	resolvedCache, err := resolvePath(cacheDir)
	if err != nil || isInsideDir(resolvedCache, resolvedRepo) {
		return nil, false
	}
	resolvedBase, err := resolvePath(filepath.Join(resolvedCache, "modguard", namespace))
	if err != nil || isInsideDir(resolvedBase, resolvedRepo) {
		return nil, false
	}

	sum := sha256.Sum256([]byte(key))
	id := hex.EncodeToString(sum[:8]) // 16 hex chars
	resolvedDir, err := resolvePath(filepath.Join(resolvedBase, id))
	if err != nil || isInsideDir(resolvedDir, resolvedRepo) {
		return nil, false
	}

	if err := os.MkdirAll(resolvedBase, 0o700); err != nil {
		return nil, false
	}

	lockPath := filepath.Join(resolvedBase, id+".lock")
	lockFile, locked, err := tryLockFile(lockPath)
	if err != nil || !locked {
		return nil, false
	}

	if err := os.MkdirAll(resolvedDir, 0o700); err != nil {
		_ = unlockFile(lockFile)
		return nil, false
	}
	return &Dir{
		Path:       resolvedDir,
		persistent: true,
		lockFile:   lockFile,
	}, true
}

func userCacheDir() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return xdg, nil
	}
	return os.UserCacheDir()
}

// resolvePath converts p to an absolute path and resolves symlinks along its
// longest existing ancestor so paths can be safely compared even before leaf
// directories exist (e.g., /var -> /private/var on macOS).
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return eval, nil
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, eval)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...), nil
		}
	}
}

func isInsideDir(path, root string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// SyncOptions controls how SyncTree mirrors src into dst.
type SyncOptions struct {
	// SkipDirs skips directories matching these base names at any depth.
	SkipDirs map[string]bool
	// SkipNestedModules skips subdirectories containing their own go.mod.
	SkipNestedModules bool
	// SkipRel optionally skips a relative slash-separated directory/file subtree under src.
	SkipRel string
	// Keep lists slash-separated relative paths inside dst that should not be
	// pruned even if they do not exist in src (e.g., synthetic go.mod/go.sum).
	Keep map[string]bool
}

// SyncTree mirrors regular files and directories from src into dst in-place.
//
// Files with identical content bytes are left untouched so their modification
// times remain stable for Go's test cache. New or modified files preserve the
// source modification time via os.Chtimes. Any stale file, symlink, or directory
// in dst not present in src (and not listed in opts.Keep) is removed.
func SyncTree(src, dst string, opts SyncOptions) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	skipRel := ""
	if opts.SkipRel != "" {
		skipRel = filepath.ToSlash(filepath.Clean(filepath.FromSlash(opts.SkipRel)))
	}

	expected := map[string]bool{".": true}
	for k := range opts.Keep {
		clean := filepath.Clean(filepath.FromSlash(k))
		if clean == "." || !filepath.IsLocal(clean) {
			continue
		}
		for p := filepath.ToSlash(clean); p != "." && p != ""; {
			expected[p] = true
			next := filepath.ToSlash(filepath.Dir(p))
			if next == p {
				break
			}
			p = next
		}
	}

	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if skipRel != "" && (slashRel == skipRel || strings.HasPrefix(slashRel, skipRel+"/")) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if rel != "." {
				if opts.SkipDirs[d.Name()] {
					return filepath.SkipDir
				}
				if opts.SkipNestedModules {
					if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
						return filepath.SkipDir
					}
				}
			}
			expected[slashRel] = true
			dstDir := filepath.Join(dst, rel)
			if info, err := os.Lstat(dstDir); err == nil && !info.IsDir() {
				if err := os.RemoveAll(dstDir); err != nil {
					return err
				}
			}
			return os.MkdirAll(dstDir, 0o700)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		expected[slashRel] = true
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return WriteFileIfChanged(filepath.Join(dst, rel), data, info.Mode().Perm(), info.ModTime())
	})
	if err != nil {
		return err
	}

	// Prune any stale files, symlinks, or directories not in expected.
	var stale []string
	err = filepath.WalkDir(dst, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(dst, path)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if !expected[slashRel] {
			stale = append(stale, path)
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range stale {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return nil
}

// WriteFileIfChanged writes data to path only if path does not already exist as
// a regular file with identical content bytes. When written, if mtime is non-zero,
// path's modification time is set to mtime so Go's test cache treats unchanged
// inputs as stable rather than newly created.
func WriteFileIfChanged(path string, data []byte, perm fs.FileMode, mtime time.Time) error {
	var existed bool
	var existingPerm fs.FileMode
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().IsRegular() && info.Size() == int64(len(data)) {
			if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
				if info.Mode().Perm() != perm {
					if err := os.Chmod(path, perm); err != nil {
						return err
					}
				}
				return nil
			}
		}
		// Remove conflicting directory, symlink, or read-only regular file before writing.
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o200 == 0 {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		} else {
			existed = true
			existingPerm = info.Mode().Perm()
		}
	}
	writePerm := perm
	needsChmod := existed && existingPerm != perm
	if perm&0o200 == 0 {
		writePerm = 0o600
		needsChmod = true
	}
	if err := os.WriteFile(path, data, writePerm); err != nil {
		return err
	}
	if !mtime.IsZero() {
		_ = os.Chtimes(path, mtime, mtime)
	}
	if needsChmod {
		if err := os.Chmod(path, perm); err != nil {
			return err
		}
	}
	return nil
}
