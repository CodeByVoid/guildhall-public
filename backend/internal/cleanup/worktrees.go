package cleanup

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// UnsavedWorktree describes a worktree or private scratch folder that cannot be automatically
// deleted due to uncommitted changes, stashes, unpushed commits, or an active branch lock
// (Master Plan 12.5, 12.7 item 6, C21; Dev Plan §5.2, §5.4 P18).
type UnsavedWorktree struct {
	Path           string    `json:"path"`
	Name           string    `json:"name"`
	Kind           string    `json:"kind"` // "worktree" | "scratch"
	ThreadID       string    `json:"thread_id,omitempty"`
	ProjectID      string    `json:"project_id,omitempty"`
	Branch         string    `json:"branch,omitempty"`
	CreatorID      string    `json:"creator_id,omitempty"`
	Reason         string    `json:"reason"`
	HasUncommitted bool      `json:"has_uncommitted"`
	HasStash       bool      `json:"has_stash"`
	HasUnpushed    bool      `json:"has_unpushed"`
	BranchLocked   bool      `json:"branch_locked"`
	SizeBytes      uint64    `json:"size_bytes"`
	LastModified   time.Time `json:"last_modified"`
}

// StoreBranchLockChecker queries SQLite tables `thread`, `lock`, and `turn` to determine whether
// a worktree directory currently holds an active branch lock or running turn.
type StoreBranchLockChecker struct {
	Store *store.Store
	Now   func() time.Time
}

