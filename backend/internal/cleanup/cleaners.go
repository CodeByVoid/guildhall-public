package cleanup

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const buildLogTrimMarker = "... [trimmed by guildhall cleanup: keeping first and last 2000 lines] ..."

// TrimmedItem records a build log or rotated service log reduced in place.
type TrimmedItem struct {
	Path       string `json:"path"`
	BeforeSize uint64 `json:"before_size"`
	AfterSize  uint64 `json:"after_size"`
	FreedBytes uint64 `json:"freed_bytes"`
	Reason     string `json:"reason"`
}

// OffloadedRelease records a release archive verified off-site before local pruning.
type OffloadedRelease struct {
	Path      string `json:"path"`
	ProjectID string `json:"project_id"`
	TargetRef string `json:"target_ref"`
	SHA256    string `json:"sha256"`
	SizeBytes uint64 `json:"size_bytes"`
}

// buildLogPlan separates build logs due for deletion from build logs due for in-place trimming
// (Master Plan 12.5, C21, Part 21.11: full 30d/14d -> first+last 2,000 lines 180d/90d -> delete).
type buildLogPlan struct {
	deleteCandidates []Candidate
	trimTargets      []Candidate
}

func (m *Manager) planBuildLogs(dir string, eff EffectivePolicy, now time.Time, level int, jobCaches []string) buildLogPlan {
	var plan buildLogPlan
	entries, err := os.ReadDir(dir)
	if err != nil {
		return plan
	}
	fullCutoff := now.AddDate(0, 0, -eff.BuildLogsFullDays)
	trimmedCutoff := now.AddDate(0, 0, -eff.BuildLogsTrimmedDays)
	level3Cutoff := now.AddDate(0, 0, -7) // Master Plan 12.6: Level 3 deletes logs older than 7 days

	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if level < Level3 && isProtectedByJobCache(p, jobCaches) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		mt := info.ModTime()
		sz := pathSize(p)

		if level >= Level3 {
			if !mt.After(level3Cutoff) {
				plan.deleteCandidates = append(plan.deleteCandidates, Candidate{
					Path:      p,
					SizeBytes: sz,
					LastUsed:  mt,
					Reason:    "build_logs_level3",
					Priority:  25,
				})
			}
			continue
		}

		// Older than trimmed retention (180d normal / 90d small): delete file completely.
		if !mt.After(trimmedCutoff) {
			plan.deleteCandidates = append(plan.deleteCandidates, Candidate{
				Path:      p,
				SizeBytes: sz,
				LastUsed:  mt,
				Reason:    "build_logs_expired",
				Priority:  30,
			})
			continue
		}

		// Between full retention (30d normal / 14d small) and trimmed retention: trim to 2,000 + 2,000 lines.
		if !e.IsDir() && !mt.After(fullCutoff) {
			plan.trimTargets = append(plan.trimTargets, Candidate{
				Path:      p,
				SizeBytes: sz,
				LastUsed:  mt,
				Reason:    "build_logs_trimmed",
				Priority:  28,
			})
		}
	}
	return plan
}

