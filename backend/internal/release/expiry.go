package release

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Expiry threshold level identifiers persisted in `credential_expiries.notified_levels` (WP-122).
const (
	LevelT30     = "-30"
	LevelT14     = "-14"
	LevelT7      = "-7"
	LevelT1      = "-1"
	LevelExpired = "expired"
)

// WindowsExpiryInfo reports V6 informational Windows signing state for P19 & weekly reports.
type WindowsExpiryInfo struct {
	Provider      string         `json:"provider"`
	Informational bool           `json:"informational"`
	Level         v1.ExpiryLevel `json:"level"`
	MessageKey    string         `json:"message_key"`
	MessageEN     string         `json:"message_en"`
	MessageZH     string         `json:"message_zh"`
	TestCertUntil *time.Time     `json:"test_cert_until,omitempty"`
}

// ExpiryTimelineEntry is one row on P19 › Developer info and signing's expiry timeline and
// the input for P17 Signing link card & WP-201 weekly report expiry summaries.
type ExpiryTimelineEntry struct {
	ID             string         `json:"id"`
	Kind           string         `json:"kind"`
	Path           string         `json:"path"`
	AppKey         string         `json:"app_key,omitempty"`
	Platform       v1.AppPlatform `json:"platform"`
	ExpiresAt      *int64         `json:"expires_at,omitempty"` // ms UTC; nil for informational Windows state
	DaysRemaining  *int           `json:"days_remaining,omitempty"`
	Level          v1.ExpiryLevel `json:"level"`
	NotifiedLevels []string       `json:"notified_levels,omitempty"`
	Informational  bool           `json:"informational,omitempty"`
	MessageKey     string         `json:"message_key,omitempty"`
	MessageEN      string         `json:"message_en,omitempty"`
	MessageZH      string         `json:"message_zh,omitempty"`
}

// ToProto converts ExpiryTimelineEntry to guildhall.v1.CredentialExpiry.
func (e ExpiryTimelineEntry) ToProto() *v1.CredentialExpiry {
	pb := &v1.CredentialExpiry{
		Id:       e.ID,
		Kind:     e.Kind,
		Path:     e.Path,
		AppKey:   e.AppKey,
		Platform: e.Platform,
		Level:    e.Level,
	}
	if e.ExpiresAt != nil {
		pb.ExpiresAt = proto.Int64(*e.ExpiresAt)
	}
	return pb
}

// ExpiryNoticeRecord summarizes one threshold notice staged by the 06:00 expiry monitor.
type ExpiryNoticeRecord struct {
	NotificationID string `json:"notification_id"`
	CredentialID   string `json:"credential_id"`
	Kind           string `json:"kind"`
	AppKey         string `json:"app_key"`
	Level          string `json:"level"`
	DaysRemaining  int    `json:"days_remaining"`
	ExpiresAt      int64  `json:"expires_at"`
	TargetType     string `json:"target_type"` // "chat_id" | "open_id"
	TargetID       string `json:"target_id"`
	HeldUntil      int64  `json:"held_until"`
	AlertRaised    bool   `json:"alert_raised"`
	AlertSeverity  string `json:"alert_severity,omitempty"`
}

// ExpiryMonitorResult summarizes one deterministic 06:00 expiry monitor pass (zero model calls).
type ExpiryMonitorResult struct {
	MirroredCount        int                   `json:"mirrored_count"`
	StagedNotices        []ExpiryNoticeRecord  `json:"staged_notices"`
	AlertsRaised         int                   `json:"alerts_raised"`
	WarningCriticalCount int                   `json:"warning_critical_count"`
	ExpiringWithin30d    int                   `json:"expiring_within_30d"`
	WindowsInfo          *WindowsExpiryInfo    `json:"windows_info,omitempty"`
	Timeline             []ExpiryTimelineEntry `json:"timeline"`
}

// FlushNoticesResult summarizes one 09:00 Feishu notice delivery pass.
type FlushNoticesResult struct {
	DeliveredCount int      `json:"delivered_count"`
	SideEffectIDs  []string `json:"side_effect_ids,omitempty"`
}

// ExpirySummary provides the structured WP-201 weekly report & P17 Signing link card summary.
type ExpirySummary struct {
	WindowDays           int                   `json:"window_days"`
	Count                int                   `json:"count"` // excludes informational states
	Items                []ExpiryTimelineEntry `json:"items"`
	WindowsInformational *WindowsExpiryInfo    `json:"windows_informational,omitempty"`
}

