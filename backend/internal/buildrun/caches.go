package buildrun

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// CacheLayout holds all shared persistent build cache directories under `$GH/build/cache/`
// (Dev Plan §4.5 step 4, Master Plan 12.3 step 2 & C13).
type CacheLayout struct {
	Root        string
	DerivedData string
	Gradle      string
	NPM         string
	PNPM        string
	Yarn        string
	NuGet       string
	GoBuild     string
	GoMod       string
	Cargo       string
	Home        string
}

// PrepareCaches creates the shared cache directories under cacheRoot (defaulting to
// `<workRoot>/build/cache`) and returns their resolved paths for one job.
func PrepareCaches(workRoot, cacheRoot, projectID, branch string) (CacheLayout, error) {
	root := strings.TrimSpace(cacheRoot)
	if root == "" {
		root = filepath.Join(workRoot, "build", "cache")
	}
	absCache, err := filepath.Abs(root)
	if err != nil {
		return CacheLayout{}, fmt.Errorf("buildrun: resolve cache root: %w", err)
	}
	proj := sanitizePathToken(projectID, "default")
	fam := sanitizeBranchFamily(branch)

	layout := CacheLayout{
		Root:        absCache,
		DerivedData: filepath.Join(absCache, "derived", proj, fam),
		Gradle:      filepath.Join(absCache, "gradle"),
		NPM:         filepath.Join(absCache, "npm"),
		PNPM:        filepath.Join(absCache, "pnpm"),
		Yarn:        filepath.Join(absCache, "yarn"),
		NuGet:       filepath.Join(absCache, "nuget"),
		GoBuild:     filepath.Join(absCache, "go-build"),
		GoMod:       filepath.Join(absCache, "go-mod"),
		Cargo:       filepath.Join(absCache, "cargo"),
		Home:        filepath.Join(workRoot, "build", "home"),
	}

	for _, dir := range []string{
		layout.DerivedData,
		layout.Gradle,
		layout.NPM,
		layout.PNPM,
		layout.Yarn,
		layout.NuGet,
		layout.GoBuild,
		layout.GoMod,
		layout.Cargo,
		layout.Home,
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return CacheLayout{}, fmt.Errorf("buildrun: create cache dir %q: %w", dir, err)
		}
	}
	return layout, nil
}

// ApplyCacheEnv populates all persistent cache environment variables on env.
func (c CacheLayout) ApplyCacheEnv(env []string) []string {
	env = setEnv(env, "GOCACHE", c.GoBuild)
	env = setEnv(env, "GOMODCACHE", c.GoMod)
	env = setEnv(env, "CARGO_HOME", c.Cargo)
	env = setEnv(env, "npm_config_cache", c.NPM)
	env = setEnv(env, "PNPM_STORE_DIR", c.PNPM)
	env = setEnv(env, "YARN_CACHE_FOLDER", c.Yarn)
	env = setEnv(env, "NUGET_PACKAGES", c.NuGet)
	env = setEnv(env, "GRADLE_USER_HOME", c.Gradle)
	if c.Home != "" {
		env = setEnv(env, "HOME", c.Home)
	}
	return env
}

// PrepareJobGradleHome builds a per-job `GRADLE_USER_HOME` at `<jobDir>/gradle-home` whose shared
// cache subdirectories (`caches`, `wrapper`, `jdks`) symlink into sharedGradleCacheDir while its
// generated `gradle.properties` overrides any project `gradle.properties` (Dev Plan §19.9, Master
// Plan C13). Also writes `<jobDir>/gradle.properties.guild`.
//
// The returned cleanupSymlinks function unlinks the individual symlinks via os.Remove BEFORE
// cleanup.Deleter removes jobDir so cleanup never traverses into shared caches.
func PrepareJobGradleHome(jobDir, sharedGradleCacheDir, propertiesContent string) (gradleHome string, cleanupSymlinks func(), err error) {
	gradleHome = filepath.Join(jobDir, "gradle-home")
	if err := os.MkdirAll(gradleHome, 0o750); err != nil {
		return "", nil, fmt.Errorf("buildrun: create gradle-home: %w", err)
	}

	sharedSubdirs := []string{"caches", "wrapper", "jdks"}
	var createdLinks []string
	for _, sub := range sharedSubdirs {
		target := filepath.Join(sharedGradleCacheDir, sub)
		if err := os.MkdirAll(target, 0o750); err != nil {
			return "", nil, fmt.Errorf("buildrun: create shared gradle/%s: %w", sub, err)
		}
		link := filepath.Join(gradleHome, sub)
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			return "", nil, fmt.Errorf("buildrun: symlink gradle-home/%s: %w", sub, err)
		}
		createdLinks = append(createdLinks, link)
	}

	cleanupSymlinks = func() {
		for _, link := range createdLinks {
			_ = os.Remove(link)
		}
	}

	// Write both gradle-home/gradle.properties (§19.9) and gradle.properties.guild (C13).
	if err := os.WriteFile(filepath.Join(gradleHome, "gradle.properties"), []byte(propertiesContent), 0o600); err != nil {
		cleanupSymlinks()
		return "", nil, fmt.Errorf("buildrun: write gradle.properties: %w", err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "gradle.properties.guild"), []byte(propertiesContent), 0o600); err != nil {
		cleanupSymlinks()
		return "", nil, fmt.Errorf("buildrun: write gradle.properties.guild: %w", err)
	}
	return gradleHome, cleanupSymlinks, nil
}