// trimBuildLogFile trims path in place to keep the first keepLines and last keepLines lines,
// preserving mtime and validating path against Deleter.Check first.
func (m *Manager) trimBuildLogFile(ctx context.Context, path string, keepLines int) (TrimmedItem, bool, error) {
	resolved, err := m.deleter.Check(ctx, path)
	if err != nil {
		return TrimmedItem{}, false, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return TrimmedItem{}, false, err
	}
	if info.IsDir() {
		return TrimmedItem{}, false, nil
	}
	origSize := uint64(max(info.Size(), 0))
	origMod := info.ModTime()

	f, err := os.Open(resolved)
	if err != nil {
		return TrimmedItem{}, false, err
	}
	var lines []string
	sc := bufio.NewScanner(f)
	// Support long build log lines up to 4 MiB.
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	alreadyTrimmed := false
	for sc.Scan() {
		line := sc.Text()
		if line == buildLogTrimMarker {
			alreadyTrimmed = true
		}
		lines = append(lines, line)
	}
	scanErr := sc.Err()
	_ = f.Close()
	if scanErr != nil {
		return TrimmedItem{}, false, scanErr
	}
	if alreadyTrimmed || len(lines) <= keepLines*2 {
		return TrimmedItem{}, false, nil
	}

	var b strings.Builder
	for _, l := range lines[:keepLines] {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	b.WriteString(buildLogTrimMarker)
	b.WriteByte('\n')
	for _, l := range lines[len(lines)-keepLines:] {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	newContent := []byte(b.String())
	if uint64(len(newContent)) >= origSize {
		return TrimmedItem{}, false, nil
	}

	tmpPath := resolved + ".guild-trim.tmp"
	if err := os.WriteFile(tmpPath, newContent, info.Mode().Perm()); err != nil {
		return TrimmedItem{}, false, err
	}
	if err := os.Chtimes(tmpPath, origMod, origMod); err != nil {
		_ = m.deleter.Delete(ctx, tmpPath)
		return TrimmedItem{}, false, err
	}
	if err := os.Rename(tmpPath, resolved); err != nil {
		_ = m.deleter.Delete(ctx, tmpPath)
		return TrimmedItem{}, false, err
	}

	afterSize := uint64(len(newContent))
	freed := origSize - afterSize
	return TrimmedItem{
		Path:       resolved,
		BeforeSize: origSize,
		AfterSize:  afterSize,
		FreedBytes: freed,
		Reason:     "build_logs_trimmed",
	}, true, nil
}

// serviceLogPlan separates rotated logs to delete from rotated plain logs to gzip-compress.
type serviceLogPlan struct {
	deleteCandidates []Candidate
	compressTargets  []Candidate
}

func (m *Manager) planServiceLogs(logsDir string, eff EffectivePolicy, now time.Time, level int, priority int) serviceLogPlan {
	var plan serviceLogPlan
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		return plan
	}
	plainCutoff := now.AddDate(0, 0, -eff.ServiceLogsPlainDays)
	gzipCutoff := now.AddDate(0, 0, -eff.ServiceLogsGzipDays)
	level3Cutoff := now.Add(-24 * time.Hour)

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		// Never touch the live guildd.log, guild-buildd.log, or other active unrotated .log files.
		if isLiveServiceLog(name) {
			continue
		}
		p := filepath.Join(logsDir, name)
		info, err := e.Info()
		if err != nil {
			continue
		}
		mt := info.ModTime()
		sz := uint64(max(info.Size(), 0))

		if level >= Level3 {
			if !mt.After(level3Cutoff) {
				plan.deleteCandidates = append(plan.deleteCandidates, Candidate{
					Path:      p,
					SizeBytes: sz,
					LastUsed:  mt,
					Reason:    "service_log_level3",
					Priority:  priority,
				})
			}
			continue
		}

		if strings.HasSuffix(name, ".gz") {
			if !mt.After(gzipCutoff) {
				plan.deleteCandidates = append(plan.deleteCandidates, Candidate{
					Path:      p,
					SizeBytes: sz,
					LastUsed:  mt,
					Reason:    "service_log_compressed_expired",
					Priority:  priority,
				})
			}
			continue
		}

		// Plain rotated log (e.g. guildd.log.2026-11-01):
		// - Older than compressed retention -> delete outright.
		// - Older than plain retention -> compress to .gz and delete plain file.
		if !mt.After(gzipCutoff) {
			plan.deleteCandidates = append(plan.deleteCandidates, Candidate{
				Path:      p,
				SizeBytes: sz,
				LastUsed:  mt,
				Reason:    "service_log_plain_expired",
				Priority:  priority,
			})
		} else if !mt.After(plainCutoff) {
			plan.compressTargets = append(plan.compressTargets, Candidate{
				Path:      p,
				SizeBytes: sz,
				LastUsed:  mt,
				Reason:    "service_log_compressed",
				Priority:  priority,
			})
		}
	}
	return plan
}

func isLiveServiceLog(name string) bool {
	if name == "guildd.log" || name == "guild-buildd.log" || strings.HasSuffix(name, ".tmp") {
		return true
	}
	// Only files with a rotation suffix (.log.<date/seq>) or .gz are rotated logs.
	return !strings.Contains(name, ".log.") && !strings.HasSuffix(name, ".gz")
}