// FormatWeeklyLines renders concise bilingual weekly-report lines (en or zh-Hans) for WP-201.
func (s ExpirySummary) FormatWeeklyLines(locale feishu.Locale) []string {
	loc := feishu.NormalizeLocale(string(locale))
	lines := make([]string, 0, len(s.Items)+1)
	for _, it := range s.Items {
		if it.Informational || it.ExpiresAt == nil {
			continue
		}
		expDate := time.UnixMilli(*it.ExpiresAt).UTC().Format("2006-01-02")
		days := 0
		if it.DaysRemaining != nil {
			days = *it.DaysRemaining
		}
		appLabel := nonEmpty(it.AppKey, it.ID)
		if loc == feishu.LocaleZhHans {
			if days <= 0 {
				lines = append(lines, fmt.Sprintf("%s（%s）已于 %s 过期", it.Kind, appLabel, expDate))
			} else {
				lines = append(lines, fmt.Sprintf("%s（%s）将在 %d 天后（%s）过期", it.Kind, appLabel, days, expDate))
			}
		} else {
			if days <= 0 {
				lines = append(lines, fmt.Sprintf("%s (%s) expired on %s", it.Kind, appLabel, expDate))
			} else {
				lines = append(lines, fmt.Sprintf("%s (%s) expires in %d days (%s)", it.Kind, appLabel, days, expDate))
			}
		}
	}
	if s.WindowsInformational != nil && s.WindowsInformational.Informational {
		if loc == feishu.LocaleZhHans {
			lines = append(lines, "Windows 签名："+s.WindowsInformational.MessageZH)
		} else {
			lines = append(lines, "Windows signing: "+s.WindowsInformational.MessageEN)
		}
	}
	return lines
}

type mirroredCredential struct {
	ID        string
	Kind      string
	Path      string
	AppKey    string
	Platform  v1.AppPlatform
	ExpiresAt *int64 // ms UTC
}

type stagedFeishuNoticePayload struct {
	CredentialID  string `json:"credential_id"`
	Kind          string `json:"kind"`
	Path          string `json:"path"`
	AppKey        string `json:"app_key"`
	Level         string `json:"level"`
	DaysRemaining int    `json:"days_remaining"`
	ExpiresAt     int64  `json:"expires_at"`
	TargetType    string `json:"target_type"` // "chat_id" | "open_id"
	TargetID      string `json:"target_id"`
	Locale        string `json:"locale"`
}

