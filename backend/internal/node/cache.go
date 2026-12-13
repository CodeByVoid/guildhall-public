package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
)

const maxCachedTipsPerRepo = 20

// CachePruneResult summarizes one LRU cache pruning pass on `<home>/cache`.
type CachePruneResult struct {
	BeforeBytes int64
	AfterBytes  int64
	PrunedBytes int64
	PrunedCount int
	PrunedPaths []string
}

// CacheManager enforces the node cache cap (default 30 GiB, WP-116 step 2) via LRU eviction
// and tracks cached bare git mirrors under `<home>/cache/repos/`.
type CacheManager struct {
	cacheDir string
	reposDir string
	capBytes int64
	deleter  buildrun.Deleter
}

// NewCacheManager constructs a CacheManager rooted at layout.CacheDir.
// If capBytes <= 0, DefaultCacheCapBytes (30 GiB) is used.
func NewCacheManager(layout Layout, capBytes int64, deleter buildrun.Deleter) *CacheManager {
	if capBytes <= 0 {
		capBytes = DefaultCacheCapBytes
	}
	return &CacheManager{
		cacheDir: layout.CacheDir,
		reposDir: layout.CacheReposDir,
		capBytes: capBytes,
		deleter:  deleter,
	}
}

// CapBytes returns the configured cache cap in bytes.
func (m *CacheManager) CapBytes() int64 { return m.capBytes }

// UsageBytes measures total regular file bytes currently stored under `<home>/cache`.
func (m *CacheManager) UsageBytes() (int64, error) {
	if _, err := os.Stat(m.cacheDir); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	return dirBytes(m.cacheDir)
}

// RepoMirrorPath returns `<home>/cache/repos/<safe_repo_id>.git` for repoID.
func (m *CacheManager) RepoMirrorPath(repoID string) string {
	return filepath.Join(m.reposDir, sanitizePathID(repoID, "repo")+".git")
}

// TouchRepoMirror updates the modification time of the bare mirror so LRU pruning treats it as
// recently used.
func (m *CacheManager) TouchRepoMirror(repoID string, at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	mirror := m.RepoMirrorPath(repoID)
	_ = os.Chtimes(mirror, at, at)
}

// ScanCachedRepos inspects `<home>/cache/repos/*.git` and collects up to 20 recent tip commits
// per repository so the hub can construct incremental git bundles (§20.7).
func (m *CacheManager) ScanCachedRepos(ctx context.Context) []*v1.CachedRepo {
	entries, err := os.ReadDir(m.reposDir)
	if err != nil {
		return nil
	}
	var out []*v1.CachedRepo
	for _, e := range entries {
		if !e.IsDir() || !strings.HasSuffix(e.Name(), ".git") {
			continue
		}
		repoID := strings.TrimSuffix(e.Name(), ".git")
		if repoID == "" {
			continue
		}
		tips := RepoTips(ctx, filepath.Join(m.reposDir, e.Name()))
		if len(tips) == 0 {
			continue
		}
		out = append(out, &v1.CachedRepo{
			RepoId: repoID,
			Tips:   tips,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RepoId < out[j].RepoId })
	return out
}

// RepoTips lists up to 20 commit SHAs held by bare repository repoPath.
func RepoTips(ctx context.Context, repoPath string) []string {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-list", "--all", "--max-count", fmt.Sprintf("%d", maxCachedTipsPerRepo))
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil
	}
	var tips []string
	seen := make(map[string]struct{})
	for _, line := range strings.Split(stdout.String(), "\n") {
		sha := strings.TrimSpace(line)
		if len(sha) < 7 {
			continue
		}
		if _, dup := seen[sha]; dup {
			continue
		}
		seen[sha] = struct{}{}
		tips = append(tips, sha)
		if len(tips) >= maxCachedTipsPerRepo {
			break
		}
	}
	return tips
}

type lruCacheEntry struct {
	path    string
	size    int64
	modTime time.Time
	isDir   bool
}

var cacheContainerDirs = map[string]bool{
	"derived":  true,
	"gradle":   true,
	"npm":      true,
	"pnpm":     true,
	"yarn":     true,
	"nuget":    true,
	"go-build": true,
	"go-mod":   true,
	"cargo":    true,
	"repos":    true,
}