type cacheCandidate struct {
	path     string
	size     uint64
	modTime  time.Time
	isDir    bool
	priority int // lower evicted first (0 = build-cache, 1 = general caches, 2 = wrapper/dists)
}

// EnforceGradleCacheCap prunes oldest entries under gradleCacheDir when total size exceeds capBytes
// (derived from limits.Caps.GradleCacheCapBytes(): 8 GiB on disk-small, 15 GiB on disk-normal;
// Master Plan Part 21.11). Directories are deleted exclusively via deleter (internal/cleanup.Deleter),
// never os.RemoveAll.
func EnforceGradleCacheCap(ctx context.Context, gradleCacheDir string, capBytes uint64, deleter Deleter) (prunedBytes uint64, prunedCount int, err error) {
	if capBytes == 0 || strings.TrimSpace(gradleCacheDir) == "" {
		return 0, 0, nil
	}
	if _, serr := os.Stat(gradleCacheDir); errors.Is(serr, os.ErrNotExist) {
		return 0, 0, nil
	}

	totalSize, err := dirSizeBytes(gradleCacheDir)
	if err != nil {
		return 0, 0, fmt.Errorf("buildrun: measure gradle cache %q: %w", gradleCacheDir, err)
	}
	if totalSize <= capBytes {
		return 0, 0, nil
	}

	candidates := collectGradleCacheCandidates(gradleCacheDir)
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].priority != candidates[j].priority {
			return candidates[i].priority < candidates[j].priority
		}
		if !candidates[i].modTime.Equal(candidates[j].modTime) {
			return candidates[i].modTime.Before(candidates[j].modTime)
		}
		return candidates[i].path < candidates[j].path
	})

	remaining := totalSize
	for _, cand := range candidates {
		if remaining <= capBytes {
			break
		}
		if cand.size == 0 {
			continue
		}
		var delErr error
		if cand.isDir {
			if deleter == nil {
				continue
			}
			delErr = deleter.Delete(ctx, cand.path)
		} else {
			delErr = os.Remove(cand.path)
		}
		if delErr != nil && !errors.Is(delErr, os.ErrNotExist) {
			continue
		}
		prunedCount++
		prunedBytes += cand.size
		if cand.size >= remaining {
			remaining = 0
		} else {
			remaining -= cand.size
		}
	}
	return prunedBytes, prunedCount, nil
}

func collectGradleCacheCandidates(gradleCacheDir string) []cacheCandidate {
	var out []cacheCandidate

	// Priority 0: files/entries inside caches/build-cache-*
	cachesDir := filepath.Join(gradleCacheDir, "caches")
	if entries, err := os.ReadDir(cachesDir); err == nil {
		for _, e := range entries {
			full := filepath.Join(cachesDir, e.Name())
			if strings.HasPrefix(e.Name(), "build-cache") && e.IsDir() {
				if subEntries, serr := os.ReadDir(full); serr == nil {
					for _, se := range subEntries {
						sf := filepath.Join(full, se.Name())
						if c, ok := statCacheCandidate(sf, se.IsDir(), 0); ok {
							out = append(out, c)
						}
					}
				}
				continue
			}
			// Priority 1: other cache entries under caches/
			if c, ok := statCacheCandidate(full, e.IsDir(), 1); ok {
				out = append(out, c)
			}
		}
	}

	// Priority 2: wrapper/dists entries
	wrapperDists := filepath.Join(gradleCacheDir, "wrapper", "dists")
	if entries, err := os.ReadDir(wrapperDists); err == nil {
		for _, e := range entries {
			full := filepath.Join(wrapperDists, e.Name())
			if c, ok := statCacheCandidate(full, e.IsDir(), 2); ok {
				out = append(out, c)
			}
		}
	}

	// Priority 3: any direct files/subdirs directly under gradleCacheDir besides caches/wrapper/jdks.
	if entries, err := os.ReadDir(gradleCacheDir); err == nil {
		for _, e := range entries {
			switch e.Name() {
			case "caches", "wrapper", "jdks":
				continue
			}
			full := filepath.Join(gradleCacheDir, e.Name())
			if c, ok := statCacheCandidate(full, e.IsDir(), 3); ok {
				out = append(out, c)
			}
		}
	}

	return out
}

func statCacheCandidate(path string, isDir bool, priority int) (cacheCandidate, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return cacheCandidate{}, false
	}
	var sz uint64
	if isDir {
		dsize, derr := dirSizeBytes(path)
		if derr != nil {
			return cacheCandidate{}, false
		}
		sz = dsize
	} else {
		sz = uint64(max(int64(0), info.Size()))
	}
	return cacheCandidate{
		path:     path,
		size:     sz,
		modTime:  info.ModTime(),
		isDir:    isDir,
		priority: priority,
	}, true
}

func dirSizeBytes(root string) (uint64, error) {
	var total uint64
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
			total += uint64(info.Size())
		}
		return nil
	})
	return total, err
}

func sanitizePathToken(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return fallback
	}
	return out
}

func sanitizeBranchFamily(branch string) string {
	b := strings.TrimSpace(branch)
	if b == "" {
		return "default"
	}
	b = strings.TrimPrefix(b, "refs/heads/")
	// Branch family: top-level prefix (e.g. "release/1.2" -> "release", "main" -> "main").
	if idx := strings.IndexByte(b, '/'); idx > 0 {
		b = b[:idx]
	}
	return sanitizePathToken(b, "default")
}
