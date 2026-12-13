package hubstatus

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// StoreSources bundles read-only SQLite implementations of hubstatus ports.
// It strictly honors Dev Plan §1 boundaries: it never reads `hub_setting` or `role_grant`,
// never writes to `alert`, and never queries private thread messages or secret values.
type StoreSources struct {
	Store         *store.Store
	Now           func() time.Time
	AdminsGroupID string
}

func (s *StoreSources) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// AlertCounts implements AlertsSource by reading aggregate counts of unresolved rows in `alert`.
func (s *StoreSources) AlertCounts(ctx context.Context) AlertCountsSnapshot {
	if s == nil || s.Store == nil {
		return AlertCountsSnapshot{}
	}
	var out AlertCountsSnapshot
	_ = s.Store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT severity, acked_at
			FROM alert
			WHERE resolved_at IS NULL`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				sev     string
				ackedAt sql.NullInt64
			)
			if err := rows.Scan(&sev, &ackedAt); err != nil {
				return err
			}
			out.Open++
			if !ackedAt.Valid {
				out.Unacknowledged++
			}
			switch sev {
			case "critical":
				out.Critical++
			case "warning":
				out.Warning++
			case "info":
				out.Info++
			}
		}
		return rows.Err()
	})
	return out
}

// OnDutySnapshot implements OnDutySource by reading the active roster and current primary/backup slots.
func (s *StoreSources) OnDutySnapshot(ctx context.Context) OnDutySnapshot {
	out := OnDutySnapshot{
		RosterState: RosterStateNone,
	}
	if s == nil {
		return out
	}
	out.AdminsGroupID = s.AdminsGroupID
	if s.Store == nil {
		return out
	}
	nowMs := s.now().UTC().UnixMilli()
	_ = s.Store.Read(ctx, func(r *store.Reader) error {
		var rosterID string
		err := r.QueryRowContext(ctx, `
			SELECT id FROM on_duty_roster
			WHERE enabled = 1
			ORDER BY updated_at DESC, id ASC
			LIMIT 1`).Scan(&rosterID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out.RosterConfigured = true
		out.RosterState = RosterStateGap

		rows, err := r.QueryContext(ctx, `
			SELECT sl.kind, sl.member_id, m.name, m.feishu_open_id, sl.ends_at
			FROM on_duty_slot sl
			JOIN member m ON m.id = sl.member_id
			WHERE sl.roster_id = ?
			  AND sl.starts_at <= ?
			  AND sl.ends_at > ?
			  AND m.status = 'active'
			ORDER BY sl.starts_at ASC`,
			rosterID, nowMs, nowMs)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				kind, memberID, name, openID string
				endsAt                       int64
			)
			if err := rows.Scan(&kind, &memberID, &name, &openID, &endsAt); err != nil {
				return err
			}
			p := &OnDutyPerson{
				MemberID:     memberID,
				Name:         name,
				FeishuOpenID: openID,
				Until:        endsAt,
			}
			switch kind {
			case "primary":
				if out.Primary == nil {
					out.Primary = p
					out.RosterState = RosterStateOK
				}
			case "backup":
				if out.Backup == nil {
					out.Backup = p
				}
			}
		}
		return rows.Err()
	})
	return out
}

// QueueSnapshot implements QueueSource by reading live build_job and build_nodes statistics.
func (s *StoreSources) QueueSnapshot(ctx context.Context) QueueSnapshot {
	if s == nil || s.Store == nil {
		return QueueSnapshot{}
	}
	var out QueueSnapshot
	cutoffMs := s.now().UTC().Add(-24 * time.Hour).UnixMilli()
	_ = s.Store.Read(ctx, func(r *store.Reader) error {
		// Active queued & running jobs.
		rows, err := r.QueryContext(ctx, `
			SELECT id, state, COALESCE(route, '')
			FROM build_job
			WHERE state IN ('Queued', 'Held', 'Preparing', 'Running')
			ORDER BY enqueued_at ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, state, route string
			if err := rows.Scan(&id, &state, &route); err != nil {
				return err
			}
			switch state {
			case "Preparing", "Running":
				out.RunningCount++
				if out.RunningJobID == "" {
					out.RunningJobID = id
					out.RunningRoute = route
				}
			case "Queued", "Held":
				out.QueuedCount++
				if route == "window" {
					out.HeavyJobsWaiting++
				}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Queue wait p50/p95 over the last 24 h.
		wRows, err := r.QueryContext(ctx, `
			SELECT started_at - enqueued_at
			FROM build_job
			WHERE started_at IS NOT NULL
			  AND started_at >= enqueued_at
			  AND enqueued_at >= ?`,
			cutoffMs)
		if err != nil {
			return err
		}
		defer func() { _ = wRows.Close() }()
		var waits []int64
		for wRows.Next() {
			var w int64
			if err := wRows.Scan(&w); err != nil {
				return err
			}
			waits = append(waits, w)
		}
		if err := wRows.Err(); err != nil {
			return err
		}
		if len(waits) > 0 {
			slices.Sort(waits)
			out.P50WaitMs = percentileInt64(waits, 0.50)
			out.P95WaitMs = percentileInt64(waits, 0.95)
		}

		// Build node counts.
		nRows, err := r.QueryContext(ctx, `SELECT state FROM build_nodes WHERE state <> 'revoked'`)
		if err != nil {
			return err
		}
		defer func() { _ = nRows.Close() }()
		for nRows.Next() {
			var st string
			if err := nRows.Scan(&st); err != nil {
				return err
			}
			out.NodesTotal++
			if st == "online" || st == "draining" {
				out.NodesOnline++
			}
		}
		return nRows.Err()
	})
	return out
}

