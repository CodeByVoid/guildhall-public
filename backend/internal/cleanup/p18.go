package cleanup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// CleanupRunRecord is a persisted row from SQLite table `cleanup_run` served to P18 › Storage,
// archive and backups (`AdminService.ListCleanupRuns`; Master Plan C21, admin.proto CleanupRun).
type CleanupRunRecord struct {
	ID         string      `json:"id"`
	Level      int         `json:"level"`
	Trigger    string      `json:"trigger"`
	StartedAt  time.Time   `json:"started_at"`
	EndedAt    *time.Time  `json:"ended_at,omitempty"`
	FreedBytes uint64      `json:"freed_bytes"`
	ItemCount  int         `json:"item_count"`
	Items      []Candidate `json:"items,omitempty"`
	Errors     []string    `json:"errors,omitempty"`
}

// FolderUsage reports one directory's footprint in the P18 largest-folders breakdown.
type FolderUsage struct {
	Path      string `json:"path"` // relative to HubRoot, or "external:<kind>"
	AbsPath   string `json:"abs_path"`
	Category  string `json:"category"` // e.g. "caches", "worktrees", "archive", "blobs", "db"
	SizeBytes uint64 `json:"size_bytes"`
	FileCount int    `json:"file_count"`
	Protected bool   `json:"protected"` // true when covered by the compiled deny list
}

// ProjectDiskUsage summarizes storage attributed to one project across hub directories (Master Plan 12.4).
type ProjectDiskUsage struct {
	ProjectID string `json:"project_id"`
	SizeBytes uint64 `json:"size_bytes"`
}

// StorageUsageReport is the P18 › Storage, archive and backups disk breakdown (Master Plan 12.4, C21, Dev Plan §5.4).
type StorageUsageReport struct {
	SampledAt        time.Time          `json:"sampled_at"`
	DiskClass        limits.DiskClass   `json:"disk_class"`
	VolumeTotalBytes uint64             `json:"volume_total_bytes"`
	VolumeUsedBytes  uint64             `json:"volume_used_bytes"`
	VolumeFreeBytes  uint64             `json:"volume_free_bytes"`
	UsedPercent      float64            `json:"used_percent"`
	ThresholdLevel   disk.Level         `json:"threshold_level"`
	HubTotalBytes    uint64             `json:"hub_total_bytes"`
	ArchiveBytes     uint64             `json:"archive_bytes"` // Stage archive size (kept forever per Q18)
	LargestFolders   []FolderUsage      `json:"largest_folders"`
	ProjectUsage     []ProjectDiskUsage `json:"project_usage,omitempty"`
}

// RetentionSummary is the read-only P18 › Storage, archive and backups retention table for the
// active disk class (Master Plan C21, C22 screen contract, Part 21.11).
type RetentionSummary struct {
	DiskClass                limits.DiskClass  `json:"disk_class"`
	StageArchivesKeptForever bool              `json:"stage_archives_kept_forever"` // always true (Q18)
	BuildLogsFullDays        int               `json:"build_logs_full_days"`
	BuildLogsTrimmedDays     int               `json:"build_logs_trimmed_days"`
	NonReleaseArtifactsDays  int               `json:"non_release_artifacts_days"`
	ArtifactsKeepLatest      int               `json:"artifacts_keep_latest"`
	ReleaseArtifactsDays     int               `json:"release_artifacts_days"`
	ReleaseOffsiteAfterDays  int               `json:"release_offsite_after_days"`
	PreviewAfterCloseDays    int               `json:"preview_after_close_days"`
	TestResultsDays          int               `json:"test_results_days"`
	DerivedDataIdleDays      int               `json:"derived_data_idle_days"`
	WorktreeAfterMergeHours  int               `json:"worktree_after_merge_hours"`
	WorktreeIdleDays         int               `json:"worktree_idle_days"`
	WorktreesActiveCap       int               `json:"worktrees_active_cap"`
	ExecutorSessionsDays     int               `json:"executor_sessions_days"`
	ServiceLogsPlainDays     int               `json:"service_logs_plain_days"`
	ServiceLogsGzipDays      int               `json:"service_logs_gzip_days"`
	PromptTextDays           int               `json:"prompt_text_days"`
	ClientErrorsDays         int               `json:"client_errors_days"`
	CacheCapsBytes           map[string]uint64 `json:"cache_caps_bytes"`
}