// PruneToCap enforces the node cache cap (default 30 GiB) by evicting least-recently-used entries
// under `<home>/cache` until total bytes <= capBytes. Never deletes activeRepoID's bare mirror or
// any path outside `<home>/cache`. Directories are deleted exclusively via internal/cleanup.Deleter.
func (m *CacheManager) PruneToCap(ctx context.Context, activeRepoID string) (CachePruneResult, error) {
	before, err := m.UsageBytes()
	if err != nil {
		return CachePruneResult{}, fmt.Errorf("node: measure cache usage: %w", err)
	}
	res := CachePruneResult{BeforeBytes: before, AfterBytes: before}
	if m.capBytes <= 0 || before <= m.capBytes {
		return res, nil
	}

	protectedMirror := ""
	if strings.TrimSpace(activeRepoID) != "" {
		protectedMirror = filepath.Clean(m.RepoMirrorPath(activeRepoID))
	}

	candidates := m.collectCandidates(protectedMirror)
	// Evict strictly oldest ModTime first (LRU), deterministic path tie-breaker.
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].modTime.Equal(candidates[j].modTime) {
			return candidates[i].modTime.Before(candidates[j].modTime)
		}
		return candidates[i].path < candidates[j].path
	})

	remaining := before
	for _, cand := range candidates {
		if remaining <= m.capBytes {
			break
		}
		if cand.size <= 0 {
			continue
		}
		var delErr error
		if cand.isDir {
			if m.deleter == nil {
				continue
			}
			delErr = m.deleter.Delete(ctx, cand.path)
		} else {
			delErr = os.Remove(cand.path)
		}
		if delErr != nil && !errors.Is(delErr, os.ErrNotExist) {
			continue
		}
		res.PrunedCount++
		res.PrunedBytes += cand.size
		res.PrunedPaths = append(res.PrunedPaths, cand.path)
		remaining -= cand.size
		if remaining < 0 {
			remaining = 0
		}
	}

	after, err := m.UsageBytes()
	if err == nil {
		res.AfterBytes = after
	} else {
		res.AfterBytes = remaining
	}
	return res, nil
}

func (m *CacheManager) collectCandidates(protectedMirror string) []lruCacheEntry {
	entries, err := os.ReadDir(m.cacheDir)
	if err != nil {
		return nil
	}
	var out []lruCacheEntry
	for _, e := range entries {
		full := filepath.Join(m.cacheDir, e.Name())
		if !e.IsDir() || !cacheContainerDirs[e.Name()] {
			if c, ok := statLRUEntry(full, e.IsDir()); ok {
				out = append(out, c)
			}
			continue
		}
		switch e.Name() {
		case "derived":
			// Evict per <project>/<branch-family> under derived/ (or direct files).
			projs, perr := os.ReadDir(full)
			if perr != nil {
				continue
			}
			for _, p := range projs {
				pFull := filepath.Join(full, p.Name())
				if !p.IsDir() {
					if c, ok := statLRUEntry(pFull, false); ok {
						out = append(out, c)
					}
					continue
				}
				branches, berr := os.ReadDir(pFull)
				if berr != nil || len(branches) == 0 {
					if c, ok := statLRUEntry(pFull, true); ok {
						out = append(out, c)
					}
					continue
				}
				for _, b := range branches {
					bFull := filepath.Join(pFull, b.Name())
					if c, ok := statLRUEntry(bFull, b.IsDir()); ok {
						out = append(out, c)
					}
				}
			}
		case "repos":
			mirrors, merr := os.ReadDir(full)
			if merr != nil {
				continue
			}
			for _, mr := range mirrors {
				mrFull := filepath.Clean(filepath.Join(full, mr.Name()))
				if protectedMirror != "" && mrFull == protectedMirror {
					continue
				}
				if c, ok := statLRUEntry(mrFull, mr.IsDir()); ok {
					out = append(out, c)
				}
			}
		default:
			subs, serr := os.ReadDir(full)
			if serr != nil {
				continue
			}
			for _, s := range subs {
				sFull := filepath.Join(full, s.Name())
				if c, ok := statLRUEntry(sFull, s.IsDir()); ok {
					out = append(out, c)
				}
			}
		}
	}
	return out
}

func statLRUEntry(path string, isDir bool) (lruCacheEntry, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return lruCacheEntry{}, false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return lruCacheEntry{}, false
	}
	if !isDir {
		return lruCacheEntry{
			path:    path,
			size:    max(int64(0), info.Size()),
			modTime: info.ModTime(),
			isDir:   false,
		}, true
	}
	sz, err := dirBytes(path)
	if err != nil {
		return lruCacheEntry{}, false
	}
	return lruCacheEntry{
		path:    path,
		size:    sz,
		modTime: info.ModTime(),
		isDir:   true,
	}, true
}

func dirBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Size() > 0 {
			total += info.Size()
		}
		return nil
	})
	return total, err
}