// HasActiveBranchLock returns true if any thread pointing to worktreeDir holds an active branch
// lock in `lock` (holder_turn_id IS NOT NULL and lease unexpired) or has a live turn.
func (c StoreBranchLockChecker) HasActiveBranchLock(ctx context.Context, worktreeDir string) (bool, string, error) {
	if c.Store == nil {
		return false, "", nil
	}
	canon, err := canonicalPath(worktreeDir)
	if err != nil {
		canon = filepath.Clean(worktreeDir)
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowMs := nowFn().UTC().UnixMilli()

	var (
		locked bool
		reason string
	)
	err = c.Store.Read(ctx, func(rd *store.Reader) error {
		rows, qerr := rd.QueryContext(ctx, `
			SELECT id, COALESCE(repository_id, ''), COALESCE(branch, ''), COALESCE(worktree_path, '')
			FROM thread
			WHERE worktree_path IS NOT NULL AND worktree_path <> ''`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()

		type thrInfo struct {
			id     string
			repoID string
			branch string
		}
		var matched []thrInfo
		for rows.Next() {
			var id, repoID, branch, wtPath string
			if serr := rows.Scan(&id, &repoID, &branch, &wtPath); serr != nil {
				return serr
			}
			cwt, cerr := canonicalPath(wtPath)
			if cerr != nil {
				cwt = filepath.Clean(wtPath)
			}
			if cwt == canon || wtPath == worktreeDir {
				matched = append(matched, thrInfo{id: id, repoID: repoID, branch: branch})
			}
		}
		if rerr := rows.Err(); rerr != nil {
			return rerr
		}

		for _, thr := range matched {
			// 1. Check live turns on this thread.
			var activeTurnID string
			if terr := rd.QueryRowContext(ctx, `
				SELECT id FROM turn
				WHERE thread_id = ? AND state IN ('Starting','Running','Steering')
				LIMIT 1`, thr.id).Scan(&activeTurnID); terr == nil && activeTurnID != "" {
				locked = true
				reason = "active turn " + activeTurnID + " on thread " + thr.id
				return nil
			}

			// 2. Check active branch lock in `lock` table (`branch:<repo_id>:<branch>`).
			if thr.branch != "" {
				var holder sql.NullString
				var resource string
				if thr.repoID != "" {
					resource = "branch:" + thr.repoID + ":" + thr.branch
					if lerr := rd.QueryRowContext(ctx, `
						SELECT holder_turn_id FROM lock
						WHERE resource = ?
						  AND holder_turn_id IS NOT NULL
						  AND (lease_expires_at IS NULL OR lease_expires_at > ?)`,
						resource, nowMs).Scan(&holder); lerr == nil && holder.Valid && holder.String != "" {
						locked = true
						reason = "active branch lock " + resource + " held by " + holder.String
						return nil
					}
				} else {
					likePat := "branch:%:" + thr.branch
					if lerr := rd.QueryRowContext(ctx, `
						SELECT resource, holder_turn_id FROM lock
						WHERE resource LIKE ?
						  AND holder_turn_id IS NOT NULL
						  AND (lease_expires_at IS NULL OR lease_expires_at > ?)
						LIMIT 1`,
						likePat, nowMs).Scan(&resource, &holder); lerr == nil && holder.Valid && holder.String != "" {
						locked = true
						reason = "active branch lock " + resource + " held by " + holder.String
						return nil
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		// Fail closed on DB error so we never delete a potentially locked worktree.
		return true, "branch lock check error: " + err.Error(), err
	}
	return locked, reason, nil
}

type threadWorktreeMeta struct {
	threadID  string
	projectID string
	branch    string
	creatorID string
	status    string
	updatedAt time.Time
}

func (m *Manager) loadWorktreeThreadMetadata(ctx context.Context) map[string]threadWorktreeMeta {
	out := make(map[string]threadWorktreeMeta)
	if m.store == nil {
		return out
	}
	_ = m.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT id, COALESCE(project_id, ''), COALESCE(branch, ''), COALESCE(creator_id, ''),
			       COALESCE(status, ''), COALESCE(worktree_path, ''), COALESCE(updated_at, 0)
			FROM thread
			WHERE worktree_path IS NOT NULL AND worktree_path <> ''`)
		if err != nil {
			return nil
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				meta      threadWorktreeMeta
				wtPath    string
				updatedMs int64
			)
			if rows.Scan(&meta.threadID, &meta.projectID, &meta.branch, &meta.creatorID,
				&meta.status, &wtPath, &updatedMs) != nil {
				continue
			}
			if updatedMs > 0 {
				meta.updatedAt = time.UnixMilli(updatedMs).UTC()
			}
			key, err := canonicalPath(wtPath)
			if err != nil {
				key = filepath.Clean(wtPath)
			}
			out[key] = meta
		}
		return nil
	})
	return out
}

// scanWorktreesAndScratch scans `$GH/worktrees/` and `$GH/scratch/` enforcing:
//  1. Merged/Done worktrees removed after WorktreeAfterMergeHours (24 h) if clean, pushed, unlocked.
//  2. Idle worktrees removed after WorktreeIdleDays (30 d normal / 7 d disk-small) if clean, pushed, unlocked.
//  3. Disk-small active worktrees soft cap (12): LRU clean pushed unlocked worktrees removed past cap.
//  4. Level 3: all clean, pushed, unlocked, inactive worktrees become candidates.
//  5. NEVER deletes any worktree with uncommitted changes, stashes, unpushed commits, or active branch lock;
//     reports all unsaved/locked worktrees cleanly for P18 and optional ThreadNotifier.
func (m *Manager) scanWorktreesAndScratch(
	ctx context.Context,
	root string,
	eff EffectivePolicy,
	now time.Time,
	level int,
	priority int,
) (cands []Candidate, unsavedPaths []string, unsavedDetails []UnsavedWorktree) {
	idleCutoff := now.AddDate(0, 0, -eff.WorktreeIdleDays)
	mergeCutoff := now.Add(-time.Duration(eff.WorktreeAfterMergeHours) * time.Hour)
	metaByPath := m.loadWorktreeThreadMetadata(ctx)
	activePaths := m.canonicalActivePaths()

	type cleanItem struct {
		path          string
		size          uint64
		modTime       time.Time
		kind          string
		mergedExpired bool
		idleExpired   bool
	}
	var cleanWorktrees []cleanItem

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
			continue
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
			cp, err := canonicalPath(p)
			if err != nil {
				cp = filepath.Clean(p)
			}
			if isPathInSet(cp, activePaths) {
				continue
			}

			meta := metaByPath[cp]
			lowerStatus := strings.ToLower(strings.TrimSpace(meta.status))
			isMergedOrDone := lowerStatus == "done" || lowerStatus == "merged" || lowerStatus == "archived"
			mergedRef := meta.updatedAt
			if mergedRef.IsZero() {
				mergedRef = info.ModTime()
			}
			mergedExpired := isMergedOrDone && !mergedRef.After(mergeCutoff)
			idleExpired := !info.ModTime().After(idleCutoff)

			// Check branch lock and git safety.
			uw, protected := m.inspectWorktreeSafety(ctx, p, e.Name(), ctr.kind, info.ModTime(), meta)
			if protected {
				// Report unsaved/locked worktrees when they are past eligibility (or locked/dirty on inspection).
				if idleExpired || mergedExpired || level >= Level3 || uw.HasUncommitted || uw.HasStash || uw.HasUnpushed || uw.BranchLocked {
					// Keep backwards-compatible behavior for idle/merged/level3 unsaved reporting in RunResult:
					// only include in unsavedPaths when eligible or dirty/unpushed/locked.
					if idleExpired || mergedExpired || level >= Level3 || uw.BranchLocked {
						unsavedPaths = append(unsavedPaths, p)
						unsavedDetails = append(unsavedDetails, uw)
					}
				}
				continue
			}

			cleanWorktrees = append(cleanWorktrees, cleanItem{
				path:          p,
				size:          pathSize(p),
				modTime:       info.ModTime(),
				kind:          ctr.kind,
				mergedExpired: mergedExpired,
				idleExpired:   idleExpired,
			})
		}
	}

	// Sort clean worktrees oldest-first (LRU) so disk-small soft cap evicts LRU first (Master Plan C21).
	sort.Slice(cleanWorktrees, func(i, j int) bool {
		if !cleanWorktrees[i].modTime.Equal(cleanWorktrees[j].modTime) {
			return cleanWorktrees[i].modTime.Before(cleanWorktrees[j].modTime)
		}
		return cleanWorktrees[i].path < cleanWorktrees[j].path
	})

	selected := make(map[string]bool)
	activeWTCount := 0
	for _, it := range cleanWorktrees {
		if it.kind == "worktree" {
			activeWTCount++
		}
	}

	for _, it := range cleanWorktrees {
		var reason string
		switch {
		case level >= Level3:
			reason = "worktree_level3_clean"
		case it.mergedExpired:
			reason = "worktree_merged_done_expired"
		case it.idleExpired:
			reason = "worktree_idle_clean"
		}
		if reason != "" {
			selected[it.path] = true
			if it.kind == "worktree" {
				activeWTCount--
			}
			cands = append(cands, Candidate{
				Path:      it.path,
				SizeBytes: it.size,
				LastUsed:  it.modTime,
				Reason:    reason,
				Priority:  priority,
			})
		}
	}

	// Disk-small soft cap on active worktrees (12): evict LRU clean pushed worktrees past cap (Master Plan C21).
	if eff.WorktreesActiveCap > 0 && activeWTCount > eff.WorktreesActiveCap {
		for _, it := range cleanWorktrees {
			if activeWTCount <= eff.WorktreesActiveCap {
				break
			}
			if it.kind != "worktree" || selected[it.path] {
				continue
			}
			selected[it.path] = true
			activeWTCount--
			cands = append(cands, Candidate{
				Path:      it.path,
				SizeBytes: it.size,
				LastUsed:  it.modTime,
				Reason:    "worktree_disk_small_cap",
				Priority:  priority + 1,
			})
		}
	}

	return cands, unsavedPaths, unsavedDetails
}

func (m *Manager) inspectWorktreeSafety(
	ctx context.Context,
	path, name, kind string,
	modTime time.Time,
	meta threadWorktreeMeta,
) (UnsavedWorktree, bool) {
	uw := UnsavedWorktree{
		Path:         path,
		Name:         name,
		Kind:         kind,
		ThreadID:     meta.threadID,
		ProjectID:    meta.projectID,
		Branch:       meta.branch,
		CreatorID:    meta.creatorID,
		SizeBytes:    pathSize(path),
		LastModified: modTime,
	}

	var reasons []string
	if m.branchLocks != nil {
		locked, why, lerr := m.branchLocks.HasActiveBranchLock(ctx, path)
		if lerr != nil {
			uw.BranchLocked = true
			reasons = append(reasons, "branch lock check failed: "+lerr.Error())
		} else if locked {
			uw.BranchLocked = true
			if why == "" {
				why = "active branch lock held"
			}
			reasons = append(reasons, why)
		}
	}

	clean, why, gerr := m.wtGuard.IsCleanAndPushed(ctx, path)
	if gerr != nil {
		reasons = append(reasons, "git check failed: "+gerr.Error())
	} else if !clean {
		lower := strings.ToLower(why)
		if strings.Contains(lower, "uncommitted") || strings.Contains(lower, "dirty") {
			uw.HasUncommitted = true
		}
		if strings.Contains(lower, "stash") {
			uw.HasStash = true
		}
		if strings.Contains(lower, "unpushed") || strings.Contains(lower, "not pushed") || strings.Contains(lower, "local commits") {
			uw.HasUnpushed = true
		}
		if why == "" {
			why = "unsaved worktree changes"
		}
		reasons = append(reasons, why)
	}

	if len(reasons) == 0 {
		return uw, false
	}
	uw.Reason = strings.Join(reasons, "; ")
	return uw, true
}

func (m *Manager) canonicalActivePaths() []string {
	if m.activeSet == nil {
		return nil
	}
	raw := m.activeSet.ActivePaths()
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if cp, err := canonicalPath(p); err == nil {
			out = append(out, cp)
		}
	}
	return out
}

func isPathInSet(canon string, set []string) bool {
	for _, s := range set {
		if isSameOrUnder(canon, s) || isUnder(s, canon) {
			return true
		}
	}
	return false
}
