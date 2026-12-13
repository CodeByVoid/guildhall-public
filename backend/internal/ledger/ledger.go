package ledger

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func (s *Service) bucketStartMs(at time.Time) int64 {
	if at.IsZero() {
		at = s.now()
	}
	ms := at.UTC().UnixMilli()
	bucketMs := int64(s.bucketMin) * 60 * 1000
	return (ms / bucketMs) * bucketMs
}

// RecordActivity implements stream.ActivitySink so stream.Hub can feed foreground ActivityPings
// directly into the usage ledger (Master Plan C2, C26, R38).
func (s *Service) RecordActivity(ctx context.Context, memberID, deviceID string, focused, hadInputLast5Min bool) error {
	_, err := s.RecordActivityPing(ctx, ActivityPingInput{
		MemberID:         memberID,
		DeviceID:         deviceID,
		Focused:          focused,
		HadInputLast5Min: hadInputLast5Min,
		At:               s.now(),
	})
	return err
}

// RecordActivityPing ingests one foreground ActivityPing heartbeat (Master Plan 16.3, C26, Q17, WP-127).
//
// Rules:
//   - On a fresh hub, `privacy.active_time.enabled` is true by default (Q17) and active buckets ARE stored.
//   - When `privacy.active_time.enabled` is false, stores ZERO rows and returns nil error with CountsOnly=true.
//   - When a published privacy_notice exists, requires a privacy_ack row for that version (C26);
//     if missing, stores ZERO active rows and returns nil error.
//   - Only foreground focused windows with input in the last 5 minutes count as active (R38).
func (s *Service) RecordActivityPing(ctx context.Context, in ActivityPingInput) (ActivityPingResult, error) {
	memberID := strings.TrimSpace(in.MemberID)
	if memberID == "" {
		return ActivityPingResult{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	if !in.Focused || !in.HadInputLast5Min {
		return ActivityPingResult{Stored: false, Reason: "not_active"}, nil
	}

	enabled, err := settings.Get[bool](ctx, s.settings, settings.KeyActiveTimeEnabled)
	if err != nil {
		return ActivityPingResult{}, fmt.Errorf("ledger: read %s: %w", settings.KeyActiveTimeEnabled, err)
	}
	if !enabled {
		return ActivityPingResult{
			Stored:     false,
			CountsOnly: true,
			Reason:     "disabled_by_setting",
		}, nil
	}

	acked, err := s.isPrivacyAckSatisfied(ctx, memberID)
	if err != nil {
		return ActivityPingResult{}, fmt.Errorf("ledger: check privacy_ack: %w", err)
	}
	if !acked {
		return ActivityPingResult{
			Stored: false,
			Reason: "privacy_ack_required",
		}, nil
	}

	bStart := s.bucketStartMs(in.At)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO ledger_bucket (member_id, bucket_start, active, prompts, turns)
			VALUES (?, ?, 1, 0, 0)
			ON CONFLICT(member_id, bucket_start) DO UPDATE SET active = 1`,
			memberID, bStart,
		)
		return err
	})
	if err != nil {
		return ActivityPingResult{}, fmt.Errorf("ledger: record activity ping: %w", err)
	}
	if s.metrics != nil {
		s.metrics.IncBucketsWritten()
	}
	return ActivityPingResult{
		Stored:      true,
		CountsOnly:  false,
		BucketStart: bStart,
	}, nil
}

// RecordPrompt increments the member's prompt count in the 5-minute bucket (always recorded,
// regardless of `privacy.active_time.enabled`, Master Plan 16.3, C26).
// When active time is enabled and privacy notice is acknowledged, also marks the bucket active.
func (s *Service) RecordPrompt(ctx context.Context, memberID string, at time.Time) error {
	return s.recordBucketCount(ctx, memberID, at, 1, 0)
}

// RecordTurn increments the member's turn count in the 5-minute bucket (always recorded).
func (s *Service) RecordTurn(ctx context.Context, memberID string, at time.Time) error {
	return s.recordBucketCount(ctx, memberID, at, 0, 1)
}

func (s *Service) recordBucketCount(ctx context.Context, memberID string, at time.Time, deltaPrompts, deltaTurns int) error {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return newError(ErrInvalidArgument, "member_id is required", nil)
	}
	activeFlag := 0
	enabled, err := settings.Get[bool](ctx, s.settings, settings.KeyActiveTimeEnabled)
	if err != nil {
		return fmt.Errorf("ledger: read %s: %w", settings.KeyActiveTimeEnabled, err)
	}
	if enabled {
		acked, aerr := s.isPrivacyAckSatisfied(ctx, memberID)
		if aerr != nil {
			return fmt.Errorf("ledger: check privacy_ack: %w", aerr)
		}
		if acked {
			activeFlag = 1
		}
	}

	bStart := s.bucketStartMs(at)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// Note: when activeFlag == 0, `MAX(COALESCE(active, 0), 0)` preserves any historical active=1
		// from before an admin turned active-time tracking off (Master Plan C26).
		_, err := w.ExecContext(ctx, `
			INSERT INTO ledger_bucket (member_id, bucket_start, active, prompts, turns)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(member_id, bucket_start) DO UPDATE SET
				active  = MAX(COALESCE(ledger_bucket.active, 0), excluded.active),
				prompts = COALESCE(ledger_bucket.prompts, 0) + excluded.prompts,
				turns   = COALESCE(ledger_bucket.turns, 0) + excluded.turns`,
			memberID, bStart, activeFlag, deltaPrompts, deltaTurns,
		)
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: record bucket counts: %w", err)
	}
	if s.metrics != nil {
		s.metrics.IncBucketsWritten()
	}
	return nil
}

// RecordUsage records one token & cost metering row in table `usage` (always recorded regardless of budgets or active time).
func (s *Service) RecordUsage(ctx context.Context, in UsageInput) (string, error) {
	if in.TokensIn < 0 || in.TokensOut < 0 || in.CostMicro < 0 {
		return "", newError(ErrInvalidArgument, "usage tokens and cost must be non-negative", nil)
	}
	at := in.At
	if at.IsZero() {
		at = s.now()
	}
	id := s.newPrefixedULID("usg_", at)
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO usage (id, turn_id, run_id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id,
			nullIfEmpty(in.TurnID),
			nullIfEmpty(in.RunID),
			nullIfEmpty(in.OrgID),
			nullIfEmpty(in.ProviderAccountID),
			nullIfEmpty(in.Model),
			in.TokensIn,
			in.TokensOut,
			in.CostMicro,
			at.UTC().UnixMilli(),
		)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("ledger: insert usage: %w", err)
	}
	return id, nil
}

// RecordCloudRunnerUsage records cloud runner minutes (and optional cost estimate) into `usage`
// with model `cloud_minutes:<runner_id>` (Master Plan C26, R42).
func (s *Service) RecordCloudRunnerUsage(ctx context.Context, in CloudRunnerUsageInput) (string, error) {
	if strings.TrimSpace(in.RunnerID) == "" || in.Minutes < 0 {
		return "", newError(ErrInvalidArgument, "runner_id and non-negative minutes are required", nil)
	}
	var costMicro int64
	if in.CostRatePerMinMicro != nil && *in.CostRatePerMinMicro > 0 {
		costMicro = in.Minutes * (*in.CostRatePerMinMicro)
	}
	return s.RecordUsage(ctx, UsageInput{
		RunID:     in.JobID,
		OrgID:     in.OrgID,
		Model:     "cloud_minutes:" + strings.TrimSpace(in.RunnerID),
		TokensIn:  in.Minutes, // minutes carried in tokens_in for cloud_minutes rows
		TokensOut: 0,
		CostMicro: costMicro,
		At:        in.At,
	})
}

// GetUsageCounts aggregates always-on counts (runs, turns, prompts, commits, PRs, builds, tokens/cost)
// and active time (reported as 0 in counts-only mode when `privacy.active_time.enabled` is false).
func (s *Service) GetUsageCounts(ctx context.Context, filter UsageCountsFilter) (UsageCounts, error) {
	activeEnabled, err := settings.Get[bool](ctx, s.settings, settings.KeyActiveTimeEnabled)
	if err != nil {
		return UsageCounts{}, fmt.Errorf("ledger: read %s: %w", settings.KeyActiveTimeEnabled, err)
	}
	out := UsageCounts{
		ActiveTimeEnabled: activeEnabled,
		CountsOnly:        !activeEnabled,
	}

	err = s.store.Read(ctx, func(r *store.Reader) error {
		// 1. ledger_bucket (prompts, turns, active buckets)
		bq := `SELECT COALESCE(SUM(CASE WHEN lb.active > 0 THEN 1 ELSE 0 END), 0),
		              COALESCE(SUM(COALESCE(lb.prompts, 0)), 0),
		              COALESCE(SUM(COALESCE(lb.turns, 0)), 0)
		       FROM ledger_bucket lb`
		var bArgs []any
		if filter.ProjectID != "" {
			bq += ` INNER JOIN project_member pm ON pm.member_id = lb.member_id AND pm.project_id = ?`
			bArgs = append(bArgs, filter.ProjectID)
		}
		bq += ` WHERE 1=1`
		if filter.MemberID != "" {
			bq += ` AND lb.member_id = ?`
			bArgs = append(bArgs, filter.MemberID)
		}
		if filter.FromMs != nil {
			bq += ` AND lb.bucket_start >= ?`
			bArgs = append(bArgs, *filter.FromMs)
		}
		if filter.ToMs != nil {
			bq += ` AND lb.bucket_start <= ?`
			bArgs = append(bArgs, *filter.ToMs)
		}
		var activeBuckets int64
		if err := r.QueryRowContext(ctx, bq, bArgs...).Scan(&activeBuckets, &out.Prompts, &out.Turns); err != nil {
			return err
		}
		if activeEnabled {
			out.ActiveMinutes = activeBuckets * int64(s.bucketMin)
		}

		// 2. runs
		rq := `SELECT COUNT(*) FROM run WHERE 1=1`
		var rArgs []any
		if filter.MemberID != "" {
			rq += ` AND initiator_id = ?`
			rArgs = append(rArgs, filter.MemberID)
		}
		if filter.ProjectID != "" {
			rq += ` AND (ref_id = ? OR ref_id LIKE ?)`
			rArgs = append(rArgs, filter.ProjectID, filter.ProjectID+":%")
		}
		if filter.FromMs != nil {
			rq += ` AND started_at >= ?`
			rArgs = append(rArgs, *filter.FromMs)
		}
		if filter.ToMs != nil {
			rq += ` AND started_at <= ?`
			rArgs = append(rArgs, *filter.ToMs)
		}
		if err := r.QueryRowContext(ctx, rq, rArgs...).Scan(&out.Runs); err != nil {
			return err
		}

		// 3. commits
		cq := `SELECT COUNT(*) FROM commit_record cr`
		var cArgs []any
		if filter.ProjectID != "" {
			cq += ` INNER JOIN repository repo ON repo.id = cr.repository_id AND repo.project_id = ?`
			cArgs = append(cArgs, filter.ProjectID)
		}
		cq += ` WHERE 1=1`
		if filter.MemberID != "" {
			cq += ` AND cr.initiator_id = ?`
			cArgs = append(cArgs, filter.MemberID)
		}
		if filter.FromMs != nil {
			cq += ` AND cr.pushed_at >= ?`
			cArgs = append(cArgs, *filter.FromMs)
		}
		if filter.ToMs != nil {
			cq += ` AND cr.pushed_at <= ?`
			cArgs = append(cArgs, *filter.ToMs)
		}
		if err := r.QueryRowContext(ctx, cq, cArgs...).Scan(&out.Commits); err != nil {
			return err
		}

		// 4. PRs
		pq := `SELECT COUNT(*) FROM pr_record pr`
		var pArgs []any
		if filter.ProjectID != "" {
			pq += ` INNER JOIN repository repo ON repo.id = pr.repository_id AND repo.project_id = ?`
			pArgs = append(pArgs, filter.ProjectID)
		}
		pq += ` WHERE 1=1`
		if filter.MemberID != "" {
			pq += ` AND pr.initiator_ids LIKE ?`
			pArgs = append(pArgs, "%"+filter.MemberID+"%")
		}
		if err := r.QueryRowContext(ctx, pq, pArgs...).Scan(&out.PRs); err != nil {
			return err
		}

		// 5. builds
		jq := `SELECT COUNT(*) FROM build_job WHERE 1=1`
		var jArgs []any
		if filter.MemberID != "" {
			jq += ` AND initiator_id = ?`
			jArgs = append(jArgs, filter.MemberID)
		}
		if filter.ProjectID != "" {
			jq += ` AND project_id = ?`
			jArgs = append(jArgs, filter.ProjectID)
		}
		if filter.FromMs != nil {
			jq += ` AND enqueued_at >= ?`
			jArgs = append(jArgs, *filter.FromMs)
		}
		if filter.ToMs != nil {
			jq += ` AND enqueued_at <= ?`
			jArgs = append(jArgs, *filter.ToMs)
		}
		if err := r.QueryRowContext(ctx, jq, jArgs...).Scan(&out.Builds); err != nil {
			return err
		}

		// 6. usage (tokens & cost)
		uq := `SELECT COALESCE(SUM(COALESCE(u.tokens_in, 0)), 0),
		              COALESCE(SUM(COALESCE(u.tokens_out, 0)), 0),
		              COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
		       FROM usage u`
		var uArgs []any
		if filter.MemberID != "" || filter.ProjectID != "" {
			uq += ` LEFT JOIN turn t ON t.id = u.turn_id LEFT JOIN thread th ON th.id = t.thread_id LEFT JOIN run rn ON rn.id = u.run_id`
		}
		uq += ` WHERE 1=1`
		if filter.OrgID != "" {
			uq += ` AND u.org_id = ?`
			uArgs = append(uArgs, filter.OrgID)
		}
		if filter.MemberID != "" {
			uq += ` AND (t.initiator_id = ? OR rn.initiator_id = ?)`
			uArgs = append(uArgs, filter.MemberID, filter.MemberID)
		}
		if filter.ProjectID != "" {
			uq += ` AND th.project_id = ?`
			uArgs = append(uArgs, filter.ProjectID)
		}
		if filter.FromMs != nil {
			uq += ` AND u.at >= ?`
			uArgs = append(uArgs, *filter.FromMs)
		}
		if filter.ToMs != nil {
			uq += ` AND u.at <= ?`
			uArgs = append(uArgs, *filter.ToMs)
		}
		return r.QueryRowContext(ctx, uq, uArgs...).Scan(&out.TokensIn, &out.TokensOut, &out.CostMicro)
	})
	if err != nil {
		return UsageCounts{}, fmt.Errorf("ledger: get usage counts: %w", err)
	}
	return out, nil
}

// GetMyLedger returns the caller's own daily usage & active-time ledger (LedgerService.GetMyLedger).
// When `privacy.active_time.enabled` is false, reports CountsOnly=true and zero active minutes
// while preserving historical rows in SQLite.
func (s *Service) GetMyLedger(ctx context.Context, memberID string, fromMs, toMs *int64) (MemberLedgerReport, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return MemberLedgerReport{}, newError(ErrUnauthenticated, "member_id is required", nil)
	}
	activeEnabled, err := settings.Get[bool](ctx, s.settings, settings.KeyActiveTimeEnabled)
	if err != nil {
		return MemberLedgerReport{}, fmt.Errorf("ledger: read %s: %w", settings.KeyActiveTimeEnabled, err)
	}

	var rep MemberLedgerReport
	err = s.store.Read(ctx, func(r *store.Reader) error {
		var name string
		qerr := r.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, memberID).Scan(&name)
		if errors.Is(qerr, sql.ErrNoRows) {
			name = memberID
		} else if qerr != nil {
			return qerr
		}
		var lerr error
		rep, lerr = s.buildMemberLedgerRead(ctx, r, memberID, name, activeEnabled, fromMs, toMs)
		return lerr
	})
	if err != nil {
		return MemberLedgerReport{}, fmt.Errorf("ledger: get my ledger for %s: %w", memberID, err)
	}
	return rep, nil
}

// GetTeamLedger returns the team ledger (LedgerService.GetTeamLedger).
// Role-gated: executive/admin/super_admin see the whole team; lead sees their project; dept_lead sees their department.
func (s *Service) GetTeamLedger(ctx context.Context, in TeamLedgerInput) (TeamLedgerReport, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return TeamLedgerReport{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	grants, err := s.resolveGrants(ctx, actorID, in.Roles)
	if err != nil {
		return TeamLedgerReport{}, fmt.Errorf("ledger: resolve roles for %s: %w", actorID, err)
	}
	if err := authorizeTeamLedger(grants, in.ProjectID, in.DepartmentID); err != nil {
		return TeamLedgerReport{}, err
	}

	activeEnabled, err := settings.Get[bool](ctx, s.settings, settings.KeyActiveTimeEnabled)
	if err != nil {
		return TeamLedgerReport{}, fmt.Errorf("ledger: read %s: %w", settings.KeyActiveTimeEnabled, err)
	}

	out := TeamLedgerReport{
		ActiveTimeEnabled: activeEnabled,
		CountsOnly:        !activeEnabled,
	}

	err = s.store.Read(ctx, func(r *store.Reader) error {
		type memRow struct{ id, name string }
		q := `SELECT DISTINCT m.id, m.name FROM member m`
		var args []any
		if in.ProjectID != "" {
			q += ` INNER JOIN project_member pm ON pm.member_id = m.id AND pm.project_id = ?`
			args = append(args, in.ProjectID)
		}
		q += ` WHERE 1=1`
		if in.DepartmentID != "" {
			q += ` AND m.department_id = ?`
			args = append(args, in.DepartmentID)
		}
		q += ` ORDER BY m.id ASC`

		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		var members []memRow
		for rows.Next() {
			var m memRow
			if err := rows.Scan(&m.id, &m.name); err != nil {
				_ = rows.Close()
				return err
			}
			members = append(members, m)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, m := range members {
			rep, err := s.buildMemberLedgerRead(ctx, r, m.id, m.name, activeEnabled, in.FromMs, in.ToMs)
			if err != nil {
				return err
			}
			out.Members = append(out.Members, rep)
		}
		return nil
	})
	if err != nil {
		return TeamLedgerReport{}, fmt.Errorf("ledger: get team ledger: %w", err)
	}
	return out, nil
}

func authorizeTeamLedger(grants []identity.RoleGrant, projectID, departmentID string) error {
	if grantsSatisfy(grants, identity.ScopeAll, identity.RoleAdmin, identity.RoleExecutive) {
		return nil
	}
	if projectID != "" && grantsSatisfy(grants, "project:"+projectID, identity.RoleLead) {
		return nil
	}
	if departmentID != "" && grantsSatisfy(grants, "department:"+departmentID, identity.RoleDeptLead) {
		return nil
	}
	return newError(ErrRoleDenied, "team ledger requires lead, dept_lead, executive, or admin role", nil)
}

func (s *Service) buildMemberLedgerRead(
	ctx context.Context,
	r *store.Reader,
	memberID, memberName string,
	activeEnabled bool,
	fromMs, toMs *int64,
) (MemberLedgerReport, error) {
	byDay := make(map[string]*LedgerDay)
	getDay := func(day string) *LedgerDay {
		d, ok := byDay[day]
		if !ok {
			d = &LedgerDay{Date: day}
			byDay[day] = d
		}
		return d
	}

	// 1. ledger_bucket rows
	bq := `SELECT bucket_start, COALESCE(active, 0), COALESCE(prompts, 0), COALESCE(turns, 0)
	       FROM ledger_bucket WHERE member_id = ?`
	bArgs := []any{memberID}
	if fromMs != nil {
		bq += ` AND bucket_start >= ?`
		bArgs = append(bArgs, *fromMs)
	}
	if toMs != nil {
		bq += ` AND bucket_start <= ?`
		bArgs = append(bArgs, *toMs)
	}
	rows, err := r.QueryContext(ctx, bq, bArgs...)
	if err != nil {
		return MemberLedgerReport{}, err
	}
	for rows.Next() {
		var bStart int64
		var active, prompts, turns int
		if err := rows.Scan(&bStart, &active, &prompts, &turns); err != nil {
			_ = rows.Close()
			return MemberLedgerReport{}, err
		}
		day := time.UnixMilli(bStart).UTC().Format("2006-01-02")
		d := getDay(day)
		if activeEnabled && active > 0 {
			d.ActiveMinutes += int32(s.bucketMin) //nolint:gosec // bounded daily minutes
		}
		d.Prompts += int32(prompts) //nolint:gosec // bounded daily counts
		d.Turns += int32(turns)     //nolint:gosec // bounded daily counts
	}
	if err := rows.Close(); err != nil {
		return MemberLedgerReport{}, err
	}
	if err := rows.Err(); err != nil {
		return MemberLedgerReport{}, err
	}

	// 2. usage rows attributed to this member via turn or run initiator
	uq := `SELECT u.at, COALESCE(u.tokens_in, 0), COALESCE(u.tokens_out, 0), COALESCE(u.cost_micro, 0)
	       FROM usage u
	       LEFT JOIN turn t ON t.id = u.turn_id
	       LEFT JOIN run rn ON rn.id = u.run_id
	       WHERE (t.initiator_id = ? OR rn.initiator_id = ?)`
	uArgs := []any{memberID, memberID}
	if fromMs != nil {
		uq += ` AND u.at >= ?`
		uArgs = append(uArgs, *fromMs)
	}
	if toMs != nil {
		uq += ` AND u.at <= ?`
		uArgs = append(uArgs, *toMs)
	}
	uRows, err := r.QueryContext(ctx, uq, uArgs...)
	if err != nil {
		return MemberLedgerReport{}, err
	}
	for uRows.Next() {
		var atMs, tIn, tOut, cost int64
		if err := uRows.Scan(&atMs, &tIn, &tOut, &cost); err != nil {
			_ = uRows.Close()
			return MemberLedgerReport{}, err
		}
		day := time.UnixMilli(atMs).UTC().Format("2006-01-02")
		d := getDay(day)
		d.TokensIn += tIn
		d.TokensOut += tOut
		d.CostMicro += cost
	}
	if err := uRows.Close(); err != nil {
		return MemberLedgerReport{}, err
	}
	if err := uRows.Err(); err != nil {
		return MemberLedgerReport{}, err
	}

	dates := make([]string, 0, len(byDay))
	for k := range byDay {
		dates = append(dates, k)
	}
	sort.Strings(dates)

	rep := MemberLedgerReport{
		MemberID:          memberID,
		MemberName:        memberName,
		ActiveTimeEnabled: activeEnabled,
		CountsOnly:        !activeEnabled,
		Days:              make([]LedgerDay, 0, len(dates)),
	}
	for _, date := range dates {
		d := *byDay[date]
		rep.Days = append(rep.Days, d)
		rep.TotalActiveMinutes += d.ActiveMinutes
		rep.TotalPrompts += d.Prompts
		rep.TotalTurns += d.Turns
		rep.TotalTokensIn += d.TokensIn
		rep.TotalTokensOut += d.TokensOut
		rep.TotalCostMicro += d.CostMicro
	}
	return rep, nil
}

// ExportLedger exports the team ledger as RFC 4180 CSV (admin/super_admin only), writes the CSV
// to the content-addressed blob store when configured, and records a `ledger.exported` audit row.
func (s *Service) ExportLedger(ctx context.Context, in ExportLedgerInput) (ExportLedgerResult, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return ExportLedgerResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	grants, err := s.resolveGrants(ctx, actorID, in.Roles)
	if err != nil {
		return ExportLedgerResult{}, fmt.Errorf("ledger: resolve roles for %s: %w", actorID, err)
	}
	if !grantsSatisfy(grants, identity.ScopeAll, identity.RoleAdmin) {
		return ExportLedgerResult{}, newError(ErrRoleDenied, "exporting the ledger requires admin role", nil)
	}

	team, err := s.GetTeamLedger(ctx, TeamLedgerInput{
		ActorID: actorID,
		Roles:   grants,
		FromMs:  in.FromMs,
		ToMs:    in.ToMs,
	})
	if err != nil {
		return ExportLedgerResult{}, err
	}

	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	if err := cw.Write([]string{
		"member_id", "member_name", "date", "active_minutes", "prompts", "turns", "tokens_in", "tokens_out", "cost_micro",
	}); err != nil {
		return ExportLedgerResult{}, fmt.Errorf("ledger: write csv header: %w", err)
	}
	rowCount := 0
	for _, m := range team.Members {
		for _, d := range m.Days {
			if err := cw.Write([]string{
				m.MemberID,
				m.MemberName,
				d.Date,
				strconv.FormatInt(int64(d.ActiveMinutes), 10),
				strconv.FormatInt(int64(d.Prompts), 10),
				strconv.FormatInt(int64(d.Turns), 10),
				strconv.FormatInt(d.TokensIn, 10),
				strconv.FormatInt(d.TokensOut, 10),
				strconv.FormatInt(d.CostMicro, 10),
			}); err != nil {
				return ExportLedgerResult{}, fmt.Errorf("ledger: write csv row: %w", err)
			}
			rowCount++
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return ExportLedgerResult{}, fmt.Errorf("ledger: flush csv: %w", err)
	}

	csvBytes := buf.Bytes()
	fileName := fmt.Sprintf("ledger-export-%s.csv", s.now().UTC().Format("2006-01-02"))
	var blobRef *v1.BlobRef
	if s.blobs != nil {
		meta, err := s.blobs.Put(ctx, bytes.NewReader(csvBytes), blob.PutOptions{
			Class: blob.ClassArtifact,
		})
		if err != nil {
			return ExportLedgerResult{}, fmt.Errorf("ledger: store export csv blob: %w", err)
		}
		blobRef = &v1.BlobRef{
			Sha256:      meta.SHA256,
			SizeBytes:   meta.Size,
			ContentType: "text/csv",
			Name:        fileName,
		}
	}

	if s.audit != nil {
		if err := s.store.Tx(ctx, func(w *store.Writer) error {
			details := map[string]any{
				"row_count":   rowCount,
				"counts_only": team.CountsOnly,
			}
			if in.FromMs != nil {
				details["from_ms"] = *in.FromMs
			}
			if in.ToMs != nil {
				details["to_ms"] = *in.ToMs
			}
			if blobRef != nil {
				details["blob_sha256"] = blobRef.GetSha256()
			}
			return s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:   actorID,
				Action:  "ledger.exported",
				Target:  "ledger",
				Details: details,
			})
		}); err != nil {
			return ExportLedgerResult{}, fmt.Errorf("ledger: audit export: %w", err)
		}
	}

	return ExportLedgerResult{
		CSV:        csvBytes,
		BlobRef:    blobRef,
		RowCount:   rowCount,
		CountsOnly: team.CountsOnly,
	}, nil
}

// CountPromptRetentionCandidates returns how many stored messages with non-null prompt text
// are older than retentionDays (Master Plan C26: preview before shortening retention in P19).
func (s *Service) CountPromptRetentionCandidates(ctx context.Context, retentionDays int) (int64, error) {
	if retentionDays < settings.MinPromptRetentionDays || retentionDays > settings.MaxPromptRetentionDays {
		return 0, newError(ErrInvalidArgument, fmt.Sprintf("retention_days must be in range %d..%d", settings.MinPromptRetentionDays, settings.MaxPromptRetentionDays), nil)
	}
	cutoffMs := s.now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour).UnixMilli()
	var count int64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM message WHERE created_at < ? AND text IS NOT NULL`,
			cutoffMs,
		).Scan(&count)
	})
	if err != nil {
		return 0, fmt.Errorf("ledger: count prompt retention candidates: %w", err)
	}
	return count, nil
}