// MemberImpact implements MemberImpactSource by inspecting waiting turns and queued jobs for memberID.
func (s *StoreSources) MemberImpact(ctx context.Context, memberID string) (MemberImpact, error) {
	if s == nil || s.Store == nil || memberID == "" {
		return MemberImpact{}, nil
	}
	var out MemberImpact
	err := s.Store.Read(ctx, func(r *store.Reader) error {
		// Waiting turns initiated by memberID.
		tRows, err := r.QueryContext(ctx, `
			SELECT COALESCE(backend, ''), COALESCE(end_reason, '')
			FROM turn
			WHERE initiator_id = ?
			  AND state IN ('Pending', 'Waiting')`,
			memberID)
		if err != nil {
			return err
		}
		defer func() { _ = tRows.Close() }()
		for tRows.Next() {
			var backend, reason string
			if err := tRows.Scan(&backend, &reason); err != nil {
				return err
			}
			if backend != "" && backend != "hermes" {
				out.HasWaitingCodingTurn = true
			}
			if reason == "memory_guard" {
				out.HasMemoryWaitingTurn = true
			}
		}
		if err := tRows.Err(); err != nil {
			return err
		}

		// Queued build jobs initiated by memberID.
		jRows, err := r.QueryContext(ctx, `
			SELECT COALESCE(resource_class, ''), COALESCE(route, ''), COALESCE(wait_reason, '')
			FROM build_job
			WHERE initiator_id = ?
			  AND state IN ('Queued', 'Held')`,
			memberID)
		if err != nil {
			return err
		}
		defer func() { _ = jRows.Close() }()
		for jRows.Next() {
			var class, route, waitReason string
			if err := jRows.Scan(&class, &route, &waitReason); err != nil {
				return err
			}
			out.HasQueuedBuildJob = true
			if class == "heavy" || route == "window" || waitReason == "heavy_window" {
				out.HasQueuedHeavyJob = true
			}
			if waitReason == "memory_guard" {
				out.HasMemoryWaitingTurn = true
			}
		}
		return jRows.Err()
	})
	return out, err
}

// HubOwner implements LocalAdminDiagnosticsSource by reading the single hub_owner row.
func (s *StoreSources) HubOwner(ctx context.Context) (LocalAdminOwnerInfo, error) {
	if s == nil || s.Store == nil {
		return LocalAdminOwnerInfo{}, nil
	}
	var out LocalAdminOwnerInfo
	err := s.Store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `
			SELECT o.member_id, m.name, o.since
			FROM hub_owner o
			JOIN member m ON m.id = o.member_id
			WHERE o.id = 1`).Scan(&out.MemberID, &out.Name, &out.Since)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return out, err
}

// OpenAlerts implements LocalAdminDiagnosticsSource by listing unresolved alert summaries.
func (s *StoreSources) OpenAlerts(ctx context.Context, limit int) ([]LocalAdminAlertSummary, error) {
	if s == nil || s.Store == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 25
	}
	var out []LocalAdminAlertSummary
	err := s.Store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, kind, severity, source, COALESCE(subject_ref, ''), count, acked_at, created_at, last_seen_at
			FROM alert
			WHERE resolved_at IS NULL
			ORDER BY CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END, created_at DESC
			LIMIT ?`,
			limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				a       LocalAdminAlertSummary
				ackedAt sql.NullInt64
			)
			if err := rows.Scan(&a.ID, &a.Kind, &a.Severity, &a.Source, &a.SubjectRef, &a.Count, &ackedAt, &a.CreatedAt, &a.LastSeenAt); err != nil {
				return err
			}
			a.Acked = ackedAt.Valid
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

func percentileInt64(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