// compressRotatedLog gzips plainPath into plainPath+".gz" preserving mtime, then deletes plainPath
// via Deleter.Delete. Returns bytes reclaimed.
func (m *Manager) compressRotatedLog(ctx context.Context, plainPath string) (TrimmedItem, error) {
	resolved, err := m.deleter.Check(ctx, plainPath)
	if err != nil {
		return TrimmedItem{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return TrimmedItem{}, err
	}
	origSize := uint64(max(info.Size(), 0))
	origMod := info.ModTime()

	in, err := os.Open(resolved)
	if err != nil {
		return TrimmedItem{}, err
	}
	defer func() { _ = in.Close() }()

	gzPath := resolved + ".gz"
	tmpGz := gzPath + ".tmp"
	out, err := os.OpenFile(tmpGz, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return TrimmedItem{}, err
	}
	gw := gzip.NewWriter(out)
	_, copyErr := io.Copy(gw, in)
	closeGwErr := gw.Close()
	closeOutErr := out.Close()
	if copyErr != nil || closeGwErr != nil || closeOutErr != nil {
		_ = m.deleter.Delete(ctx, tmpGz)
		if copyErr != nil {
			return TrimmedItem{}, copyErr
		}
		if closeGwErr != nil {
			return TrimmedItem{}, closeGwErr
		}
		return TrimmedItem{}, closeOutErr
	}
	if err := os.Chtimes(tmpGz, origMod, origMod); err != nil {
		_ = m.deleter.Delete(ctx, tmpGz)
		return TrimmedItem{}, err
	}
	if err := os.Rename(tmpGz, gzPath); err != nil {
		_ = m.deleter.Delete(ctx, tmpGz)
		return TrimmedItem{}, err
	}
	gzInfo, err := os.Stat(gzPath)
	if err != nil {
		return TrimmedItem{}, err
	}
	afterSize := uint64(max(gzInfo.Size(), 0))
	if err := m.deleter.Delete(ctx, resolved); err != nil {
		return TrimmedItem{}, err
	}
	var freed uint64
	if origSize > afterSize {
		freed = origSize - afterSize
	}
	return TrimmedItem{
		Path:       resolved,
		BeforeSize: origSize,
		AfterSize:  afterSize,
		FreedBytes: freed,
		Reason:     "service_log_compressed",
	}, nil
}

// RotateServiceLog performs a daily 00:00 rotation rename of a live log file (`foo.log` -> `foo.log.<YYYY-MM-DD>`).
func (m *Manager) RotateServiceLog(ctx context.Context, logPath string) (string, error) {
	resolved, err := m.deleter.Check(ctx, logPath)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if info.IsDir() || info.Size() == 0 {
		return "", nil
	}
	rotated := fmt.Sprintf("%s.%s", resolved, m.now().UTC().Format("2006-01-02"))
	if err := os.Rename(resolved, rotated); err != nil {
		return "", fmt.Errorf("cleanup: rotate log %s: %w", resolved, err)
	}
	return rotated, nil
}

// scanNonReleaseArtifacts implements Master Plan 12.5, 12.6, C21, and Part 21.11:
//   - Level 1 & 2: keep latest 3 per (project, branch) that are within NonReleaseArtifactsDays
//     (7 days disk-normal / 3 days disk-small).
//   - Level 3: keep only the latest 1 artifact per project across all branches.
func (m *Manager) scanNonReleaseArtifacts(baseDirs []string, eff EffectivePolicy, now time.Time, level int, priority int, jobCaches []string) []Candidate {
	type artItem struct {
		project string
		branch  string
		path    string
		size    uint64
		modTime time.Time
	}

	var all []artItem
	for _, base := range baseDirs {
		projEntries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, pe := range projEntries {
			projPath := filepath.Join(base, pe.Name())
			if !pe.IsDir() {
				continue
			}
			branchEntries, err := os.ReadDir(projPath)
			if err != nil {
				continue
			}
			for _, be := range branchEntries {
				bPath := filepath.Join(projPath, be.Name())
				if !be.IsDir() {
					// Layout: <base>/<project>/<artifact-file>
					if level < Level3 && isProtectedByJobCache(bPath, jobCaches) {
						continue
					}
					if info, err := be.Info(); err == nil {
						all = append(all, artItem{
							project: pe.Name(),
							branch:  "_default",
							path:    bPath,
							size:    uint64(max(info.Size(), 0)),
							modTime: info.ModTime(),
						})
					}
					continue
				}
				// Layout: <base>/<project>/<branch>/<artifact-entry>
				artEntries, err := os.ReadDir(bPath)
				if err != nil {
					continue
				}
				for _, ae := range artEntries {
					aPath := filepath.Join(bPath, ae.Name())
					if level < Level3 && isProtectedByJobCache(aPath, jobCaches) {
						continue
					}
					info, err := ae.Info()
					if err != nil {
						continue
					}
					all = append(all, artItem{
						project: pe.Name(),
						branch:  be.Name(),
						path:    aPath,
						size:    pathSize(aPath),
						modTime: info.ModTime(),
					})
				}
			}
		}
	}

	var out []Candidate
	if level >= Level3 {
		byProject := make(map[string][]artItem)
		for _, it := range all {
			byProject[it.project] = append(byProject[it.project], it)
		}
		for _, items := range byProject {
			sort.Slice(items, func(i, j int) bool {
				if !items[i].modTime.Equal(items[j].modTime) {
					return items[i].modTime.After(items[j].modTime)
				}
				return items[i].path > items[j].path
			})
			// Keep only the single latest artifact per project (Master Plan 12.6).
			for i := 1; i < len(items); i++ {
				out = append(out, Candidate{
					Path:      items[i].path,
					SizeBytes: items[i].size,
					LastUsed:  items[i].modTime,
					Reason:    "non_release_artifact_level3",
					Priority:  priority,
				})
			}
		}
		return out
	}

	maxAgeCutoff := now.AddDate(0, 0, -eff.NonReleaseArtifactsDays)
	keepLatest := eff.ArtifactsKeepLatest
	if keepLatest <= 0 {
		keepLatest = 3
	}

	type groupKey struct {
		project string
		branch  string
	}
	byGroup := make(map[groupKey][]artItem)
	for _, it := range all {
		k := groupKey{project: it.project, branch: it.branch}
		byGroup[k] = append(byGroup[k], it)
	}
	for _, items := range byGroup {
		sort.Slice(items, func(i, j int) bool {
			if !items[i].modTime.Equal(items[j].modTime) {
				return items[i].modTime.After(items[j].modTime)
			}
			return items[i].path > items[j].path
		})
		kept := 0
		for _, it := range items {
			expired := !it.modTime.After(maxAgeCutoff)
			if !expired && kept < keepLatest {
				kept++
				continue
			}
			reason := "non_release_artifact_excess"
			if expired {
				reason = "non_release_artifact_expired"
			}
			out = append(out, Candidate{
				Path:      it.path,
				SizeBytes: it.size,
				LastUsed:  it.modTime,
				Reason:    reason,
				Priority:  priority,
			})
		}
	}
	return out
}

// scanPreviewArtifacts cleans preview artifacts (P2) once their branch is closed plus
// PreviewAfterCloseDays (7d normal / 2d disk-small per Master Plan 12.5, C21).
func (m *Manager) scanPreviewArtifacts(ctx context.Context, baseDirs []string, eff EffectivePolicy, now time.Time, level int, priority int) []Candidate {
	cutoff := now.AddDate(0, 0, -eff.PreviewAfterCloseDays)
	var out []Candidate

	for _, base := range baseDirs {
		projEntries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, pe := range projEntries {
			if !pe.IsDir() {
				continue
			}
			projPath := filepath.Join(base, pe.Name())
			branchEntries, err := os.ReadDir(projPath)
			if err != nil {
				continue
			}
			for _, be := range branchEntries {
				bPath := filepath.Join(projPath, be.Name())
				info, err := be.Info()
				if err != nil {
					continue
				}
				st, known := m.resolveBranchState(ctx, pe.Name(), be.Name())
				if level >= Level3 {
					// At Level 3, delete closed previews immediately and open previews older than 24h.
					if (known && !st.Open) || !info.ModTime().After(now.Add(-24*time.Hour)) {
						out = append(out, Candidate{
							Path:      bPath,
							SizeBytes: pathSize(bPath),
							LastUsed:  info.ModTime(),
							Reason:    "preview_level3",
							Priority:  priority,
						})
					}
					continue
				}
				if !known || st.Open {
					// Branch is still open (or state unknown -> fail closed): keep preview.
					continue
				}
				closedRef := st.ClosedAt
				if closedRef.IsZero() {
					closedRef = info.ModTime()
				}
				if !closedRef.After(cutoff) {
					out = append(out, Candidate{
						Path:      bPath,
						SizeBytes: pathSize(bPath),
						LastUsed:  closedRef,
						Reason:    "preview_branch_closed_expired",
						Priority:  priority,
					})
				}
			}
		}
	}
	return out
}

func (m *Manager) resolveBranchState(ctx context.Context, projectID, branch string) (BranchState, bool) {
	if m.branchState != nil {
		if st, ok, err := m.branchState.BranchState(ctx, projectID, branch); err == nil && ok {
			return st, true
		}
	}
	if m.store == nil {
		return BranchState{}, false
	}
	var (
		status    string
		updatedMs sql.NullInt64
		found     bool
	)
	_ = m.store.Read(ctx, func(rd *store.Reader) error {
		err := rd.QueryRowContext(ctx, `
			SELECT status, updated_at
			FROM thread
			WHERE project_id = ? AND branch = ?
			ORDER BY updated_at DESC
			LIMIT 1`, projectID, branch).Scan(&status, &updatedMs)
		if err == nil {
			found = true
		}
		return nil
	})
	if !found {
		return BranchState{}, false
	}
	lower := strings.ToLower(strings.TrimSpace(status))
	isClosed := lower == "done" || lower == "merged" || lower == "closed" || lower == "archived"
	var closedAt time.Time
	if isClosed && updatedMs.Valid && updatedMs.Int64 > 0 {
		closedAt = time.UnixMilli(updatedMs.Int64).UTC()
	}
	return BranchState{
		Open:     !isClosed,
		Merged:   lower == "merged",
		Done:     lower == "done" || lower == "archived",
		ClosedAt: closedAt,
	}, true
}

// collectReleaseOffloadCandidates scans local release archives past retention (30d disk-small,
// 90d disk-normal) and Level 2+ uploaded Xcode archives (> 30d). Callers MUST verify off-site
// copy via ReleaseOffloader.VerifyOrOffload before deleting locally (Master Plan 12.5, C21, 21.11).
func (m *Manager) collectReleaseOffloadCandidates(root string, eff EffectivePolicy, now time.Time, level int) []ReleaseArtifact {
	days := eff.ReleaseArtifactsDays
	if eff.DiskClass == limits.DiskSmall && eff.ReleaseOffsiteAfterDays > 0 {
		days = eff.ReleaseOffsiteAfterDays
	}
	cutoff := now.AddDate(0, 0, -days)

	var out []ReleaseArtifact
	releaseBases := []string{
		filepath.Join(root, "artifacts", "releases"),
		filepath.Join(root, "releases"),
	}
	for _, base := range releaseBases {
		projEntries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, pe := range projEntries {
			projPath := filepath.Join(base, pe.Name())
			if !pe.IsDir() {
				continue
			}
			items, err := os.ReadDir(projPath)
			if err != nil {
				continue
			}
			for _, it := range items {
				p := filepath.Join(projPath, it.Name())
				info, err := it.Info()
				if err != nil || info.ModTime().After(cutoff) {
					continue
				}
				out = append(out, ReleaseArtifact{
					Path:      p,
					ProjectID: pe.Name(),
					Name:      it.Name(),
					SizeBytes: pathSize(p),
					ModTime:   info.ModTime(),
				})
			}
		}
	}

	// Level 2 & 3: Xcode archives older than 30 days that are already uploaded (Master Plan 12.4).
	if level >= Level2 {
		xcodeCutoff := now.AddDate(0, 0, -eff.XcodeArchiveDays)
		xcodeBases := []string{filepath.Join(root, "archives", "xcode")}
		if ext, ok := m.extraCacheDirs["xcode_archives"]; ok && ext != "" {
			xcodeBases = append(xcodeBases, ext)
		}
		for _, base := range xcodeBases {
			entries, err := os.ReadDir(base)
			if err != nil {
				continue
			}
			for _, e := range entries {
				p := filepath.Join(base, e.Name())
				info, err := e.Info()
				if err != nil || info.ModTime().After(xcodeCutoff) {
					continue
				}
				out = append(out, ReleaseArtifact{
					Path:      p,
					ProjectID: "xcode",
					Name:      e.Name(),
					SizeBytes: pathSize(p),
					ModTime:   info.ModTime(),
				})
			}
		}
	}
	return out
}

// computeArtifactSHA256 computes a deterministic SHA-256 digest of a file or directory tree so
// ReleaseOffloader can verify integrity at the off-site target before local deletion.
func computeArtifactSHA256(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if !info.IsDir() {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	var files []string
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() && d.Type()&os.ModeSymlink == 0 {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	for _, fp := range files {
		rel, _ := filepath.Rel(path, fp)
		_, _ = io.WriteString(h, filepath.ToSlash(rel)+"\x00")
		f, err := os.Open(fp)
		if err != nil {
			return "", err
		}
		_, cerr := io.Copy(h, f)
		_ = f.Close()
		if cerr != nil {
			return "", cerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// scanAllCaches scans all rebuildable caches (DerivedData, Gradle, SwiftPM, npm, pnpm, NuGet, Go,
// Cargo, Android), reports per-cache byte gauges via CacheMetrics, and selects eviction candidates.
func (m *Manager) scanAllCaches(root string, eff EffectivePolicy, now time.Time, level int, priority int, jobCaches []string) []Candidate {
	cacheKinds := []string{"derived_data", "gradle", "swiftpm", "npm", "pnpm", "nuget", "go", "cargo", "android"}
	var out []Candidate
	var cm CacheMetrics
	if c, ok := m.metrics.(CacheMetrics); ok {
		cm = c
	}

	for _, kind := range cacheKinds {
		dirs := m.cacheDirsForKind(root, kind)
		var kindBytes uint64
		for _, dir := range dirs {
			if _, err := os.Stat(dir); err != nil {
				continue
			}
			kindBytes += pathSize(dir)
			if level >= Level3 {
				// Level 3: purge ALL rebuildable caches except active set (Dev Plan §5.2, Master Plan 12.6).
				out = append(out, m.scanCacheLevel3(dir, kind, priority)...)
				continue
			}
			switch kind {
			case "derived_data":
				idleCutoff := now.AddDate(0, 0, -eff.DerivedDataIdleDays)
				out = append(out, m.scanDerivedDataDir(dir, idleCutoff, eff.CacheCapsBytes[kind], priority, jobCaches)...)
			case "gradle":
				idleCutoff := now.AddDate(0, 0, -eff.UnusedCacheDays)
				out = append(out, m.scanGradleCacheDir(dir, idleCutoff, eff.CacheCapsBytes[kind], priority, jobCaches)...)
			default:
				idleCutoff := now.AddDate(0, 0, -eff.UnusedCacheDays)
				out = append(out, m.scanCacheDir(dir, kind, idleCutoff, eff.CacheCapsBytes[kind], priority, jobCaches)...)
			}
		}
		if cm != nil {
			cm.SetCacheBytes(kind, kindBytes)
		}
	}
	return out
}

func (m *Manager) cacheDirsForKind(root, kind string) []string {
	seen := make(map[string]struct{}, 2)
	var out []string
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		cp, err := canonicalPath(p)
		if err != nil {
			cp = filepath.Clean(p)
		}
		if _, ok := seen[cp]; ok {
			return
		}
		seen[cp] = struct{}{}
		out = append(out, p)
	}
	if ext, ok := m.extraCacheDirs[kind]; ok && ext != "" {
		add(ext)
	}
	add(filepath.Join(root, "caches", kind))
	return out
}

func (m *Manager) scanCacheLevel3(dir, kind string, priority int) []Candidate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Candidate
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Candidate{
			Path:      p,
			SizeBytes: pathSize(p),
			LastUsed:  info.ModTime(),
			Reason:    "cache_level3:" + kind,
			Priority:  priority,
		})
	}
	return out
}

// scanDerivedDataDir supports both flat `<dir>/<worktree-entry>` and per-project
// `<dir>/<project>/<worktree-entry>` layouts, enforcing per-project cap (15 GB normal / 8 GB small)
// and worktree idle cutoff (5 days normal / 2 days small; Master Plan C21, Part 21.11).
func (m *Manager) scanDerivedDataDir(dir string, idleCutoff time.Time, perProjectCap uint64, priority int, jobCaches []string) []Candidate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var (
		out         []Candidate
		flatEntries []os.DirEntry
	)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() && isProjectDerivedDataContainer(p) {
			out = append(out, m.scanCacheDir(p, "derived_data", idleCutoff, perProjectCap, priority, jobCaches)...)
		} else {
			flatEntries = append(flatEntries, e)
		}
	}
	if len(flatEntries) > 0 {
		out = append(out, m.scanCacheEntries(dir, flatEntries, "derived_data", idleCutoff, perProjectCap, priority, jobCaches)...)
	}
	return out
}

