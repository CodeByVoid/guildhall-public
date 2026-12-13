package cleanup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// BlobGCResult summarizes one blob garbage collection pass (Dev Plan §5.2, Master Plan C9).
type BlobGCResult struct {
	DeletedBlobs []string `json:"deleted_blobs,omitempty"`
	FreedBytes   uint64   `json:"freed_bytes"`
	SkippedLive  int      `json:"skipped_live"`
	Errors       []string `json:"errors,omitempty"`
}

// RetentionSweepResult summarizes v6 SQLite retention sweeps (`client_error` and `message.text`).
type RetentionSweepResult struct {
	ClientErrorsDeleted int64 `json:"client_errors_deleted"`
	PromptsRedacted     int64 `json:"prompts_redacted"`
}

// runBlobGC deletes unreferenced blobs (`refs <= 0`) whose grace period and class retention TTL
// have elapsed (Dev Plan §5.2). It NEVER deletes:
//   - Any blob with `refs > 0`
//   - Any blob with `class = 'snapshot'` (stage archive snapshots are kept forever per Q18!)
//   - Any blob still referenced by live rows in build_job, side_effect, stage_document, or stage_snapshot
//
// Disk files are deleted strictly through Deleter.Delete BEFORE deleting the SQLite metadata row.
func (m *Manager) runBlobGC(ctx context.Context, root string, eff EffectivePolicy, now time.Time, level int) BlobGCResult {
	var res BlobGCResult
	blobRoot := m.blobRoot
	if blobRoot == "" {
		blobRoot = filepath.Join(root, "blobs")
	}

	// Also sweep abandoned blob upload staging files in <blobRoot>/tmp older than 24 h.
	tmpDir := filepath.Join(blobRoot, "tmp")
	for _, c := range m.scanDirectChildren(tmpDir, now.Add(-eff.TempScratchMaxAge), "blob_staging_expired", 54, nil) {
		if err := m.deleter.Delete(ctx, c.Path); err != nil {
			if !errors.Is(err, ErrDenied) {
				res.Errors = append(res.Errors, fmt.Sprintf("blob tmp %s: %v", c.Path, err))
			}
			continue
		}
		res.FreedBytes += c.SizeBytes
	}

	if m.store == nil {
		return res
	}

	type blobRow struct {
		sha256    string
		size      int64
		class     string
		createdAt int64
		lastRefAt sql.NullInt64
	}
	var candidates []blobRow
	err := m.store.Read(ctx, func(rd *store.Reader) error {
		rows, qerr := rd.QueryContext(ctx, `
			SELECT sha256, size, class, created_at, last_ref_at
			FROM blob
			WHERE refs <= 0 AND class <> ?
			ORDER BY COALESCE(last_ref_at, created_at) ASC`, blob.ClassSnapshot)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var b blobRow
			if serr := rows.Scan(&b.sha256, &b.size, &b.class, &b.createdAt, &b.lastRefAt); serr != nil {
				return serr
			}
			candidates = append(candidates, b)
		}
		return rows.Err()
	})
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("blob gc query: %v", err))
		return res
	}

	// Build a set of live references across core tables as defense-in-depth against stale refcounts.
	liveRefs := m.loadLiveBlobRefs(ctx)

	grace := eff.BlobGCGracePeriod
	if grace <= 0 {
		grace = DefaultBlobGCGracePeriod
	}

	for _, b := range candidates {
		if err := ctx.Err(); err != nil {
			res.Errors = append(res.Errors, err.Error())
			break
		}
		if !blob.ValidSHA256(b.sha256) || b.class == blob.ClassSnapshot {
			continue
		}
		if liveRefs[b.sha256] {
			res.SkippedLive++
			continue
		}
		refMs := b.createdAt
		if b.lastRefAt.Valid && b.lastRefAt.Int64 > refMs {
			refMs = b.lastRefAt.Int64
		}
		refTime := time.UnixMilli(refMs).UTC()

		// Level 1 & 2 require both grace period and class retention TTL to have elapsed.
		// Level 3 only enforces a minimal 1-hour grace period for unreferenced non-snapshot blobs.
		ttl := blobClassRetention(b.class, eff, grace)
		if level >= Level3 {
			ttl = time.Hour
		}
		if now.Sub(refTime) < ttl {
			continue
		}

		blobPath := filepath.Join(blobRoot, b.sha256[0:2], b.sha256[2:4], b.sha256)
		var diskSize uint64
		if info, serr := os.Stat(blobPath); serr == nil {
			diskSize = uint64(max(info.Size(), 0))
			if derr := m.deleter.Delete(ctx, blobPath); derr != nil {
				if !errors.Is(derr, ErrDenied) {
					res.Errors = append(res.Errors, fmt.Sprintf("blob %s: %v", b.sha256, derr))
				}
				continue
			}
		} else if !errors.Is(serr, os.ErrNotExist) {
			res.Errors = append(res.Errors, fmt.Sprintf("stat blob %s: %v", b.sha256, serr))
			continue
		}
		if diskSize == 0 && b.size > 0 {
			diskSize = uint64(b.size)
		}

		// Delete SQLite metadata row only if refs is STILL <= 0 (safe against concurrent AddRef).
		var deletedRow bool
		txErr := m.store.Tx(ctx, func(w *store.Writer) error {
			execRes, eerr := w.ExecContext(ctx, `
				DELETE FROM blob WHERE sha256 = ? AND refs <= 0 AND class <> ?`,
				b.sha256, blob.ClassSnapshot)
			if eerr != nil {
				return eerr
			}
			n, _ := execRes.RowsAffected()
			deletedRow = n > 0
			return nil
		})
		if txErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("delete blob row %s: %v", b.sha256, txErr))
			continue
		}
		if deletedRow {
			res.DeletedBlobs = append(res.DeletedBlobs, b.sha256)
			res.FreedBytes += diskSize
		}
	}
	return res
}