// PolicyRecord models AdminService.GetCleanupPolicy / UpdateCleanupPolicy (`admin.proto CleanupPolicy`).
type PolicyRecord struct {
	Policy    Policy     `json:"policy"`
	YAML      string     `json:"yaml"`
	Version   int64      `json:"version"`
	SHA256    string     `json:"sha256"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// ListCleanupRuns returns persisted clean-up runs from SQLite table `cleanup_run`, newest first,
// with cursor pagination (`pageToken` = `<started_at_ms>:<id>`).
func (m *Manager) ListCleanupRuns(ctx context.Context, limit int, pageToken string) ([]CleanupRunRecord, string, error) {
	if m.store == nil {
		return nil, "", nil
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	var (
		hasCursor  bool
		cursorTime int64
		cursorID   string
	)
	if strings.TrimSpace(pageToken) != "" {
		parts := strings.SplitN(pageToken, ":", 2)
		if len(parts) != 2 {
			return nil, "", fmt.Errorf("cleanup: invalid page_token %q", pageToken)
		}
		ts, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return nil, "", fmt.Errorf("cleanup: invalid page_token timestamp: %w", err)
		}
		hasCursor = true
		cursorTime = ts
		cursorID = parts[1]
	}

	var rowsOut []CleanupRunRecord
	err := m.store.Read(ctx, func(rd *store.Reader) error {
		var (
			rows *sql.Rows
			qerr error
		)
		if hasCursor {
			rows, qerr = rd.QueryContext(ctx, `
				SELECT id, level, trigger, started_at, ended_at, freed_bytes, items, errors
				FROM cleanup_run
				WHERE (started_at < ?) OR (started_at = ? AND id < ?)
				ORDER BY started_at DESC, id DESC
				LIMIT ?`, cursorTime, cursorTime, cursorID, limit+1)
		} else {
			rows, qerr = rd.QueryContext(ctx, `
				SELECT id, level, trigger, started_at, ended_at, freed_bytes, items, errors
				FROM cleanup_run
				ORDER BY started_at DESC, id DESC
				LIMIT ?`, limit+1)
		}
		if qerr != nil {
			return fmt.Errorf("cleanup: query cleanup_run: %w", qerr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				rec        CleanupRunRecord
				startedMs  int64
				endedMs    sql.NullInt64
				freedBytes int64
				itemsJSON  sql.NullString
				errsJSON   sql.NullString
			)
			if serr := rows.Scan(&rec.ID, &rec.Level, &rec.Trigger, &startedMs, &endedMs, &freedBytes, &itemsJSON, &errsJSON); serr != nil {
				return fmt.Errorf("cleanup: scan cleanup_run: %w", serr)
			}
			rec.StartedAt = time.UnixMilli(startedMs).UTC()
			if endedMs.Valid && endedMs.Int64 > 0 {
				et := time.UnixMilli(endedMs.Int64).UTC()
				rec.EndedAt = &et
			}
			if freedBytes > 0 {
				rec.FreedBytes = uint64(freedBytes)
			}
			if itemsJSON.Valid && strings.TrimSpace(itemsJSON.String) != "" && itemsJSON.String != "null" {
				var items []Candidate
				if jerr := json.Unmarshal([]byte(itemsJSON.String), &items); jerr == nil {
					rec.Items = items
					rec.ItemCount = len(items)
				}
			}
			if errsJSON.Valid && strings.TrimSpace(errsJSON.String) != "" && errsJSON.String != "null" {
				var errs []string
				if jerr := json.Unmarshal([]byte(errsJSON.String), &errs); jerr == nil {
					rec.Errors = errs
				}
			}
			rowsOut = append(rowsOut, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, "", err
	}

	var nextToken string
	if len(rowsOut) > limit {
		rowsOut = rowsOut[:limit]
		last := rowsOut[len(rowsOut)-1]
		nextToken = fmt.Sprintf("%d:%s", last.StartedAt.UnixMilli(), last.ID)
	}
	return rowsOut, nextToken, nil
}

// DiskUsageReport computes the largest-folders breakdown, archive size, per-project usage, and
// volume gauge data for P18 › Storage, archive and backups (Master Plan 12.4, C21, Dev Plan §5.4).
// It NEVER descends into mounted backup targets (`$GH/mnt/`, `$GH/run/mnt/`) and never follows symlinks.
func (m *Manager) DiskUsageReport(ctx context.Context, topN int) (StorageUsageReport, error) {
	if topN <= 0 {
		topN = 10
	}
	now := m.now()
	root := m.deleter.HubRoot()
	eff := m.EffectivePolicy()

	rep := StorageUsageReport{
		SampledAt: now,
		DiskClass: m.caps.DiskClass(),
	}

	// Populate volume stats if DiskSampler is wired, else fall back to cached ThresholdStatus.
	if m.diskSampler != nil {
		if sample, err := m.diskSampler.Sample(ctx, root); err == nil {
			rep.VolumeTotalBytes = sample.TotalBytes
			rep.VolumeUsedBytes = sample.UsedBytes
			rep.VolumeFreeBytes = sample.FreeBytes
			rep.UsedPercent = sample.UsedPercent()
			rep.ThresholdLevel = eff.Thresholds.Evaluate(sample.UsedPercent())
		}
	} else {
		ts := m.ThresholdStatus()
		rep.UsedPercent = ts.UsedPercent
		rep.ThresholdLevel = ts.Level
	}

	mntSkip := map[string]bool{
		filepath.Join(root, "mnt"):        true,
		filepath.Join(root, "run", "mnt"): true,
	}

	var (
		folders   []FolderUsage
		projBytes = make(map[string]uint64)
	)

	// Measure each top-level folder under HubRoot (skipping mounted targets under mnt/ and run/mnt/).
	topEntries, err := os.ReadDir(root)
	if err != nil {
		return rep, fmt.Errorf("cleanup: read HubRoot %s: %w", root, err)
	}
	for _, e := range topEntries {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		name := e.Name()
		p := filepath.Join(root, name)
		if mntSkip[p] {
			continue
		}
		sz, files := safeTreeSize(p, mntSkip)
		rep.HubTotalBytes += sz
		if name == "archive" {
			rep.ArchiveBytes = sz
		}
		folders = append(folders, FolderUsage{
			Path:      name,
			AbsPath:   p,
			Category:  name,
			SizeBytes: sz,
			FileCount: files,
			Protected: m.isProtectedTopDir(p),
		})

		// Also drill down one level into high-interest containers for finer breakdown & project attribution.
		if e.IsDir() && (name == "caches" || name == "artifacts" || name == "worktrees" || name == "archive") {
			subEntries, serr := os.ReadDir(p)
			if serr != nil {
				continue
			}
			for _, se := range subEntries {
				sp := filepath.Join(p, se.Name())
				if mntSkip[sp] {
					continue
				}
				ssz, sfiles := safeTreeSize(sp, mntSkip)
				if name == "caches" || name == "artifacts" {
					folders = append(folders, FolderUsage{
						Path:      filepath.ToSlash(filepath.Join(name, se.Name())),
						AbsPath:   sp,
						Category:  name,
						SizeBytes: ssz,
						FileCount: sfiles,
						Protected: m.isProtectedTopDir(sp),
					})
				}
				// Project attribution for archive/<prj>, worktrees/<wt>, artifacts/builds/<prj>, caches/derived_data/<prj>.
				switch name {
				case "archive":
					projID := strings.TrimSuffix(se.Name(), ".git")
					projBytes[projID] += ssz
				case "artifacts":
					if se.IsDir() {
						if prjs, perr := os.ReadDir(sp); perr == nil {
							for _, prj := range prjs {
								if prj.IsDir() {
									psz, _ := safeTreeSize(filepath.Join(sp, prj.Name()), mntSkip)
									projBytes[prj.Name()] += psz
								}
							}
						}
					}
				case "caches":
					if se.Name() == "derived_data" && se.IsDir() {
						if prjs, perr := os.ReadDir(sp); perr == nil {
							for _, prj := range prjs {
								if prj.IsDir() {
									psz, _ := safeTreeSize(filepath.Join(sp, prj.Name()), mntSkip)
									projBytes[prj.Name()] += psz
								}
							}
						}
					}
				}
			}
		}
	}

	// Include configured external cache roots (e.g. ~/Library/Developer/Xcode/DerivedData, ~/.gradle).
	extKeys := make([]string, 0, len(m.extraCacheDirs))
	for k := range m.extraCacheDirs {
		extKeys = append(extKeys, k)
	}
	sort.Strings(extKeys)
	for _, k := range extKeys {
		dir := m.extraCacheDirs[k]
		if _, serr := os.Stat(dir); serr != nil {
			continue
		}
		if isUnder(dir, root) {
			continue
		}
		sz, files := safeTreeSize(dir, mntSkip)
		folders = append(folders, FolderUsage{
			Path:      "external:" + k,
			AbsPath:   dir,
			Category:  "caches",
			SizeBytes: sz,
			FileCount: files,
			Protected: false,
		})
	}

	// Enrich project usage from worktree thread metadata when available.
	metaByPath := m.loadWorktreeThreadMetadata(ctx)
	for wtPath, meta := range metaByPath {
		if meta.projectID != "" {
			if sz, _ := safeTreeSize(wtPath, mntSkip); sz > 0 {
				projBytes[meta.projectID] += sz
			}
		}
	}

	sort.Slice(folders, func(i, j int) bool {
		if folders[i].SizeBytes != folders[j].SizeBytes {
			return folders[i].SizeBytes > folders[j].SizeBytes
		}
		return folders[i].Path < folders[j].Path
	})
	if len(folders) > topN {
		folders = folders[:topN]
	}
	rep.LargestFolders = folders

	for pid, sz := range projBytes {
		if sz > 0 {
			rep.ProjectUsage = append(rep.ProjectUsage, ProjectDiskUsage{
				ProjectID: pid,
				SizeBytes: sz,
			})
		}
	}
	sort.Slice(rep.ProjectUsage, func(i, j int) bool {
		if rep.ProjectUsage[i].SizeBytes != rep.ProjectUsage[j].SizeBytes {
			return rep.ProjectUsage[i].SizeBytes > rep.ProjectUsage[j].SizeBytes
		}
		return rep.ProjectUsage[i].ProjectID < rep.ProjectUsage[j].ProjectID
	})

	return rep, nil
}

func (m *Manager) isProtectedTopDir(absPath string) bool {
	cp, err := canonicalPath(absPath)
	if err != nil {
		cp = filepath.Clean(absPath)
	}
	for _, dp := range m.deleter.DenyPaths() {
		if isSameOrUnder(cp, dp) {
			return true
		}
	}
	return false
}

func safeTreeSize(root string, skipDirs map[string]bool) (bytes uint64, files int) {
	info, err := os.Lstat(root)
	if err != nil {
		return 0, 0
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, 0
	}
	if !info.IsDir() {
		return uint64(max(info.Size(), 0)), 1
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() && skipDirs[p] {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() {
			if fi, serr := d.Info(); serr == nil {
				bytes += uint64(max(fi.Size(), 0))
				files++
			}
		}
		return nil
	})
	return bytes, files
}

// UnsavedWorktrees inspects `$GH/worktrees/` and `$GH/scratch/` read-only and returns every
// worktree or private scratch folder that cannot be automatically cleaned up due to uncommitted
// changes, stashes, unpushed commits, or an active branch lock (Master Plan 12.5, C21; Dev Plan §5.4).
func (m *Manager) UnsavedWorktrees(ctx context.Context) ([]UnsavedWorktree, error) {
	root := m.deleter.HubRoot()
	metaByPath := m.loadWorktreeThreadMetadata(ctx)
	var out []UnsavedWorktree

	containers := []struct {
		dir  string
		kind string
	}{
		{dir: filepath.Join(root, "worktrees"), kind: "worktree"},
		{dir: filepath.Join(root, "scratch"), kind: "scratch"},
	}
	for _, ctr := range containers {
		entries, err := os.ReadDir(ctr.dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("cleanup: read %s: %w", ctr.dir, err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			p := filepath.Join(ctr.dir, e.Name())
			info, err := e.Info()
			if err != nil {
				continue
			}
			cp, cerr := canonicalPath(p)
			if cerr != nil {
				cp = filepath.Clean(p)
			}
			uw, protected := m.inspectWorktreeSafety(ctx, p, e.Name(), ctr.kind, info.ModTime(), metaByPath[cp])
			if protected {
				out = append(out, uw)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out, nil
}

// RetentionSummary returns the read-only P18 › Storage, archive and backups retention table for
// the active disk class (Master Plan C21, C22 screen contract, Part 21.11).
func (m *Manager) RetentionSummary(ctx context.Context) RetentionSummary {
	eff := m.EffectivePolicy()
	capsCopy := make(map[string]uint64, len(eff.CacheCapsBytes))
	for k, v := range eff.CacheCapsBytes {
		capsCopy[k] = v
	}
	return RetentionSummary{
		DiskClass:                eff.DiskClass,
		StageArchivesKeptForever: true, // Q18: invariant
		BuildLogsFullDays:        eff.BuildLogsFullDays,
		BuildLogsTrimmedDays:     eff.BuildLogsTrimmedDays,
		NonReleaseArtifactsDays:  eff.NonReleaseArtifactsDays,
		ArtifactsKeepLatest:      eff.ArtifactsKeepLatest,
		ReleaseArtifactsDays:     eff.ReleaseArtifactsDays,
		ReleaseOffsiteAfterDays:  eff.ReleaseOffsiteAfterDays,
		PreviewAfterCloseDays:    eff.PreviewAfterCloseDays,
		TestResultsDays:          eff.TestResultsDays,
		DerivedDataIdleDays:      eff.DerivedDataIdleDays,
		WorktreeAfterMergeHours:  eff.WorktreeAfterMergeHours,
		WorktreeIdleDays:         eff.WorktreeIdleDays,
		WorktreesActiveCap:       eff.WorktreesActiveCap,
		ExecutorSessionsDays:     eff.ExecutorSessionsDays,
		ServiceLogsPlainDays:     eff.ServiceLogsPlainDays,
		ServiceLogsGzipDays:      eff.ServiceLogsGzipDays,
		PromptTextDays:           m.effectivePromptRetentionDays(ctx),
		ClientErrorsDays:         m.effectiveDiagnosticsRetentionDays(ctx),
		CacheCapsBytes:           capsCopy,
	}
}

// GetCleanupPolicy returns the active clean-up policy along with its version metadata from
// SQLite table `policy_version` (`AdminService.GetCleanupPolicy`).
func (m *Manager) GetCleanupPolicy(ctx context.Context) (PolicyRecord, error) {
	pol := m.Policy()
	raw, err := MarshalPolicyYAML(pol)
	if err != nil {
		return PolicyRecord{}, err
	}
	sum := sha256.Sum256(raw)
	rec := PolicyRecord{
		Policy:  pol,
		YAML:    string(raw),
		Version: 1,
		SHA256:  hex.EncodeToString(sum[:]),
	}
	if m.store == nil {
		return rec, nil
	}
	err = m.store.Read(ctx, func(rd *store.Reader) error {
		var (
			ver       int64
			sha       string
			loadedMs  int64
			updatedBy sql.NullString
		)
		qerr := rd.QueryRowContext(ctx, `
			SELECT version, sha256, loaded_at, updated_by
			FROM policy_version
			WHERE file = ?`, PolicyVersionFile).Scan(&ver, &sha, &loadedMs, &updatedBy)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("cleanup: query policy_version: %w", qerr)
		}
		rec.Version = ver
		rec.SHA256 = sha
		if updatedBy.Valid {
			rec.UpdatedBy = updatedBy.String
		}
		if loadedMs > 0 {
			t := time.UnixMilli(loadedMs).UTC()
			rec.UpdatedAt = &t
		}
		return nil
	})
	return rec, err
}

// UpdateCleanupPolicy validates yamlText (refusing any archive key with ErrArchiveRetainedForever),
// enforces expectedVersion optimistic locking (`ErrVersionConflict`), updates `policy_version`,
// applies the new policy, and emits BOTH `cleanup.policy_updated` AND `setting.changed` audit rows
// with old and new values (Master Plan C21, R52).
func (m *Manager) UpdateCleanupPolicy(ctx context.Context, actor, yamlText string, expectedVersion int64) (PolicyRecord, error) {
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	newPol, err := ParsePolicy([]byte(yamlText))
	if err != nil {
		return PolicyRecord{}, err
	}
	oldPol := m.Policy()
	oldYAMLBytes, _ := MarshalPolicyYAML(oldPol)
	oldYAML := string(oldYAMLBytes)

	sum := sha256.Sum256([]byte(yamlText))
	shaHex := hex.EncodeToString(sum[:])
	now := m.now().UTC()
	nowMs := now.UnixMilli()

	var nextVer int64 = 1
	if m.store != nil {
		err = m.store.Tx(ctx, func(w *store.Writer) error {
			var curVer int64
			qerr := w.QueryRowContext(ctx, `
				SELECT version FROM policy_version WHERE file = ?`, PolicyVersionFile).Scan(&curVer)
			if errors.Is(qerr, sql.ErrNoRows) {
				curVer = 1
			} else if qerr != nil {
				return fmt.Errorf("cleanup: read policy_version: %w", qerr)
			}
			if expectedVersion > 0 && expectedVersion != curVer {
				return fmt.Errorf("cleanup: %w: expected version %d, current %d", ErrVersionConflict, expectedVersion, curVer)
			}
			nextVer = curVer + 1
			_, eerr := w.ExecContext(ctx, `
				INSERT INTO policy_version (file, version, sha256, loaded_at, updated_by)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(file) DO UPDATE SET
					version = excluded.version,
					sha256 = excluded.sha256,
					loaded_at = excluded.loaded_at,
					updated_by = excluded.updated_by`,
				PolicyVersionFile, nextVer, shaHex, nowMs, actor)
			if eerr != nil {
				return fmt.Errorf("cleanup: upsert policy_version: %w", eerr)
			}
			return nil
		})
		if err != nil {
			return PolicyRecord{}, err
		}
	} else if expectedVersion > 0 && expectedVersion != 1 {
		return PolicyRecord{}, fmt.Errorf("cleanup: %w: expected version %d, current 1", ErrVersionConflict, expectedVersion)
	}

	m.mu.Lock()
	m.policy = newPol
	m.mu.Unlock()

	if m.audit != nil {
		detail := map[string]any{
			"file":      PolicyVersionFile,
			"version":   nextVer,
			"old_value": oldYAML,
			"new_value": yamlText,
		}
		if aerr := m.audit.Record(ctx, AuditEvent{
			Action: AuditActionPolicyUpdated,
			Actor:  actor,
			Target: PolicyVersionFile,
			Detail: detail,
		}); aerr != nil {
			m.log.Error("cleanup: audit cleanup.policy_updated failed", "err", aerr)
		}
		if aerr := m.audit.Record(ctx, AuditEvent{
			Action: AuditActionSettingChange,
			Actor:  actor,
			Target: PolicyVersionFile,
			Detail: detail,
		}); aerr != nil {
			m.log.Error("cleanup: audit setting.changed failed", "err", aerr)
		}
	}

	return PolicyRecord{
		Policy:    newPol,
		YAML:      yamlText,
		Version:   nextVer,
		SHA256:    shaHex,
		UpdatedBy: actor,
		UpdatedAt: &now,
	}, nil
}