// isProjectDerivedDataContainer returns true when dir holds worktree DerivedData subdirectories
// (e.g. derived_data/<project>/<worktree>) rather than direct build artifacts (Build/, Logs/, files).
func isProjectDerivedDataContainer(dir string) bool {
	children, err := os.ReadDir(dir)
	if err != nil || len(children) == 0 {
		return false
	}
	for _, c := range children {
		if !c.IsDir() {
			return false
		}
		name := c.Name()
		if name == "Build" || name == "Logs" || name == "Index.noindex" || name == "ModuleCache.noindex" {
			return false
		}
	}
	return true
}

// scanGradleCacheDir enforces Master Plan 12.5 & Part 21.11 for Gradle caches:
//   - `build-cache` entries older than unusedCutoff (14d) removed first;
//   - Total Gradle cache capped via LRU down to capBytes (15 GiB normal / 8 GiB disk-small).
func (m *Manager) scanGradleCacheDir(dir string, idleCutoff time.Time, capBytes uint64, priority int, jobCaches []string) []Candidate {
	buildCacheDir := filepath.Join(dir, "build-cache")
	if info, err := os.Stat(buildCacheDir); err != nil || !info.IsDir() {
		return m.scanCacheDir(dir, "gradle", idleCutoff, capBytes, priority, jobCaches)
	}

	type gradleItem struct {
		path    string
		size    uint64
		modTime time.Time
		inBC    bool
		expired bool
	}
	var (
		items     []gradleItem
		totalSize uint64
	)

	// 1. Scan build-cache entries individually.
	if bcEntries, err := os.ReadDir(buildCacheDir); err == nil {
		for _, e := range bcEntries {
			p := filepath.Join(buildCacheDir, e.Name())
			if isProtectedByJobCache(p, jobCaches) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			sz := pathSize(p)
			totalSize += sz
			items = append(items, gradleItem{
				path:    p,
				size:    sz,
				modTime: info.ModTime(),
				inBC:    true,
				expired: !info.ModTime().After(idleCutoff),
			})
		}
	}

	// 2. Scan sibling Gradle cache entries (modules-2, jars, transforms, etc.).
	if topEntries, err := os.ReadDir(dir); err == nil {
		for _, e := range topEntries {
			if e.Name() == "build-cache" {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if isProtectedByJobCache(p, jobCaches) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			sz := pathSize(p)
			totalSize += sz
			items = append(items, gradleItem{
				path:    p,
				size:    sz,
				modTime: info.ModTime(),
				inBC:    false,
				expired: !info.ModTime().After(idleCutoff),
			})
		}
	}

	// Prioritize build-cache entries before general caches, and oldest mtime first (LRU).
	sort.Slice(items, func(i, j int) bool {
		if items[i].inBC != items[j].inBC {
			return items[i].inBC
		}
		if !items[i].modTime.Equal(items[j].modTime) {
			return items[i].modTime.Before(items[j].modTime)
		}
		return items[i].path < items[j].path
	})

	var (
		out       []Candidate
		remaining = totalSize
	)
	for _, it := range items {
		if it.expired {
			reason := "cache_unused:gradle"
			if it.inBC {
				reason = "cache_gradle_build_cache_unused"
			}
			out = append(out, Candidate{
				Path:      it.path,
				SizeBytes: it.size,
				LastUsed:  it.modTime,
				Reason:    reason,
				Priority:  priority,
			})
			remaining -= it.size
		}
	}
	if capBytes > 0 && remaining > capBytes {
		for _, it := range items {
			if it.expired {
				continue
			}
			if remaining <= capBytes {
				break
			}
			out = append(out, Candidate{
				Path:      it.path,
				SizeBytes: it.size,
				LastUsed:  it.modTime,
				Reason:    "cache_over_cap:gradle",
				Priority:  priority + 1,
			})
			remaining -= it.size
		}
	}
	return out
}

// scanExecutorSessions scans Claude Code, Codex, and Hermes session directories while NEVER
// touching Hermes memories, skills, or configuration (Master Plan 12.5, 12.7 item 7, Dev Plan §5.2).
func (m *Manager) scanExecutorSessions(ctx context.Context, root string, eff EffectivePolicy, now time.Time, level int, priority int, jobCaches []string) []Candidate {
	cutoff := now.AddDate(0, 0, -eff.ExecutorSessionsDays)
	if level >= Level3 {
		cutoff = now.AddDate(0, 0, -7)
	}
	archivedThreads := m.archivedThreadIDs(ctx)
	activeThreads := m.activeTurnThreadIDs(ctx)

	sessionDirs := []string{
		filepath.Join(root, "sessions"),
		filepath.Join(root, "hermes", "sessions"),
		filepath.Join(root, "executors", "claude", "sessions"),
		filepath.Join(root, "executors", "codex", "sessions"),
	}
	var out []Candidate
	for _, dir := range sessionDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			p := filepath.Join(dir, name)
			if level < Level3 && isProtectedByJobCache(p, jobCaches) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			threadID := extractThreadIDFromSessionName(name)
			if threadID != "" && activeThreads[threadID] {
				continue
			}
			isArchived := threadID != "" && archivedThreads[threadID]
			if !isArchived && info.ModTime().After(cutoff) {
				continue
			}
			reason := "executor_session_expired"
			if isArchived {
				reason = "executor_session_archived_thread"
			}
			out = append(out, Candidate{
				Path:      p,
				SizeBytes: pathSize(p),
				LastUsed:  info.ModTime(),
				Reason:    reason,
				Priority:  priority,
			})
		}
	}
	return out
}