// SweepPromptRetention enforces `privacy.prompt_retention_days` (default 180, editable 30..730;
// Master Plan 16.3, C26, WP-127 step 2): nulls `message.text` older than the configured cutoff
// while preserving message metadata rows and all `ledger_bucket` counts, and records an audit row.
func (s *Service) SweepPromptRetention(ctx context.Context) (PromptRetentionResult, error) {
	days, err := settings.Get[int](ctx, s.settings, settings.KeyPromptRetentionDays)
	if err != nil {
		return PromptRetentionResult{}, fmt.Errorf("ledger: read %s: %w", settings.KeyPromptRetentionDays, err)
	}
	cutoffMs := s.now().UTC().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()

	var affected int64
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx,
			`UPDATE message SET text = NULL WHERE created_at < ? AND text IS NOT NULL`,
			cutoffMs,
		)
		if err != nil {
			return fmt.Errorf("ledger: redact expired prompt text: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		affected = n

		if s.audit != nil {
			if err := s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  "system",
				Action: "retention.prompt_swept",
				Target: settings.KeyPromptRetentionDays,
				Details: map[string]any{
					"retention_days": days,
					"cutoff_ms":      cutoffMs,
					"rows_redacted":  affected,
				},
			}); err != nil {
				return fmt.Errorf("ledger: audit retention.prompt_swept: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return PromptRetentionResult{}, err
	}
	return PromptRetentionResult{
		RetentionDays: days,
		CutoffMs:      cutoffMs,
		RowsRedacted:  affected,
	}, nil
}

func nullIfEmpty(s string) any {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return s
}