// RunExpiryMonitor executes the daily 06:00 control-plane expiry scan (zero model calls,
// independent of the exclusive window, R12, V6-6, WP-122 step 2):
//  1. Mirrors `registry/credentials.yaml`, `registry/team.yaml`, confirmed Apple
//     `developer_account.program_renewal`, Apple `match` metadata, and `WindowsSigner.Expiry`
//     into SQLite table `credential_expiries`.
//  2. For V6 Windows provider `none` or `self_signed_test`, reports informational state
//     "No production certificate configured" / "未配置正式证书", deletes any stale
//     `windows_codesign_cert` row, sends ZERO Feishu posts, and raises ZERO warning/critical alerts.
//  3. Evaluates T−30, T−14, T−7, T−1, and expired thresholds against `notified_levels`, staging
//     each newly crossed level ONCE for 09:00 Feishu delivery and raising `signing_expiry` via
//     `alerts.Service.Raise` (`info` at T−30/T−14 alert-inbox-only, `warning` at T−7, `critical`
//     at T−1/expired routed to the on-duty person).
func (s *Service) RunExpiryMonitor(ctx context.Context) (*ExpiryMonitorResult, error) {
	now := s.now().In(s.loc)
	nowUTC := now.UTC()
	nowMs := nowUTC.UnixMilli()

	// 1. Evaluate Windows provider first via settings.Get[string] + WindowsSigningService.
	winInfo, winCred, err := s.evaluateWindowsExpiry(ctx)
	if err != nil {
		return nil, err
	}

	// 2. Gather mirrored items from devinfo registry, confirmed developer_account, match metadata,
	//    and local_pfx Windows certificate (when active).
	mirrored, err := s.collectMirroredCredentials(ctx, winCred)
	if err != nil {
		return nil, err
	}

	// 3. Upsert mirrored rows into SQLite `credential_expiries` (preserving notified_levels when
	//    expires_at is unchanged; resetting notified_levels when a credential was renewed).
	appKeyByID := make(map[string]string, len(mirrored))
	platByID := make(map[string]v1.AppPlatform, len(mirrored))
	for _, mc := range mirrored {
		appKeyByID[mc.ID] = mc.AppKey
		platByID[mc.ID] = mc.Platform
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if winInfo != nil && winInfo.Informational {
			// V6 Windows none / self_signed_test: never keep a stale production cert row.
			if _, derr := w.ExecContext(ctx, `DELETE FROM credential_expiries WHERE id = ?`, signer.WindowsCredentialExpiryID); derr != nil {
				return fmt.Errorf("release: clear stale windows expiry row: %w", derr)
			}
		}
		for _, mc := range mirrored {
			var existingExp sql.NullInt64
			qerr := w.QueryRowContext(ctx, `SELECT expires_at FROM credential_expiries WHERE id = ?`, mc.ID).Scan(&existingExp)
			switch {
			case errors.Is(qerr, sql.ErrNoRows):
				var expVal any
				if mc.ExpiresAt != nil {
					expVal = *mc.ExpiresAt
				}
				if _, ierr := w.ExecContext(ctx, `
					INSERT INTO credential_expiries (id, kind, path, expires_at, notified_levels)
					VALUES (?, ?, ?, ?, '[]')`,
					mc.ID, mc.Kind, mc.Path, expVal); ierr != nil {
					return fmt.Errorf("release: insert credential_expiries %s: %w", mc.ID, ierr)
				}
			case qerr != nil:
				return fmt.Errorf("release: query credential_expiries %s: %w", mc.ID, qerr)
			default:
				changed := (!existingExp.Valid && mc.ExpiresAt != nil) ||
					(existingExp.Valid && mc.ExpiresAt == nil) ||
					(existingExp.Valid && mc.ExpiresAt != nil && existingExp.Int64 != *mc.ExpiresAt)
				var expVal any
				if mc.ExpiresAt != nil {
					expVal = *mc.ExpiresAt
				}
				if changed {
					// Credential renewed or updated: reset notified_levels so new expiry gets fresh notices.
					if _, uerr := w.ExecContext(ctx, `
						UPDATE credential_expiries
						SET kind = ?, path = ?, expires_at = ?, notified_levels = '[]'
						WHERE id = ?`,
						mc.Kind, mc.Path, expVal, mc.ID); uerr != nil {
						return fmt.Errorf("release: update credential_expiries %s: %w", mc.ID, uerr)
					}
				} else {
					if _, uerr := w.ExecContext(ctx, `
						UPDATE credential_expiries SET kind = ?, path = ? WHERE id = ?`,
						mc.Kind, mc.Path, mc.ID); uerr != nil {
						return fmt.Errorf("release: update credential_expiries metadata %s: %w", mc.ID, uerr)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 4. Read all rows in `credential_expiries` (both freshly mirrored and any pre-seeded fixture rows).
	type dbRow struct {
		id             string
		kind           string
		path           string
		expiresAt      *int64
		notifiedLevels []string
	}
	var dbRows []dbRow
	err = s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, kind, path, expires_at, COALESCE(notified_levels, '[]')
			FROM credential_expiries
			ORDER BY COALESCE(expires_at, 9223372036854775807) ASC, id ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				row    dbRow
				expSQL sql.NullInt64
				notRaw string
			)
			if serr := rows.Scan(&row.id, &row.kind, &row.path, &expSQL, &notRaw); serr != nil {
				return serr
			}
			if expSQL.Valid {
				v := expSQL.Int64
				row.expiresAt = &v
			}
			row.notifiedLevels = parseNotifiedLevels(notRaw)
			dbRows = append(dbRows, row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("release: scan credential_expiries: %w", err)
	}

	// 5. Resolve Feishu targets once outside SQLite write transactions.
	defaultTargets := s.resolveExpiryFeishuTargets(ctx, false)
	ownerTargets := s.resolveExpiryFeishuTargets(ctx, true)
	heldUntilMs := computeFeishuPostTime(now).UTC().UnixMilli()

	res := &ExpiryMonitorResult{
		MirroredCount: len(mirrored),
		WindowsInfo:   winInfo,
	}

	// 6. Evaluate thresholds per row, persist notified_levels & held 09:00 Feishu notices, and raise alerts.
	for _, row := range dbRows {
		appKey := appKeyByID[row.id]
		if appKey == "" {
			appKey = inferAppKeyFromPath(row.path, row.id)
		}
		plat := platByID[row.id]
		if plat == v1.AppPlatform_APP_PLATFORM_UNSPECIFIED {
			plat = inferProtoPlatform(row.kind, row.path)
		}

		if row.expiresAt == nil {
			continue
		}
		expTime := time.UnixMilli(*row.expiresAt).UTC()
		level, daysRem, protoLevel, alertSeverity := evaluateExpiryThreshold(nowUTC, expTime)
		if daysRem <= 30 {
			res.ExpiringWithin30d++
		}

		// Clear stale signing_expiry alert if credential was renewed past 30 days.
		if level == "" {
			if s.alerts != nil {
				_, _, _ = s.alerts.Clear(ctx, "signing_expiry:"+row.id)
			}
			continue
		}

		// Skip duplicate firing when this threshold level was already recorded in notified_levels!
		if slices.Contains(row.notifiedLevels, level) {
			continue
		}

		updatedLevels := append(append([]string(nil), row.notifiedLevels...), level)
		updatedJSON, merr := json.Marshal(updatedLevels)
		if merr != nil {
			return nil, fmt.Errorf("release: marshal notified_levels: %w", merr)
		}

		targets := defaultTargets
		if isAppleProgramMembershipKind(row.kind) && len(ownerTargets) > 0 {
			targets = ownerTargets
		}

		var newlyStaged []ExpiryNoticeRecord
		err = s.store.Tx(ctx, func(w *store.Writer) error {
			if _, uerr := w.ExecContext(ctx,
				`UPDATE credential_expiries SET notified_levels = ? WHERE id = ?`,
				string(updatedJSON), row.id); uerr != nil {
				return fmt.Errorf("release: update notified_levels for %s: %w", row.id, uerr)
			}

			for _, tgt := range targets {
				ntfID := "ntf_" + ulid.Make().String()
				staged := stagedFeishuNoticePayload{
					CredentialID:  row.id,
					Kind:          row.kind,
					Path:          row.path,
					AppKey:        appKey,
					Level:         level,
					DaysRemaining: daysRem,
					ExpiresAt:     *row.expiresAt,
					TargetType:    tgt.ReceiveIDType,
					TargetID:      tgt.ReceiveID,
					Locale:        string(tgt.Locale),
				}
				refBytes, _ := json.Marshal(staged)
				if _, ierr := w.ExecContext(ctx, `
					INSERT INTO notification (id, member_id, kind, ref, state, held_until, at)
					VALUES (?, ?, ?, ?, 'held', ?, ?)`,
					ntfID, tgt.MemberOrGroupKey, NotificationExpiryKind, string(refBytes), heldUntilMs, nowMs); ierr != nil {
					return fmt.Errorf("release: stage expiry feishu notice for %s: %w", row.id, ierr)
				}
				newlyStaged = append(newlyStaged, ExpiryNoticeRecord{
					NotificationID: ntfID,
					CredentialID:   row.id,
					Kind:           row.kind,
					AppKey:         appKey,
					Level:          level,
					DaysRemaining:  daysRem,
					ExpiresAt:      *row.expiresAt,
					TargetType:     tgt.ReceiveIDType,
					TargetID:       tgt.ReceiveID,
					HeldUntil:      heldUntilMs,
					AlertSeverity:  alertSeverity,
				})
			}

			// Emit `signing.expiry` event on topic `signing` (stream.proto SigningExpiryAlert).
			expEntry := ExpiryTimelineEntry{
				ID:             row.id,
				Kind:           row.kind,
				Path:           row.path,
				AppKey:         appKey,
				Platform:       plat,
				ExpiresAt:      row.expiresAt,
				DaysRemaining:  &daysRem,
				Level:          protoLevel,
				NotifiedLevels: updatedLevels,
			}
			if evErr := appendSigningExpiryEventTx(ctx, w, expEntry); evErr != nil {
				return evErr
			}
			return nil
		})
		if err != nil {
			return nil, err
		}

		// Raise signing_expiry alert strictly via alerts.Service.Raise (NEVER direct SQL on `alert`!).
		// T-30 & T-14 -> severity "info" (alert inbox only, 0 on-duty DM).
		// T-7 -> severity "warning" (routed to on-duty person).
		// T-1 & expired -> severity "critical" (routed to on-duty person).
		alertRaised := false
		if s.alerts != nil && alertSeverity != "" {
			_, aerr := s.alerts.Raise(ctx, alerts.RaiseInput{
				Kind:       alerts.KindSigningExpiry,
				Severity:   alertSeverity,
				Source:     "signer",
				SubjectRef: row.id,
				TitleKey:   "alert.kind.signing_expiry",
				DedupeKey:  "signing_expiry:" + row.id,
				Params: map[string]string{
					"credential_id":  row.id,
					"kind":           row.kind,
					"app_key":        appKey,
					"level":          level,
					"days_remaining": strconv.Itoa(daysRem),
					"expires_at":     expTime.Format("2006-01-02"),
				},
			})
			if aerr != nil {
				return nil, fmt.Errorf("release: raise signing_expiry alert for %s: %w", row.id, aerr)
			}
			alertRaised = true
			res.AlertsRaised++
			if alertSeverity == alerts.SeverityWarning || alertSeverity == alerts.SeverityCritical {
				res.WarningCriticalCount++
			}
		}

		for i := range newlyStaged {
			newlyStaged[i].AlertRaised = alertRaised
		}
		res.StagedNotices = append(res.StagedNotices, newlyStaged...)
	}

	// Build final timeline (including V6 Windows informational entry when none / self_signed_test).
	timeline, _, err := s.ListCredentialExpiries(ctx, v1.AppPlatform_APP_PLATFORM_UNSPECIFIED)
	if err != nil {
		return nil, err
	}
	res.Timeline = timeline

	if s.audit != nil {
		_, _ = s.audit.Append(ctx, audit.Entry{
			Actor:  "system",
			Action: AuditActionExpiryMonitorRun,
			Target: "credential_expiries",
			Details: map[string]any{
				"mirrored_count":         res.MirroredCount,
				"staged_notices":         len(res.StagedNotices),
				"alerts_raised":          res.AlertsRaised,
				"warning_critical_count": res.WarningCriticalCount,
				"expiring_within_30d":    res.ExpiringWithin30d,
				"windows_informational":  winInfo != nil && winInfo.Informational,
			},
			At: nowMs,
		})
	}

	return res, nil
}

// FlushExpiryFeishuNotices delivers all staged 09:00 Feishu expiry notice cards whose
// `held_until <= now` through `outbox.Engine` (`outbox.KindFeishuMessagePost`, `Notice: true`),
// marking each notification row `sent` atomically (V6-6, WP-122 step 2).
func (s *Service) FlushExpiryFeishuNotices(ctx context.Context) (*FlushNoticesResult, error) {
	nowMs := s.now().UTC().UnixMilli()
	type heldRow struct {
		id      string
		payload stagedFeishuNoticePayload
	}
	var pending []heldRow

	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(ref, '{}')
			FROM notification
			WHERE kind = ? AND state = 'held' AND COALESCE(held_until, 0) <= ?
			ORDER BY at ASC, id ASC`,
			NotificationExpiryKind, nowMs)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				id     string
				refRaw string
			)
			if serr := rows.Scan(&id, &refRaw); serr != nil {
				return serr
			}
			var p stagedFeishuNoticePayload
			if jerr := json.Unmarshal([]byte(refRaw), &p); jerr != nil {
				continue
			}
			pending = append(pending, heldRow{id: id, payload: p})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("release: load held expiry notices: %w", err)
	}

	out := &FlushNoticesResult{}
	for _, hr := range pending {
		loc := feishu.NormalizeLocale(hr.payload.Locale)
		if hr.payload.Locale == "" {
			loc = s.defaultLocale
		}
		card := feishu.RenderExpiryNoticeCard(loc, s.feishuLinks, feishu.ExpiryNoticeCardData{
			ItemKind:      hr.payload.Kind,
			AppKey:        nonEmpty(hr.payload.AppKey, hr.payload.CredentialID),
			ExpiresAt:     time.UnixMilli(hr.payload.ExpiresAt).UTC(),
			DaysRemaining: hr.payload.DaysRemaining,
		})
		idemKey := fmt.Sprintf("expiry_feishu:%s:%s:%d:%s",
			hr.payload.CredentialID, hr.payload.Level, hr.payload.ExpiresAt, hr.payload.TargetID)

		var plannedID string
		err := s.store.Tx(ctx, func(w *store.Writer) error {
			res, uerr := w.ExecContext(ctx, `
				UPDATE notification SET state = 'sent'
				WHERE id = ? AND state = 'held'`, hr.id)
			if uerr != nil {
				return uerr
			}
			affected, _ := res.RowsAffected()
			if affected == 0 {
				return nil
			}
			if s.outbox != nil && strings.TrimSpace(hr.payload.TargetID) != "" {
				se, perr := s.planFeishuCardTx(ctx, w, "expiry_monitor", hr.payload.CredentialID, "", "system",
					hr.payload.TargetType, hr.payload.TargetID, true, card, idemKey)
				if perr != nil {
					return perr
				}
				plannedID = se.ID
			}
			return nil
		})
		if err != nil {
			return out, fmt.Errorf("release: flush expiry notice %s: %w", hr.id, err)
		}
		out.DeliveredCount++
		if plannedID != "" {
			out.SideEffectIDs = append(out.SideEffectIDs, plannedID)
		}
	}
	return out, nil
}

// ListCredentialExpiries returns the complete P19 › Developer info and signing expiry timeline
// (including the V6 Windows informational state "No production certificate configured" /
// "未配置正式证书" when `signing.windows.provider` is `none` or `self_signed_test`).
func (s *Service) ListCredentialExpiries(ctx context.Context, platformFilter v1.AppPlatform) ([]ExpiryTimelineEntry, []*v1.CredentialExpiry, error) {
	nowUTC := s.now().UTC()
	var entries []ExpiryTimelineEntry

	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, kind, path, expires_at, COALESCE(notified_levels, '[]')
			FROM credential_expiries
			ORDER BY COALESCE(expires_at, 9223372036854775807) ASC, id ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				id, kind, p string
				expSQL      sql.NullInt64
				notRaw      string
			)
			if serr := rows.Scan(&id, &kind, &p, &expSQL, &notRaw); serr != nil {
				return serr
			}
			plat := inferProtoPlatform(kind, p)
			entry := ExpiryTimelineEntry{
				ID:             id,
				Kind:           kind,
				Path:           p,
				AppKey:         inferAppKeyFromPath(p, id),
				Platform:       plat,
				NotifiedLevels: parseNotifiedLevels(notRaw),
				Level:          v1.ExpiryLevel_EXPIRY_LEVEL_OK,
			}
			if expSQL.Valid {
				v := expSQL.Int64
				entry.ExpiresAt = &v
				_, daysRem, lvl, _ := evaluateExpiryThreshold(nowUTC, time.UnixMilli(v).UTC())
				entry.DaysRemaining = &daysRem
				entry.Level = lvl
			}
			entries = append(entries, entry)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, fmt.Errorf("release: list credential_expiries: %w", err)
	}

	// Include V6 informational Windows timeline entry when Windows provider is none or self_signed_test.
	winInfo, _, werr := s.evaluateWindowsExpiry(ctx)
	if werr == nil && winInfo != nil && winInfo.Informational {
		entries = append(entries, ExpiryTimelineEntry{
			ID:            signer.WindowsCredentialExpiryID,
			Kind:          signer.WindowsCredentialExpiryKind,
			Path:          "windows/signing/" + winInfo.Provider,
			AppKey:        "windows",
			Platform:      v1.AppPlatform_APP_PLATFORM_WINDOWS,
			ExpiresAt:     nil,
			Level:         v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL,
			Informational: true,
			MessageKey:    winInfo.MessageKey,
			MessageEN:     winInfo.MessageEN,
			MessageZH:     winInfo.MessageZH,
		})
	}

	// Filter by platform if requested.
	filtered := make([]ExpiryTimelineEntry, 0, len(entries))
	protos := make([]*v1.CredentialExpiry, 0, len(entries))
	for _, e := range entries {
		if platformFilter != v1.AppPlatform_APP_PLATFORM_UNSPECIFIED && e.Platform != platformFilter {
			continue
		}
		filtered = append(filtered, e)
		protos = append(protos, e.ToProto())
	}
	return filtered, protos, nil
}

// ExpiringWithin30Days returns the P17 Signing link card count & WP-201 weekly report expiry
// summary for all non-informational credentials expiring within 30 days (or already expired).
func (s *Service) ExpiringWithin30Days(ctx context.Context) (ExpirySummary, error) {
	return s.ExpiringWithinDays(ctx, 30)
}

// ExpiringWithinDays returns all non-informational credentials expiring within `days` days
// (or already expired), plus any V6 Windows informational state.
func (s *Service) ExpiringWithinDays(ctx context.Context, days int) (ExpirySummary, error) {
	if days <= 0 {
		days = 30
	}
	timeline, _, err := s.ListCredentialExpiries(ctx, v1.AppPlatform_APP_PLATFORM_UNSPECIFIED)
	if err != nil {
		return ExpirySummary{}, err
	}
	sum := ExpirySummary{
		WindowDays: days,
	}
	for _, e := range timeline {
		if e.Informational {
			if e.Platform == v1.AppPlatform_APP_PLATFORM_WINDOWS {
				prov, _ := s.currentWindowsProvider(ctx)
				sum.WindowsInformational = &WindowsExpiryInfo{
					Provider:      prov,
					Informational: true,
					Level:         v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL,
					MessageKey:    e.MessageKey,
					MessageEN:     e.MessageEN,
					MessageZH:     e.MessageZH,
				}
			}
			continue
		}
		if e.DaysRemaining != nil && *e.DaysRemaining <= days {
			sum.Items = append(sum.Items, e)
		}
	}
	sort.Slice(sum.Items, func(i, j int) bool {
		var ai, aj int64
		if sum.Items[i].ExpiresAt != nil {
			ai = *sum.Items[i].ExpiresAt
		}
		if sum.Items[j].ExpiresAt != nil {
			aj = *sum.Items[j].ExpiresAt
		}
		if ai != aj {
			return ai < aj
		}
		return sum.Items[i].ID < sum.Items[j].ID
	})
	sum.Count = len(sum.Items)
	return sum, nil
}

// ---------- Expiry Helpers ----------

func (s *Service) evaluateWindowsExpiry(ctx context.Context) (*WindowsExpiryInfo, *mirroredCredential, error) {
	prov, err := s.currentWindowsProvider(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("release: read signing.windows.provider: %w", err)
	}

	if s.windowsExpiry != nil {
		st, cerr := s.windowsExpiry.CheckExpiryState(ctx)
		if cerr != nil {
			// If provider is none/self_signed_test, never treat as unhealthy; otherwise propagate.
			if prov != signer.WindowsProviderNone && prov != signer.WindowsProviderSelfSignedTest {
				return nil, nil, cerr
			}
		} else {
			if st.Informational || prov == signer.WindowsProviderNone || prov == signer.WindowsProviderSelfSignedTest {
				return &WindowsExpiryInfo{
					Provider:      prov,
					Informational: true,
					Level:         v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL,
					MessageKey:    nonEmpty(st.MessageKey, signer.WindowsNoProductionCertKey),
					MessageEN:     nonEmpty(st.MessageEN, signer.WindowsNoProductionCertEN),
					MessageZH:     nonEmpty(st.MessageZH, signer.WindowsNoProductionCertZH),
					TestCertUntil: st.TestCertUntil,
				}, nil, nil
			}
			if st.ExpiresAt != nil {
				expMs := st.ExpiresAt.UTC().UnixMilli()
				return &WindowsExpiryInfo{
						Provider:      prov,
						Informational: false,
						Level:         st.Level,
					}, &mirroredCredential{
						ID:        signer.WindowsCredentialExpiryID,
						Kind:      signer.WindowsCredentialExpiryKind,
						Path:      nonEmpty(st.CertPath, "windows/signing/local_pfx"),
						AppKey:    "windows",
						Platform:  v1.AppPlatform_APP_PLATFORM_WINDOWS,
						ExpiresAt: &expMs,
					}, nil
			}
		}
	}

	switch prov {
	case signer.WindowsProviderNone, signer.WindowsProviderSelfSignedTest:
		return &WindowsExpiryInfo{
			Provider:      prov,
			Informational: true,
			Level:         v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL,
			MessageKey:    signer.WindowsNoProductionCertKey,
			MessageEN:     signer.WindowsNoProductionCertEN,
			MessageZH:     signer.WindowsNoProductionCertZH,
		}, nil, nil
	default:
		return &WindowsExpiryInfo{
			Provider:      prov,
			Informational: false,
			Level:         v1.ExpiryLevel_EXPIRY_LEVEL_OK,
		}, nil, nil
	}
}

func (s *Service) collectMirroredCredentials(ctx context.Context, winCred *mirroredCredential) ([]mirroredCredential, error) {
	byID := make(map[string]mirroredCredential)
	add := func(mc mirroredCredential) {
		if strings.TrimSpace(mc.ID) == "" {
			return
		}
		byID[mc.ID] = mc
	}

	if s.devinfoSource != nil {
		if credsReg, err := s.devinfoSource.ReadCredentialsRegistry(ctx); err == nil && credsReg != nil {
			for _, ce := range credsReg.Secrets {
				expMs, ok := parseExpiryDate(ce.Expires)
				if !ok {
					continue
				}
				appKey := ""
				if len(ce.UsedBy) > 0 {
					appKey = ce.UsedBy[0]
				}
				add(mirroredCredential{
					ID:        ce.ID,
					Kind:      ce.Kind,
					Path:      ce.Path,
					AppKey:    nonEmpty(appKey, inferAppKeyFromPath(ce.Path, ce.ID)),
					Platform:  inferProtoPlatform(ce.Kind, ce.Path),
					ExpiresAt: &expMs,
				})
			}
		}
		if teamReg, err := s.devinfoSource.ReadTeamRegistry(ctx); err == nil && teamReg != nil {
			for _, t := range teamReg.Apple.Teams {
				if expMs, ok := parseExpiryDate(t.MembershipExpires); ok {
					add(mirroredCredential{
						ID:        "apple_membership:" + t.TeamID,
						Kind:      "developer_program_membership",
						Path:      "registry/team.yaml#" + t.TeamID,
						AppKey:    t.Name,
						Platform:  v1.AppPlatform_APP_PLATFORM_APPLE,
						ExpiresAt: &expMs,
					})
				}
			}
		}
		if matchList, err := s.devinfoSource.ListMatchExpiries(ctx); err == nil {
			for _, me := range matchList {
				expMs := me.ExpiresAt.UTC().UnixMilli()
				add(mirroredCredential{
					ID:        me.ID,
					Kind:      me.Kind,
					Path:      me.Path,
					AppKey:    me.AppKey,
					Platform:  inferProtoPlatform(me.Kind, me.Path),
					ExpiresAt: &expMs,
				})
			}
		}
	}

	// Confirmed Apple developer_account program_renewal takes precedence over team.yaml (Master Plan 22.12).
	if s.devAccounts != nil {
		if accts, err := s.devAccounts.ListDeveloperAccounts(ctx); err == nil {
			for _, a := range accts {
				if a.Platform != "apple" || a.Status != "confirmed" || a.Fields == nil {
					continue
				}
				if rawDate, ok := a.Fields["program_renewal"].(string); ok {
					if expMs, valid := parseExpiryDate(rawDate); valid {
						teamName, _ := a.Fields["team_name"].(string)
						add(mirroredCredential{
							ID:        "apple_membership:" + a.AccountKey,
							Kind:      "developer_program_membership",
							Path:      "developer_account/apple/" + a.AccountKey,
							AppKey:    nonEmpty(teamName, a.AccountKey),
							Platform:  v1.AppPlatform_APP_PLATFORM_APPLE,
							ExpiresAt: &expMs,
						})
					}
				}
			}
		}
	}

	if winCred != nil {
		add(*winCred)
	}

	out := make([]mirroredCredential, 0, len(byID))
	for _, mc := range byID {
		out = append(out, mc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// evaluateExpiryThreshold maps remaining time to the single tightest crossed WP-122 bucket
// (T−30, T−14, T−7, T−1, expired), matching Dev Plan §21.9 & WP-122 acceptance:
//   - 13 days remaining -> level "-14", severity "info" (inbox only, 0 on-duty DM)
//   - 6 days remaining  -> level "-7", severity "warning" (routed to on-duty person)
//   - <= 1 day          -> level "-1", severity "critical" (routed to on-duty person)
//   - <= 0              -> level "expired", severity "critical" (routed to on-duty person)
func evaluateExpiryThreshold(nowUTC, expiresUTC time.Time) (level string, daysRem int, protoLevel v1.ExpiryLevel, alertSeverity string) {
	rem := expiresUTC.Sub(nowUTC)
	if rem <= 0 {
		return LevelExpired, 0, v1.ExpiryLevel_EXPIRY_LEVEL_EXPIRED, alerts.SeverityCritical
	}
	daysRem = int(math.Ceil(rem.Hours() / 24.0))
	if daysRem < 1 {
		daysRem = 1
	}
	switch {
	case daysRem <= 1:
		return LevelT1, daysRem, v1.ExpiryLevel_EXPIRY_LEVEL_CRITICAL, alerts.SeverityCritical
	case daysRem <= 7:
		return LevelT7, daysRem, v1.ExpiryLevel_EXPIRY_LEVEL_WARNING, alerts.SeverityWarning
	case daysRem <= 14:
		return LevelT14, daysRem, v1.ExpiryLevel_EXPIRY_LEVEL_NOTICE, alerts.SeverityInfo
	case daysRem <= 30:
		return LevelT30, daysRem, v1.ExpiryLevel_EXPIRY_LEVEL_NOTICE, alerts.SeverityInfo
	default:
		return "", daysRem, v1.ExpiryLevel_EXPIRY_LEVEL_OK, ""
	}
}

type expiryFeishuTarget struct {
	MemberOrGroupKey string
	ReceiveIDType    string
	ReceiveID        string
	Locale           feishu.Locale
}

func (s *Service) resolveExpiryFeishuTargets(ctx context.Context, ownerOnly bool) []expiryFeishuTarget {
	if ownerOnly {
		ownerID, _, err := s.roles.ListActiveSuperAdminAndOwnerIDs(ctx)
		if err == nil && ownerID != "" {
			if mc, merr := s.members.GetMember(ctx, ownerID); merr == nil && strings.TrimSpace(mc.FeishuOpenID) != "" {
				return []expiryFeishuTarget{{
					MemberOrGroupKey: ownerID,
					ReceiveIDType:    "open_id",
					ReceiveID:        strings.TrimSpace(mc.FeishuOpenID),
					Locale:           mc.Language,
				}}
			}
		}
	}

	if s.feishuGroupID != "" {
		return []expiryFeishuTarget{{
			MemberOrGroupKey: "group:" + s.feishuGroupID,
			ReceiveIDType:    "chat_id",
			ReceiveID:        s.feishuGroupID,
			Locale:           s.defaultLocale,
		}}
	}

	rmIDs, err := s.roles.ListActiveReleaseManagerIDs(ctx)
	if err != nil {
		return nil
	}
	targets := make([]expiryFeishuTarget, 0, len(rmIDs))
	for _, id := range rmIDs {
		mc, merr := s.members.GetMember(ctx, id)
		if merr == nil && strings.TrimSpace(mc.FeishuOpenID) != "" {
			targets = append(targets, expiryFeishuTarget{
				MemberOrGroupKey: id,
				ReceiveIDType:    "open_id",
				ReceiveID:        strings.TrimSpace(mc.FeishuOpenID),
				Locale:           mc.Language,
			})
		}
	}
	return targets
}

// computeFeishuPostTime returns today's 09:00 in hub local time (V6-6: 06:00 scan -> 09:00 Feishu post).
func computeFeishuPostTime(nowLocal time.Time) time.Time {
	y, m, d := nowLocal.Date()
	return time.Date(y, m, d, 9, 0, 0, 0, nowLocal.Location())
}

func parseExpiryDate(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "none") || strings.EqualFold(s, "never") {
		return 0, false
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02",
		"2006-01-02T15:04:05Z",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().UnixMilli(), true
		}
	}
	return 0, false
}

func parseNotifiedLevels(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var asStrings []string
	if err := json.Unmarshal([]byte(raw), &asStrings); err == nil {
		return asStrings
	}
	var asAny []any
	if err := json.Unmarshal([]byte(raw), &asAny); err == nil {
		out := make([]string, 0, len(asAny))
		for _, item := range asAny {
			switch v := item.(type) {
			case string:
				out = append(out, v)
			case float64:
				iv := int(v)
				if iv > 0 {
					out = append(out, fmt.Sprintf("-%d", iv))
				} else {
					out = append(out, strconv.Itoa(iv))
				}
			}
		}
		return out
	}
	return nil
}

func isAppleProgramMembershipKind(kind string) bool {
	k := strings.ToLower(strings.TrimSpace(kind))
	return k == "developer_program_membership" || k == "apple_program_membership"
}

func inferAppKeyFromPath(path, id string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 3 && (parts[0] == "apple" || parts[0] == "android" || parts[0] == "windows") {
		base := parts[len(parts)-1]
		base = strings.TrimSuffix(base, ".sops.yaml")
		base = strings.TrimSuffix(base, ".p8.sops")
		base = strings.TrimSuffix(base, ".pfx.sops")
		base = strings.TrimSuffix(base, ".jks.sops")
		if base != "" {
			return base
		}
	}
	return id
}

func inferProtoPlatform(kind, path string) v1.AppPlatform {
	k := strings.ToLower(kind)
	p := strings.ToLower(path)
	switch {
	case strings.Contains(k, "windows") || strings.HasPrefix(p, "windows/"):
		return v1.AppPlatform_APP_PLATFORM_WINDOWS
	case strings.Contains(k, "android") || strings.Contains(k, "play") || strings.HasPrefix(p, "android/"):
		return v1.AppPlatform_APP_PLATFORM_ANDROID
	case strings.Contains(k, "apple") || strings.Contains(k, "macos") || strings.Contains(k, "tvos") ||
		strings.Contains(k, "developer_id") || strings.Contains(k, "provisioning") ||
		strings.Contains(k, "apns") || strings.Contains(k, "asc") || strings.HasPrefix(p, "apple/"):
		return v1.AppPlatform_APP_PLATFORM_APPLE
	default:
		return v1.AppPlatform_APP_PLATFORM_UNSPECIFIED
	}
}

func appendSigningExpiryEventTx(ctx context.Context, w *store.Writer, entry ExpiryTimelineEntry) error {
	ev := &v1.Event{
		Type: EventSigningExpiry,
		Payload: &v1.Event_SigningExpiryAlert{
			SigningExpiryAlert: &v1.SigningExpiryAlert{
				Credential: entry.ToProto(),
			},
		},
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("release: marshal signing.expiry event: %w", err)
	}
	_, err = w.AppendEvent(ctx, TopicSigning, EventSigningExpiry, raw)
	return err
}