func extractThreadIDFromSessionName(name string) string {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	if strings.HasPrefix(base, "thr_") {
		return base
	}
	return ""
}

func (m *Manager) archivedThreadIDs(ctx context.Context) map[string]bool {
	out := make(map[string]bool)
	if m.store == nil {
		return out
	}
	_ = m.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `SELECT id FROM thread WHERE LOWER(status) = 'archived'`)
		if err != nil {
			return nil
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				out[id] = true
			}
		}
		return nil
	})
	return out
}

func (m *Manager) activeTurnThreadIDs(ctx context.Context) map[string]bool {
	out := make(map[string]bool)
	if m.store == nil {
		return out
	}
	_ = m.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT DISTINCT thread_id
			FROM turn
			WHERE state IN ('Starting','Running','Steering','Queued')`)
		if err != nil {
			return nil
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				out[id] = true
			}
		}
		return nil
	})
	return out
}

// RunAfterJob executes the post-job clean-up level (Master Plan 12.4 "Job"):
// deletes the finished job workspace and trims that project's DerivedData if over its cap.
func (m *Manager) RunAfterJob(ctx context.Context, jobID, projectID string) (RunResult, error) {
	m.runMu.Lock()
	defer m.runMu.Unlock()

	started := m.now()
	res := RunResult{
		ID:        "cln_" + ulidMake(),
		Level:     0, // post-job clean-up
		Trigger:   TriggerPostJob,
		StartedAt: started,
	}
	eff := m.EffectivePolicy()
	root := m.deleter.HubRoot()
	jobCaches := m.canonicalJobCaches()

	var candidates []Candidate
	if strings.TrimSpace(jobID) != "" {
		for _, ws := range []string{
			filepath.Join(root, "work", "jobs", jobID),
			filepath.Join(root, "jobs", jobID),
		} {
			if info, err := os.Lstat(ws); err == nil {
				candidates = append(candidates, Candidate{
					Path:      ws,
					SizeBytes: pathSize(ws),
					LastUsed:  info.ModTime(),
					Reason:    "job_workspace",
					Priority:  10,
				})
			}
		}
	}

	if strings.TrimSpace(projectID) != "" {
		capBytes := eff.CacheCapsBytes["derived_data"]
		// Use a far-past idle cutoff so post-job only trims if the project's DerivedData is over cap.
		noIdleCutoff := time.Time{}
		for _, base := range m.cacheDirsForKind(root, "derived_data") {
			projDD := filepath.Join(base, projectID)
			if info, err := os.Stat(projDD); err == nil && info.IsDir() {
				candidates = append(candidates, m.scanCacheDir(projDD, "derived_data", noIdleCutoff, capBytes, 20, jobCaches)...)
			}
		}
	}

	for _, c := range candidates {
		if err := m.deleter.Delete(ctx, c.Path); err != nil {
			if errors.Is(err, ErrDenied) {
				res.Refused = append(res.Refused, c.Path)
				continue
			}
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", c.Path, err))
			continue
		}
		res.Deleted = append(res.Deleted, c)
		res.FreedBytes += c.SizeBytes
	}

	res.EndedAt = m.now()
	if m.metrics != nil && res.FreedBytes > 0 {
		m.metrics.AddFreedBytes(0, res.FreedBytes)
	}
	return res, nil
}