func blobClassRetention(class string, eff EffectivePolicy, grace time.Duration) time.Duration {
	var d time.Duration
	switch class {
	case blob.ClassLog:
		d = time.Duration(eff.BuildLogsFullDays) * 24 * time.Hour
	case blob.ClassArtifact:
		d = time.Duration(eff.NonReleaseArtifactsDays) * 24 * time.Hour
	case blob.ClassPreview:
		d = time.Duration(eff.PreviewAfterCloseDays) * 24 * time.Hour
	case blob.ClassDiagnostics:
		d = time.Duration(eff.ClientErrorsDays) * 24 * time.Hour
	case blob.ClassPatch:
		d = time.Duration(eff.NonReleaseArtifactsDays) * 24 * time.Hour
	default:
		// Attachments and other classes: wait grace period once unreferenced (refs == 0).
		d = grace
	}
	if d < grace {
		return grace
	}
	return d
}

func (m *Manager) loadLiveBlobRefs(ctx context.Context) map[string]bool {
	live := make(map[string]bool)
	if m.store == nil {
		return live
	}
	queries := []string{
		`SELECT log_blob FROM build_job WHERE log_blob IS NOT NULL AND log_blob <> ''`,
		`SELECT src_patch_blob FROM build_job WHERE src_patch_blob IS NOT NULL AND src_patch_blob <> ''`,
		`SELECT payload_blob FROM side_effect WHERE payload_blob IS NOT NULL AND payload_blob <> ''`,
		`SELECT blob FROM stage_document WHERE blob IS NOT NULL AND blob <> ''`,
		`SELECT tar_blob FROM stage_snapshot WHERE tar_blob IS NOT NULL AND tar_blob <> ''`,
	}
	_ = m.store.Read(ctx, func(rd *store.Reader) error {
		for _, q := range queries {
			rows, err := rd.QueryContext(ctx, q)
			if err != nil {
				continue
			}
			for rows.Next() {
				var sha string
				if rows.Scan(&sha) == nil && sha != "" {
					live[sha] = true
				}
			}
			_ = rows.Close()
		}
		return nil
	})
	return live
}

// RunRetentionSweep executes the v6 database retention sweeps (Master Plan 12.5, C21, Dev Plan §5.5):
//   - Deletes `client_error` rows older than `diagnostics.retention_days` (default 90d).
//   - Clears `message.text` (setting NULL, preserving row & counts) for messages older than
//     `privacy.prompt_retention_days` (default 180d).
//
// Never touches `audit`, `privacy_notice`, `privacy_ack`, `stage_snapshot`, or `stage_document`.
func (m *Manager) RunRetentionSweep(ctx context.Context) (RetentionSweepResult, error) {
	var res RetentionSweepResult
	if m.store == nil {
		return res, nil
	}
	ceDeleted, err := m.PruneClientErrors(ctx)
	if err != nil {
		return res, err
	}
	res.ClientErrorsDeleted = ceDeleted

	prRedacted, err := m.RedactExpiredPrompts(ctx)
	if err != nil {
		return res, err
	}
	res.PromptsRedacted = prRedacted
	return res, nil
}

// PruneClientErrors deletes `client_error` rows older than `diagnostics.retention_days`
// (Dev Plan §5.5: shortening from 90 to 7 deletes older rows at next run and no others).
func (m *Manager) PruneClientErrors(ctx context.Context) (int64, error) {
	if m.store == nil {
		return 0, nil
	}
	days := m.effectiveDiagnosticsRetentionDays(ctx)
	cutoffMs := m.now().UTC().AddDate(0, 0, -days).UnixMilli()
	var deleted int64
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		r, eerr := w.ExecContext(ctx, `DELETE FROM client_error WHERE created_at < ?`, cutoffMs)
		if eerr != nil {
			return fmt.Errorf("cleanup: prune client_error: %w", eerr)
		}
		n, _ := r.RowsAffected()
		deleted = n
		return nil
	})
	return deleted, err
}

// RedactExpiredPrompts clears `message.text` (keeping rows & counts) for messages older than
// `privacy.prompt_retention_days` (Master Plan 12.5, C21, R38).
func (m *Manager) RedactExpiredPrompts(ctx context.Context) (int64, error) {
	if m.store == nil {
		return 0, nil
	}
	days := m.effectivePromptRetentionDays(ctx)
	cutoffMs := m.now().UTC().AddDate(0, 0, -days).UnixMilli()
	var redacted int64
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		r, eerr := w.ExecContext(ctx, `
			UPDATE message SET text = NULL
			WHERE created_at IS NOT NULL AND created_at < ? AND text IS NOT NULL`, cutoffMs)
		if eerr != nil {
			return fmt.Errorf("cleanup: redact expired prompt text: %w", eerr)
		}
		n, _ := r.RowsAffected()
		redacted = n
		return nil
	})
	return redacted, err
}

func (m *Manager) effectiveDiagnosticsRetentionDays(ctx context.Context) int {
	if m.settings != nil {
		if d, err := m.settings.DiagnosticsRetentionDays(ctx); err == nil && d > 0 {
			return d
		}
	}
	return m.EffectivePolicy().ClientErrorsDays
}

func (m *Manager) effectivePromptRetentionDays(ctx context.Context) int {
	if m.settings != nil {
		if d, err := m.settings.PromptRetentionDays(ctx); err == nil && d > 0 {
			return d
		}
	}
	return m.EffectivePolicy().PromptTextDays
}
