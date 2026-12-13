package alerts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

type sqlQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type recipientContact struct {
	MemberID string
	Name     string
	OpenID   string
	Language string
}

type stormBucket struct {
	sentAt         []time.Time
	suppressed     int
	lastDigestSent time.Time
}

// Service implements the canonical V6 alert engine: Raise, Clear, 30-minute deduplication,
// on-duty routing, persisted crash-safe escalation, inbox RPCs, Feishu card updates, and metrics.
// Only this package writes to SQLite table `alert` (AGENTS.md §4).
type Service struct {
	store  *store.Store
	cfg    Config
	deps   Deps
	now    func() time.Time
	logger *slog.Logger

	stormMu sync.Mutex
	storms  map[string]*stormBucket
}

// New constructs an alerts.Service backed by st and initializes open-alert gauges from SQLite.
func New(st *store.Store, cfg Config, deps Deps) (*Service, error) {
	if st == nil {
		return nil, errors.New("alerts: store is required")
	}
	if deps.Audit == nil {
		deps.Audit = nopAuditSink{}
	}
	if deps.Metrics == nil {
		deps.Metrics = nopMetrics{}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	s := &Service{
		store:  st,
		cfg:    cfg.withDefaults(),
		deps:   deps,
		now:    nowFn,
		logger: logger,
		storms: make(map[string]*stormBucket),
	}

	// Hydrate open-alert severity gauges from persisted SQLite rows on startup.
	if counts, err := s.AlertCounts(context.Background()); err == nil {
		s.deps.Metrics.SetOpen(counts)
	}
	return s, nil
}

// Raise records or deduplicates an operational alert and routes notifications according to R32 / C24:
//   - Open alert with same dedupe_key: increments count, updates last_seen_at, sends 0 duplicate
//     notifications unless severity rose (in which case acknowledgement clears and routing restarts).
//   - Recently resolved (< 30 min) alert with same dedupe_key: reopens the row and increments count.
//   - Info alerts: stored in DB for P18 inbox only; sends ZERO Feishu DM or push notifications.
//   - Warning & critical alerts: routed to current on-duty primary with persisted next_escalation_at
//     (10 min critical, 30 min warning); when no roster exists or during a gap, notifies every
//     active admin/super_admin immediately with escalation_level = 2.
func (s *Service) Raise(ctx context.Context, in RaiseInput) (RaiseResult, error) {
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		return RaiseResult{}, fieldError("kind", "required", "alert kind is required")
	}
	spec, hasSpec := LookupKind(kind)

	severity := strings.ToLower(strings.TrimSpace(in.Severity))
	if severity == "" {
		if hasSpec {
			severity = spec.DefaultSeverity
		} else {
			severity = SeverityWarning
		}
	}
	if !validSeverity(severity) {
		return RaiseResult{}, fieldError("severity", "invalid_severity", fmt.Sprintf("invalid alert severity %q", severity))
	}

	source := strings.TrimSpace(in.Source)
	if source == "" {
		if hasSpec {
			source = spec.DefaultSource
		} else {
			source = "hub"
		}
	}

	subjectRef := strings.TrimSpace(in.SubjectRef)
	titleKey := strings.TrimSpace(in.TitleKey)
	if titleKey == "" {
		if hasSpec {
			titleKey = spec.TitleKey
		} else {
			titleKey = "alert.kind." + kind
		}
	}

	dedupeKey := strings.TrimSpace(in.DedupeKey)
	if dedupeKey == "" {
		if subjectRef != "" {
			dedupeKey = kind + ":" + subjectRef
		} else {
			dedupeKey = kind
		}
	}

	params := mergeAlertParams(in.Params, in.Detail)
	paramsJSON, err := marshalParamsJSON(params)
	if err != nil {
		return RaiseResult{}, err
	}

	// Resolve routing targets before entering the SQLite writer transaction so policy/onduty reads
	// never contend with the single writer goroutine.
	var (
		routedMember     *recipientContact
		fallbackAdmins   []recipientContact
		initialLevel     int32
		nextEscDelta     time.Duration
		shouldRouteAlert = severity != SeverityInfo
	)
	if shouldRouteAlert {
		routedMember, fallbackAdmins, initialLevel, nextEscDelta, err = s.resolveInitialRouting(ctx, severity)
		if err != nil {
			return RaiseResult{}, err
		}
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	dedupeCutoffMs := now.Add(-s.cfg.DedupeWindow).UnixMilli()

	var (
		res           RaiseResult
		countsAfter   Counts
		notifyTargets []recipientContact
		notifyStep    string
		shouldAudit   bool
		auditDetails  map[string]any
		plannedInTx   bool
	)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// 1. Check for an existing open (unresolved) alert with the same dedupe_key.
		existing, foundOpen, err := loadOpenByDedupeKeySQL(ctx, w, dedupeKey)
		if err != nil {
			return err
		}
		if foundOpen {
			newCount := existing.Count + 1
			mergedParams := mergeStringMaps(existing.Params, params)
			mergedJSON, merr := marshalParamsJSON(mergedParams)
			if merr != nil {
				return merr
			}

			if severityRank(severity) > severityRank(existing.Severity) {
				// Severity rose: raise severity, clear acknowledgement, restart routing at primary (or all admins).
				var (
					routedToCol any
					nextEscCol  any
				)
				escLevel := int32(EscalationPrimary)
				if severity != SeverityInfo {
					escLevel = initialLevel
					if routedMember != nil {
						routedToCol = routedMember.MemberID
						nextMs := now.Add(nextEscDelta).UnixMilli()
						nextEscCol = nextMs
						notifyTargets = []recipientContact{*routedMember}
						notifyStep = "primary"
					} else {
						escLevel = EscalationAllAdmins
						notifyTargets = fallbackAdmins
						notifyStep = "all_admins"
					}
				}

				if _, err := w.ExecContext(ctx, `
					UPDATE alert
					SET severity = ?, source = ?, subject_ref = ?, title_key = ?, params_json = ?,
					    last_seen_at = ?, count = ?, routed_to = ?, escalation_level = ?,
					    next_escalation_at = ?, acked_by = NULL, acked_at = NULL
					WHERE id = ?`,
					severity, source, nullStr(subjectRef), titleKey, mergedJSON,
					nowMs, newCount, routedToCol, escLevel, nextEscCol, existing.ID); err != nil {
					return fmt.Errorf("alerts: raise severity for %s: %w", existing.ID, err)
				}

				updated, err := loadAlertByIDSQL(ctx, w, existing.ID)
				if err != nil {
					return err
				}
				countsAfter, err = queryCountsSQL(ctx, w)
				if err != nil {
					return err
				}
				if err := appendAlertEventTx(ctx, w, EventAlertRaised, updated, countsAfter, "", "", ""); err != nil {
					return err
				}
				for _, rec := range notifyTargets {
					if err := appendAlertRoutedEventTx(ctx, w, rec.MemberID, updated.ID, updated.EscalationLevel); err != nil {
						return err
					}
				}

				shouldAudit = true
				auditDetails = map[string]any{
					"kind":              updated.Kind,
					"severity":          updated.Severity,
					"previous_severity": existing.Severity,
					"subject_ref":       updated.SubjectRef,
					"routed_to":         updated.RoutedTo,
					"escalation_level":  updated.EscalationLevel,
					"count":             updated.Count,
					"severity_rose":     true,
				}
				if err := s.recordAuditTx(ctx, w, AuditEvent{
					Actor:   "system",
					Action:  AuditActionRaised,
					Target:  updated.ID,
					Details: auditDetails,
				}); err != nil {
					return err
				}
				if s.deps.Outbox != nil && len(notifyTargets) > 0 {
					cardData := AlertToCardData(updated)
					for _, rec := range notifyTargets {
						if rec.OpenID == "" {
							continue
						}
						idem := fmt.Sprintf("alert:%s:sev:%s:step:%d:%s", updated.ID, updated.Severity, updated.EscalationLevel, rec.MemberID)
						if err := s.deps.Outbox.PlanAlertCard(ctx, w, updated.ID, rec.OpenID, feishu.NormalizeLocale(rec.Language), cardData, idem); err != nil {
							return fmt.Errorf("alerts: plan outbox card: %w", err)
						}
					}
					plannedInTx = true
				}

				res = RaiseResult{
					Alert:        updated,
					Deduplicated: true,
					SeverityRose: true,
					Notified:     len(notifyTargets) > 0,
					Recipients:   contactMemberIDs(notifyTargets),
				}
				return nil
			}

			// Normal dedupe: increment count and update last_seen_at; send ZERO duplicate notifications.
			if _, err := w.ExecContext(ctx, `
				UPDATE alert
				SET count = ?, last_seen_at = ?, params_json = ?
				WHERE id = ?`,
				newCount, nowMs, mergedJSON, existing.ID); err != nil {
				return fmt.Errorf("alerts: dedupe update %s: %w", existing.ID, err)
			}
			updated, err := loadAlertByIDSQL(ctx, w, existing.ID)
			if err != nil {
				return err
			}
			countsAfter, err = queryCountsSQL(ctx, w)
			if err != nil {
				return err
			}
			if err := appendAlertEventTx(ctx, w, EventAlertRaised, updated, countsAfter, "", "", ""); err != nil {
				return err
			}
			res = RaiseResult{
				Alert:        updated,
				Deduplicated: true,
				Notified:     false,
			}
			return nil
		}

		// 2. Check for a flapping alert resolved within the 30-minute dedupe window.
		recent, foundRecent, err := loadRecentlyResolvedByDedupeKeySQL(ctx, w, dedupeKey, dedupeCutoffMs)
		if err != nil {
			return err
		}
		if foundRecent {
			newCount := recent.Count + 1
			mergedParams := mergeStringMaps(recent.Params, params)
			mergedJSON, merr := marshalParamsJSON(mergedParams)
			if merr != nil {
				return merr
			}
			effSeverity := recent.Severity
			sevRose := false
			if severityRank(severity) > severityRank(recent.Severity) {
				effSeverity = severity
				sevRose = true
			}

			routedToCol := nullStr(recent.RoutedTo)
			escLevel := recent.EscalationLevel
			var nextEscCol any
			clearAck := false

			if sevRose || (recent.AckedAt == nil && effSeverity != SeverityInfo) {
				if sevRose {
					clearAck = true
					if routedMember != nil {
						routedToCol = routedMember.MemberID
						escLevel = EscalationPrimary
						nextEscCol = now.Add(nextEscDelta).UnixMilli()
						notifyTargets = []recipientContact{*routedMember}
						notifyStep = "primary"
					} else {
						routedToCol = nil
						escLevel = EscalationAllAdmins
						notifyTargets = fallbackAdmins
						notifyStep = "all_admins"
					}
				} else if recent.EscalationLevel < EscalationAllAdmins {
					// Continue escalation from the step it had reached without sending a duplicate step.
					switch recent.EscalationLevel {
					case EscalationPrimary:
						nextEscCol = now.Add(s.initialEscalateDelay(effSeverity)).UnixMilli()
					case EscalationBackup:
						nextEscCol = now.Add(s.cfg.AllAdminsEscalateAfter).UnixMilli()
					}
				}
			}

			var ackedByCol, ackedAtCol any
			if !clearAck {
				ackedByCol = nullStr(recent.AckedBy)
				if recent.AckedAt != nil {
					ackedAtCol = *recent.AckedAt
				}
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE alert
				SET severity = ?, params_json = ?, last_seen_at = ?, count = ?,
				    routed_to = ?, escalation_level = ?, next_escalation_at = ?,
				    acked_by = ?, acked_at = ?, resolved_at = NULL, resolved_by = NULL
				WHERE id = ?`,
				effSeverity, mergedJSON, nowMs, newCount,
				routedToCol, escLevel, nextEscCol,
				ackedByCol, ackedAtCol, recent.ID); err != nil {
				return fmt.Errorf("alerts: reopen flapping alert %s: %w", recent.ID, err)
			}
			updated, err := loadAlertByIDSQL(ctx, w, recent.ID)
			if err != nil {
				return err
			}
			countsAfter, err = queryCountsSQL(ctx, w)
			if err != nil {
				return err
			}
			if err := appendAlertEventTx(ctx, w, EventAlertRaised, updated, countsAfter, "", "", ""); err != nil {
				return err
			}
			if s.deps.Outbox != nil && len(notifyTargets) > 0 {
				cardData := AlertToCardData(updated)
				for _, rec := range notifyTargets {
					if rec.OpenID == "" {
						continue
					}
					idem := fmt.Sprintf("alert:%s:reopen:%d:%s", updated.ID, newCount, rec.MemberID)
					if err := s.deps.Outbox.PlanAlertCard(ctx, w, updated.ID, rec.OpenID, feishu.NormalizeLocale(rec.Language), cardData, idem); err != nil {
						return fmt.Errorf("alerts: plan reopen card: %w", err)
					}
				}
				plannedInTx = true
			}
			res = RaiseResult{
				Alert:        updated,
				Deduplicated: true,
				Reopened:     true,
				SeverityRose: sevRose,
				Notified:     len(notifyTargets) > 0,
				Recipients:   contactMemberIDs(notifyTargets),
			}
			return nil
		}

		// 3. Brand new alert row.
		alertID := "alr_" + ulid.Make().String()
		var (
			routedToCol any
			nextEscCol  any
			escLevel    int32 = EscalationPrimary
		)
		if shouldRouteAlert {
			escLevel = initialLevel
			if routedMember != nil {
				routedToCol = routedMember.MemberID
				nextEscCol = now.Add(nextEscDelta).UnixMilli()
				notifyTargets = []recipientContact{*routedMember}
				notifyStep = "primary"
			} else {
				// No roster configured or primary gap -> notify every active admin/super_admin immediately.
				escLevel = EscalationAllAdmins
				notifyTargets = fallbackAdmins
				notifyStep = "all_admins"
			}
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO alert (
				id, kind, severity, source, subject_ref, title_key, params_json,
				created_at, last_seen_at, routed_to, escalation_level, next_escalation_at,
				dedupe_key, count
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
			alertID, kind, severity, source, nullStr(subjectRef), titleKey, paramsJSON,
			nowMs, nowMs, routedToCol, escLevel, nextEscCol, dedupeKey); err != nil {
			return fmt.Errorf("alerts: insert alert: %w", err)
		}

		created, err := loadAlertByIDSQL(ctx, w, alertID)
		if err != nil {
			return err
		}
		countsAfter, err = queryCountsSQL(ctx, w)
		if err != nil {
			return err
		}
		if err := appendAlertEventTx(ctx, w, EventAlertRaised, created, countsAfter, "", "", ""); err != nil {
			return err
		}
		for _, rec := range notifyTargets {
			if err := appendAlertRoutedEventTx(ctx, w, rec.MemberID, created.ID, created.EscalationLevel); err != nil {
				return err
			}
		}

		shouldAudit = true
		auditDetails = map[string]any{
			"kind":             created.Kind,
			"severity":         created.Severity,
			"source":           created.Source,
			"subject_ref":      created.SubjectRef,
			"routed_to":        created.RoutedTo,
			"escalation_level": created.EscalationLevel,
			"recipients":       contactMemberIDs(notifyTargets),
		}
		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   "system",
			Action:  AuditActionRaised,
			Target:  created.ID,
			Details: auditDetails,
		}); err != nil {
			return err
		}

		if s.deps.Outbox != nil && len(notifyTargets) > 0 {
			cardData := AlertToCardData(created)
			for _, rec := range notifyTargets {
				if rec.OpenID == "" {
					continue
				}
				idem := fmt.Sprintf("alert:%s:step:%d:%s", created.ID, created.EscalationLevel, rec.MemberID)
				if err := s.deps.Outbox.PlanAlertCard(ctx, w, created.ID, rec.OpenID, feishu.NormalizeLocale(rec.Language), cardData, idem); err != nil {
					return fmt.Errorf("alerts: plan alert card: %w", err)
				}
			}
			plannedInTx = true
		}

		res = RaiseResult{
			Alert:      created,
			Notified:   len(notifyTargets) > 0,
			Recipients: contactMemberIDs(notifyTargets),
		}
		return nil
	})
	if err != nil {
		return RaiseResult{}, err
	}

	// Non-transactional audit sink fallback.
	if shouldAudit {
		if _, ok := s.deps.Audit.(TxAuditSink); !ok {
			_ = s.deps.Audit.Record(ctx, AuditEvent{
				Actor:   "system",
				Action:  AuditActionRaised,
				Target:  res.Alert.ID,
				Details: auditDetails,
			})
		}
	}

	// Update metrics.
	s.deps.Metrics.SetOpen(countsAfter)
	if !res.Deduplicated || res.SeverityRose {
		s.deps.Metrics.IncRaised(res.Alert.Kind, res.Alert.Severity)
	}

	// Deliver notifications after commit so external network I/O never blocks SQLite.
	if len(notifyTargets) > 0 {
		s.deliverNotifications(ctx, res.Alert, notifyTargets, notifyStep, plannedInTx, now)
	}

	if s.deps.OnChange != nil {
		s.deps.OnChange(ctx)
	}
	return res, nil
}

// Clear automatically resolves an open alert matching dedupeKey with resolved_by="system" and
// note="Condition cleared", emitting alert.cleared and alert.resolved on topic "hub" and updating
// any delivered Feishu cards in place. Returns (Alert{}, false, nil) if no open alert matches.
func (s *Service) Clear(ctx context.Context, dedupeKey string) (Alert, bool, error) {
	key := strings.TrimSpace(dedupeKey)
	if key == "" {
		return Alert{}, false, nil
	}
	nowMs := s.now().UTC().UnixMilli()

	var (
		cleared     Alert
		found       bool
		countsAfter Counts
	)
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		openAl, ok, err := loadOpenByDedupeKeySQL(ctx, w, key)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		found = true
		if _, err := w.ExecContext(ctx, `
			UPDATE alert
			SET resolved_at = ?, resolved_by = 'system', next_escalation_at = NULL, note = 'Condition cleared'
			WHERE id = ? AND resolved_at IS NULL`,
			nowMs, openAl.ID); err != nil {
			return fmt.Errorf("alerts: clear %s: %w", openAl.ID, err)
		}
		cleared, err = loadAlertByIDSQL(ctx, w, openAl.ID)
		if err != nil {
			return err
		}
		countsAfter, err = queryCountsSQL(ctx, w)
		if err != nil {
			return err
		}
		if err := appendAlertEventTx(ctx, w, EventAlertCleared, cleared, countsAfter, "system", "", ""); err != nil {
			return err
		}
		if err := appendAlertEventTx(ctx, w, EventAlertResolved, cleared, countsAfter, "system", "", ""); err != nil {
			return err
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  "system",
			Action: AuditActionResolved,
			Target: cleared.ID,
			Details: map[string]any{
				"note":         "Condition cleared",
				"auto_cleared": true,
				"dedupe_key":   key,
			},
		})
	})
	if err != nil || !found {
		return Alert{}, found, err
	}

	if _, ok := s.deps.Audit.(TxAuditSink); !ok {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Actor:  "system",
			Action: AuditActionResolved,
			Target: cleared.ID,
			Details: map[string]any{
				"note":         "Condition cleared",
				"auto_cleared": true,
				"dedupe_key":   key,
			},
		})
	}

	s.deps.Metrics.SetOpen(countsAfter)
	if s.deps.Feishu != nil {
		_ = s.deps.Feishu.UpdateAlertCards(ctx, AlertToCardData(cleared), true)
		s.deps.Feishu.UntrackAlert(cleared.ID)
	}
	if s.deps.OnChange != nil {
		s.deps.OnChange(ctx)
	}
	return cleared, true, nil
}

// TickEscalations inspects SQLite for unacknowledged, unresolved alerts whose persisted
// `next_escalation_at <= now`, atomically advances each alert's `escalation_level`, and notifies
// the backup (level 0 -> 1) or all active admins/super_admins (level 1 -> 2, or level 0 -> 2 when
// no backup exists). Safe to call periodically AND immediately after a guildd restart.
func (s *Service) TickEscalations(ctx context.Context) (EscalationTickResult, error) {
	now := s.now().UTC()
	nowMs := now.UnixMilli()

	var dueIDs []string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id
			FROM alert
			WHERE resolved_at IS NULL
			  AND acked_at IS NULL
			  AND next_escalation_at IS NOT NULL
			  AND next_escalation_at <= ?
			ORDER BY next_escalation_at ASC, id ASC`, nowMs)
		if err != nil {
			return fmt.Errorf("alerts: query due escalations: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			dueIDs = append(dueIDs, id)
		}
		return rows.Err()
	})
	if err != nil {
		return EscalationTickResult{}, err
	}

	res := EscalationTickResult{Checked: len(dueIDs)}
	if len(dueIDs) == 0 {
		return res, nil
	}

	// Resolve current on-duty backup & active admin list once per sweep outside the writer tx.
	var backupContact *recipientContact
	if s.deps.OnDuty != nil {
		nowState, oerr := s.deps.OnDuty.GetOnDutyNow(ctx)
		if oerr != nil {
			return res, fmt.Errorf("alerts: resolve on-duty backup for escalation: %w", oerr)
		}
		if nowState.Backup != nil {
			backupContact = &recipientContact{
				MemberID: nowState.Backup.MemberID,
				Name:     nowState.Backup.Name,
				OpenID:   nowState.Backup.FeishuOpenID,
				Language: nowState.Backup.Language,
			}
		}
	}
	adminContacts, err := s.loadActiveAdminContacts(ctx)
	if err != nil {
		return res, err
	}

	for _, alertID := range dueIDs {
		var (
			escalated     bool
			fromLevel     int32
			toLevel       int32
			stepName      string
			targets       []recipientContact
			updatedAlert  Alert
			countsAfter   Counts
			plannedInTx   bool
			auditEvDetail map[string]any
		)

		txErr := s.store.Tx(ctx, func(w *store.Writer) error {
			cur, err := loadAlertByIDSQL(ctx, w, alertID)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			// Atomic re-check inside writer tx: an acknowledgement or resolution never races with escalation.
			if cur.ResolvedAt != nil || cur.AckedAt != nil || cur.NextEscalationAt == nil || *cur.NextEscalationAt > nowMs {
				return nil
			}
			fromLevel = cur.EscalationLevel

			var (
				routedToCol any
				nextEscCol  any
			)
			switch cur.EscalationLevel {
			case EscalationPrimary:
				if backupContact != nil && backupContact.MemberID != "" && backupContact.MemberID != cur.RoutedTo {
					toLevel = EscalationBackup
					stepName = "backup"
					routedToCol = backupContact.MemberID
					nextEscCol = now.Add(s.cfg.AllAdminsEscalateAfter).UnixMilli()
					targets = []recipientContact{*backupContact}
				} else {
					// No backup (or backup same as primary): jump directly to all active admins.
					toLevel = EscalationAllAdmins
					stepName = "all_admins"
					routedToCol = nil
					nextEscCol = nil
					targets = adminContacts
				}
			case EscalationBackup:
				toLevel = EscalationAllAdmins
				stepName = "all_admins"
				routedToCol = nil
				nextEscCol = nil
				targets = adminContacts
			default:
				// Already at max escalation level; clear stale deadline.
				if _, err := w.ExecContext(ctx, `UPDATE alert SET next_escalation_at = NULL WHERE id = ?`, cur.ID); err != nil {
					return err
				}
				return nil
			}

			if _, err := w.ExecContext(ctx, `
				UPDATE alert
				SET routed_to = ?, escalation_level = ?, next_escalation_at = ?
				WHERE id = ? AND acked_at IS NULL AND resolved_at IS NULL AND escalation_level = ?`,
				routedToCol, toLevel, nextEscCol, cur.ID, fromLevel); err != nil {
				return fmt.Errorf("alerts: advance escalation for %s: %w", cur.ID, err)
			}

			updatedAlert, err = loadAlertByIDSQL(ctx, w, cur.ID)
			if err != nil {
				return err
			}
			countsAfter, err = queryCountsSQL(ctx, w)
			if err != nil {
				return err
			}
			if err := appendAlertEventTx(ctx, w, EventAlertRaised, updatedAlert, countsAfter, "system", "", ""); err != nil {
				return err
			}
			for _, rec := range targets {
				if err := appendAlertRoutedEventTx(ctx, w, rec.MemberID, updatedAlert.ID, updatedAlert.EscalationLevel); err != nil {
					return err
				}
			}

			auditEvDetail = map[string]any{
				"from_level": fromLevel,
				"level":      toLevel,
				"step":       stepName,
				"to":         contactMemberIDs(targets),
			}
			if err := s.recordAuditTx(ctx, w, AuditEvent{
				Actor:   "system",
				Action:  AuditActionEscalated,
				Target:  updatedAlert.ID,
				Details: auditEvDetail,
			}); err != nil {
				return err
			}

			if s.deps.Outbox != nil && len(targets) > 0 {
				cardData := AlertToCardData(updatedAlert)
				for _, rec := range targets {
					if rec.OpenID == "" {
						continue
					}
					idem := fmt.Sprintf("alert:%s:esc:%d:%s", updatedAlert.ID, toLevel, rec.MemberID)
					if err := s.deps.Outbox.PlanAlertCard(ctx, w, updatedAlert.ID, rec.OpenID, feishu.NormalizeLocale(rec.Language), cardData, idem); err != nil {
						return fmt.Errorf("alerts: plan escalation card: %w", err)
					}
				}
				plannedInTx = true
			}

			escalated = true
			return nil
		})
		if txErr != nil {
			return res, txErr
		}
		if !escalated {
			continue
		}

		if _, ok := s.deps.Audit.(TxAuditSink); !ok {
			_ = s.deps.Audit.Record(ctx, AuditEvent{
				Actor:   "system",
				Action:  AuditActionEscalated,
				Target:  updatedAlert.ID,
				Details: auditEvDetail,
			})
		}

		s.deps.Metrics.IncEscalation(stepName)
		if len(targets) > 0 {
			s.deliverNotifications(ctx, updatedAlert, targets, stepName, plannedInTx, now)
		}

		res.Escalated = append(res.Escalated, EscalationEvent{
			AlertID:    updatedAlert.ID,
			FromLevel:  fromLevel,
			ToLevel:    toLevel,
			Step:       stepName,
			Recipients: contactMemberIDs(targets),
		})
	}

	if len(res.Escalated) > 0 && s.deps.OnChange != nil {
		s.deps.OnChange(ctx)
	}
	return res, nil
}

// RunEscalationLoop runs an immediate crash-recovery sweep on startup, then ticks every interval
// (default 30 s) until ctx is cancelled.
func (s *Service) RunEscalationLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if _, err := s.TickEscalations(ctx); err != nil && !errors.Is(err, context.Canceled) {
		s.logger.Warn("alerts: initial escalation recovery tick failed", "error", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.TickEscalations(ctx); err != nil && !errors.Is(err, context.Canceled) {
				s.logger.Warn("alerts: escalation tick failed", "error", err)
			}
		}
	}
}

// ListAlerts returns filtered alerts for the P18 alert inbox along with live open counts.
// Requires admin or super_admin.
func (s *Service) ListAlerts(ctx context.Context, actorID string, filter ListFilter) (ListResult, error) {
	if err := s.requireAdminActor(ctx, actorID); err != nil {
		return ListResult{}, err
	}

	state := strings.ToLower(strings.TrimSpace(filter.State))
	switch state {
	case "", StateOpen, StateAcked, StateResolved, StateAll:
	default:
		return ListResult{}, fieldError("state", "invalid_state", fmt.Sprintf("invalid alert state filter %q", filter.State))
	}

	sevSet := make(map[string]struct{}, len(filter.Severities))
	for _, sv := range filter.Severities {
		sv = strings.ToLower(strings.TrimSpace(sv))
		if sv == "" {
			continue
		}
		if !validSeverity(sv) {
			return ListResult{}, fieldError("severity", "invalid_severity", fmt.Sprintf("invalid severity filter %q", sv))
		}
		sevSet[sv] = struct{}{}
	}

	kindSet := make(map[string]struct{}, len(filter.Kinds))
	for _, k := range filter.Kinds {
		if k = strings.ToLower(strings.TrimSpace(k)); k != "" {
			kindSet[k] = struct{}{}
		}
	}

	assignedTo := strings.TrimSpace(filter.AssignedTo)
	if filter.AssignedToMe || strings.EqualFold(assignedTo, "me") {
		assignedTo = actorID
	}

	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = DefaultListPageSize
	}
	if pageSize > MaxListPageSize {
		pageSize = MaxListPageSize
	}
	offset := 0
	if pt := strings.TrimSpace(filter.PageToken); pt != "" {
		n, perr := strconv.Atoi(pt)
		if perr != nil || n < 0 {
			return ListResult{}, fieldError("page_token", "invalid_page_token", "invalid page_token")
		}
		offset = n
	}

	qLower := strings.ToLower(strings.TrimSpace(filter.Query))

	var (
		all    []Alert
		counts Counts
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		counts, err = queryCountsSQL(ctx, r)
		if err != nil {
			return err
		}
		var where []string
		var args []any
		switch state {
		case "":
			where = append(where, "a.resolved_at IS NULL")
		case StateOpen:
			where = append(where, "a.resolved_at IS NULL AND a.acked_at IS NULL")
		case StateAcked:
			where = append(where, "a.resolved_at IS NULL AND a.acked_at IS NOT NULL")
		case StateResolved:
			where = append(where, "a.resolved_at IS NOT NULL")
		case StateAll:
		}
		if assignedTo != "" {
			where = append(where, "a.assigned_to = ?")
			args = append(args, assignedTo)
		}

		q := alertSelectSQL
		if len(where) > 0 {
			q += " WHERE " + strings.Join(where, " AND ")
		}
		q += ` ORDER BY CASE a.severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END, a.created_at DESC, a.id DESC`

		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("alerts: list alerts: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			al, err := scanAlertRow(rows)
			if err != nil {
				return err
			}
			if len(sevSet) > 0 {
				if _, ok := sevSet[al.Severity]; !ok {
					continue
				}
			}
			if len(kindSet) > 0 {
				if _, ok := kindSet[al.Kind]; !ok {
					continue
				}
			}
			if qLower != "" && !alertMatchesQuery(al, qLower) {
				continue
			}
			all = append(all, al)
		}
		return rows.Err()
	})
	if err != nil {
		return ListResult{}, err
	}

	if offset >= len(all) {
		return ListResult{Counts: counts}, nil
	}
	end := offset + pageSize
	nextToken := ""
	if end < len(all) {
		nextToken = strconv.Itoa(end)
	} else {
		end = len(all)
	}
	return ListResult{
		Alerts:        all[offset:end],
		Counts:        counts,
		NextPageToken: nextToken,
	}, nil
}

// GetAlert fetches one alert by ID.
func (s *Service) GetAlert(ctx context.Context, alertID string) (Alert, error) {
	id := strings.TrimSpace(alertID)
	if id == "" {
		return Alert{}, fieldError("alert_id", "required", "alert_id is required")
	}
	var out Alert
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		out, err = loadAlertByIDSQL(ctx, r, id)
		return err
	})
	return out, err
}

// AckAlert acknowledges an open alert, stops all future escalation by clearing next_escalation_at,
// emits alert.acked on topic "hub", writes an audit entry naming the actor, observes
// guild_alert_ack_seconds, and updates all tracked Feishu cards in place.
//
// Allowed callers: any active admin/super_admin, the routed on-duty member, or the assignee.
func (s *Service) AckAlert(ctx context.Context, in AckInput) (Alert, error) {
	alertID := strings.TrimSpace(in.AlertID)
	actorID := strings.TrimSpace(in.ActorID)
	if alertID == "" {
		return Alert{}, fieldError("alert_id", "required", "alert_id is required")
	}
	if actorID == "" {
		return Alert{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}

	actorStatus, isAdmin, err := s.checkActorStatusAndAdmin(ctx, actorID)
	if err != nil {
		return Alert{}, err
	}
	if actorStatus != "active" {
		return Alert{}, newError(ErrMemberDeactivated, "caller account is not active", nil)
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()

	var (
		updated     Alert
		countsAfter Counts
		newlyAcked  bool
		ackLatency  time.Duration
		refused     bool
		auditDet    map[string]any
	)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, err := loadAlertByIDSQL(ctx, w, alertID)
		if err != nil {
			return err
		}
		if !isAdmin && cur.RoutedTo != actorID && cur.AssignedTo != actorID {
			refused = true
			return newError(ErrRoleDenied, "only the routed person, assignee, or an admin may acknowledge alerts", nil)
		}
		if cur.ResolvedAt != nil {
			return newError(ErrAlreadyResolved, fmt.Sprintf("alert %s is already resolved", alertID), nil)
		}

		noteCol := any(nil)
		if in.Note != nil {
			trimmed := strings.TrimSpace(*in.Note)
			if utf8.RuneCountInString(trimmed) > MaxResolveNoteRunes {
				return fieldError("note", "too_long", fmt.Sprintf("note must be at most %d characters", MaxResolveNoteRunes))
			}
			noteCol = trimmed
		}

		if cur.AckedAt == nil {
			newlyAcked = true
			ackLatency = now.Sub(time.UnixMilli(cur.CreatedAt).UTC())
			if _, err := w.ExecContext(ctx, `
				UPDATE alert
				SET acked_by = ?, acked_at = ?, next_escalation_at = NULL, note = COALESCE(?, note)
				WHERE id = ? AND resolved_at IS NULL`,
				actorID, nowMs, noteCol, alertID); err != nil {
				return fmt.Errorf("alerts: ack %s: %w", alertID, err)
			}
		} else {
			// Idempotent re-ack: ensure escalation deadline is cleared and optional note stored.
			if _, err := w.ExecContext(ctx, `
				UPDATE alert
				SET next_escalation_at = NULL, note = COALESCE(?, note)
				WHERE id = ? AND resolved_at IS NULL`,
				noteCol, alertID); err != nil {
				return fmt.Errorf("alerts: update acked %s: %w", alertID, err)
			}
		}

		updated, err = loadAlertByIDSQL(ctx, w, alertID)
		if err != nil {
			return err
		}
		countsAfter, err = queryCountsSQL(ctx, w)
		if err != nil {
			return err
		}
		if newlyAcked {
			if err := appendAlertEventTx(ctx, w, EventAlertAcked, updated, countsAfter, actorID, in.ClientKind, in.IdempotencyKey); err != nil {
				return err
			}
			auditDet = map[string]any{
				"client":    in.ClientKind,
				"device_id": in.DeviceID,
			}
			if in.Note != nil && strings.TrimSpace(*in.Note) != "" {
				auditDet["note"] = strings.TrimSpace(*in.Note)
			}
			if err := s.recordAuditTx(ctx, w, AuditEvent{
				Actor:   actorID,
				Action:  AuditActionAcked,
				Target:  alertID,
				Details: auditDet,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if refused {
			_ = s.deps.Audit.Record(ctx, AuditEvent{
				Actor:  actorID,
				Action: AuditActionAckRefused,
				Target: alertID,
				Details: map[string]any{
					"client":    in.ClientKind,
					"device_id": in.DeviceID,
					"reason":    ReasonRole,
				},
			})
		}
		return Alert{}, err
	}

	if newlyAcked {
		if _, ok := s.deps.Audit.(TxAuditSink); !ok {
			_ = s.deps.Audit.Record(ctx, AuditEvent{
				Actor:   actorID,
				Action:  AuditActionAcked,
				Target:  alertID,
				Details: auditDet,
			})
		}
		s.deps.Metrics.ObserveAck(ackLatency)
	}
	s.deps.Metrics.SetOpen(countsAfter)

	if s.deps.Feishu != nil {
		_ = s.deps.Feishu.UpdateAlertCards(ctx, AlertToCardData(updated), true)
	}
	if s.deps.OnChange != nil {
		s.deps.OnChange(ctx)
	}
	return updated, nil
}

// AssignAlert assigns an open alert to an active admin/super_admin, stops further automatic
// escalation, emits alert.assigned on topic "hub" and alert.routed on "me:<assignee>", audits
// alert.assigned, and notifies the assignee via Feishu DM card + optional push.
func (s *Service) AssignAlert(ctx context.Context, in AssignInput) (Alert, error) {
	alertID := strings.TrimSpace(in.AlertID)
	actorID := strings.TrimSpace(in.ActorID)
	toMemberID := strings.TrimSpace(in.ToMemberID)
	if alertID == "" {
		return Alert{}, fieldError("alert_id", "required", "alert_id is required")
	}
	if actorID == "" {
		return Alert{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if toMemberID == "" {
		return Alert{}, fieldError("to_member_id", "required", "to_member_id is required")
	}

	actorStatus, actorIsAdmin, err := s.checkActorStatusAndAdmin(ctx, actorID)
	if err != nil {
		return Alert{}, err
	}
	if actorStatus != "active" {
		return Alert{}, newError(ErrMemberDeactivated, "caller account is not active", nil)
	}

	// Validate assignee is active and holds admin or super_admin (alerts.proto line 103, C24).
	assigneeContact, assigneeActive, err := s.loadMemberContact(ctx, toMemberID)
	if err != nil {
		return Alert{}, err
	}
	if !assigneeActive {
		return Alert{}, fieldError("to_member_id", "member_not_active", fmt.Sprintf("assignee %q must be an active member", toMemberID))
	}
	if s.deps.Roles != nil {
		assigneeAdmin, rerr := s.deps.Roles.IsAdmin(ctx, toMemberID)
		if rerr != nil {
			return Alert{}, fmt.Errorf("alerts: check assignee role %s: %w", toMemberID, rerr)
		}
		if !assigneeAdmin {
			return Alert{}, fieldError("to_member_id", "admin_required", fmt.Sprintf("assignee %q must hold admin or super_admin", toMemberID))
		}
	}

	now := s.now().UTC()
	var (
		updated     Alert
		countsAfter Counts
		plannedInTx bool
		auditDet    map[string]any
	)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, err := loadAlertByIDSQL(ctx, w, alertID)
		if err != nil {
			return err
		}
		if !actorIsAdmin && cur.RoutedTo != actorID && cur.AssignedTo != actorID {
			return newError(ErrRoleDenied, "only the routed person, assignee, or an admin may assign alerts", nil)
		}
		if cur.ResolvedAt != nil {
			return newError(ErrAlreadyResolved, fmt.Sprintf("alert %s is already resolved", alertID), nil)
		}

		noteCol := any(nil)
		if in.Note != nil {
			trimmed := strings.TrimSpace(*in.Note)
			if utf8.RuneCountInString(trimmed) > MaxResolveNoteRunes {
				return fieldError("note", "too_long", fmt.Sprintf("note must be at most %d characters", MaxResolveNoteRunes))
			}
			noteCol = trimmed
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE alert
			SET assigned_to = ?, next_escalation_at = NULL, note = COALESCE(?, note)
			WHERE id = ? AND resolved_at IS NULL`,
			toMemberID, noteCol, alertID); err != nil {
			return fmt.Errorf("alerts: assign %s: %w", alertID, err)
		}

		updated, err = loadAlertByIDSQL(ctx, w, alertID)
		if err != nil {
			return err
		}
		countsAfter, err = queryCountsSQL(ctx, w)
		if err != nil {
			return err
		}
		if err := appendAlertEventTx(ctx, w, EventAlertAssigned, updated, countsAfter, actorID, in.ClientKind, in.IdempotencyKey); err != nil {
			return err
		}
		if err := appendAlertRoutedEventTx(ctx, w, toMemberID, updated.ID, updated.EscalationLevel); err != nil {
			return err
		}

		auditDet = map[string]any{
			"assigned_to": toMemberID,
			"client":      in.ClientKind,
			"device_id":   in.DeviceID,
		}
		if in.Note != nil && strings.TrimSpace(*in.Note) != "" {
			auditDet["note"] = strings.TrimSpace(*in.Note)
		}
		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actorID,
			Action:  AuditActionAssigned,
			Target:  alertID,
			Details: auditDet,
		}); err != nil {
			return err
		}

		if s.deps.Outbox != nil && assigneeContact.OpenID != "" {
			cardData := AlertToCardData(updated)
			cardData.RoutedToName = assigneeContact.Name
			idem := fmt.Sprintf("alert:%s:assign:%s:%d", updated.ID, toMemberID, now.UnixMilli())
			if err := s.deps.Outbox.PlanAlertCard(ctx, w, updated.ID, assigneeContact.OpenID, feishu.NormalizeLocale(assigneeContact.Language), cardData, idem); err != nil {
				return fmt.Errorf("alerts: plan assignment card: %w", err)
			}
			plannedInTx = true
		}
		return nil
	})
	if err != nil {
		return Alert{}, err
	}

	if _, ok := s.deps.Audit.(TxAuditSink); !ok {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Actor:   actorID,
			Action:  AuditActionAssigned,
			Target:  alertID,
			Details: auditDet,
		})
	}

	s.deps.Metrics.SetOpen(countsAfter)
	s.deliverNotifications(ctx, updated, []recipientContact{assigneeContact}, "assigned", plannedInTx, now)
	if s.deps.OnChange != nil {
		s.deps.OnChange(ctx)
	}
	return updated, nil
}

// ResolveAlert marks an alert resolved by actorID with a required note (1..500 runes), clears
// next_escalation_at, emits alert.resolved on topic "hub", audits alert.resolved, updates open
// gauges, and updates all tracked Feishu cards in place.
func (s *Service) ResolveAlert(ctx context.Context, in ResolveInput) (Alert, error) {
	alertID := strings.TrimSpace(in.AlertID)
	actorID := strings.TrimSpace(in.ActorID)
	note := strings.TrimSpace(in.Note)
	if alertID == "" {
		return Alert{}, fieldError("alert_id", "required", "alert_id is required")
	}
	if actorID == "" {
		return Alert{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if note == "" {
		return Alert{}, fieldError("note", "required", "resolution note is required (1 to 500 characters)")
	}
	if utf8.RuneCountInString(note) > MaxResolveNoteRunes {
		return Alert{}, fieldError("note", "too_long", fmt.Sprintf("resolution note must be at most %d characters", MaxResolveNoteRunes))
	}
	if isMobileOrH5Client(identity.ClientKind(in.ClientKind)) {
		return Alert{}, newError(ErrDesktopRequired, "resolving alerts requires desktop", nil)
	}

	actorStatus, actorIsAdmin, err := s.checkActorStatusAndAdmin(ctx, actorID)
	if err != nil {
		return Alert{}, err
	}
	if actorStatus != "active" {
		return Alert{}, newError(ErrMemberDeactivated, "caller account is not active", nil)
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		resolved      Alert
		countsAfter   Counts
		newlyResolved bool
		auditDet      map[string]any
	)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, err := loadAlertByIDSQL(ctx, w, alertID)
		if err != nil {
			return err
		}
		if !actorIsAdmin && cur.RoutedTo != actorID && cur.AssignedTo != actorID {
			return newError(ErrRoleDenied, "only the routed person, assignee, or an admin may resolve alerts", nil)
		}
		if cur.ResolvedAt != nil {
			resolved = cur
			countsAfter, err = queryCountsSQL(ctx, w)
			return err
		}

		newlyResolved = true
		if _, err := w.ExecContext(ctx, `
			UPDATE alert
			SET resolved_at = ?, resolved_by = ?, next_escalation_at = NULL, note = ?
			WHERE id = ? AND resolved_at IS NULL`,
			nowMs, actorID, note, alertID); err != nil {
			return fmt.Errorf("alerts: resolve %s: %w", alertID, err)
		}
		resolved, err = loadAlertByIDSQL(ctx, w, alertID)
		if err != nil {
			return err
		}
		countsAfter, err = queryCountsSQL(ctx, w)
		if err != nil {
			return err
		}
		if err := appendAlertEventTx(ctx, w, EventAlertResolved, resolved, countsAfter, actorID, in.ClientKind, in.IdempotencyKey); err != nil {
			return err
		}
		auditDet = map[string]any{
			"note":      note,
			"client":    in.ClientKind,
			"device_id": in.DeviceID,
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actorID,
			Action:  AuditActionResolved,
			Target:  alertID,
			Details: auditDet,
		})
	})
	if err != nil {
		return Alert{}, err
	}

	if newlyResolved {
		if _, ok := s.deps.Audit.(TxAuditSink); !ok {
			_ = s.deps.Audit.Record(ctx, AuditEvent{
				Actor:   actorID,
				Action:  AuditActionResolved,
				Target:  alertID,
				Details: auditDet,
			})
		}
	}

	s.deps.Metrics.SetOpen(countsAfter)
	if s.deps.Feishu != nil {
		_ = s.deps.Feishu.UpdateAlertCards(ctx, AlertToCardData(resolved), true)
		s.deps.Feishu.UntrackAlert(resolved.ID)
	}
	if s.deps.OnChange != nil {
		s.deps.OnChange(ctx)
	}
	return resolved, nil
}

// AlertCounts returns aggregate counts of open (unresolved) alerts by severity.
func (s *Service) AlertCounts(ctx context.Context) (Counts, error) {
	var out Counts
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		out, err = queryCountsSQL(ctx, r)
		return err
	})
	return out, err
}

// OpenAlertCount satisfies onduty.OpenAlertCounter for handoff DM summaries.
func (s *Service) OpenAlertCount(ctx context.Context) (int, error) {
	c, err := s.AlertCounts(ctx)
	return int(c.Open), err
}

// PruneResolved removes resolved alert rows older than keepDays (default 365 days per Master Plan C24).
// Keeps all mutations to table `alert` strictly inside internal/alerts.
func (s *Service) PruneResolved(ctx context.Context, keepDays int) (int64, error) {
	if keepDays <= 0 {
		keepDays = DefaultResolvedKeepDays
	}
	cutoffMs := s.now().UTC().AddDate(0, 0, -keepDays).UnixMilli()
	var deleted int64
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `DELETE FROM alert WHERE resolved_at IS NOT NULL AND resolved_at < ?`, cutoffMs)
		if err != nil {
			return fmt.Errorf("alerts: prune resolved: %w", err)
		}
		deleted, _ = res.RowsAffected()
		return nil
	})
	return deleted, err
}

func (s *Service) resolveInitialRouting(ctx context.Context, severity string) (*recipientContact, []recipientContact, int32, time.Duration, error) {
	if s.deps.OnDuty != nil {
		nowState, err := s.deps.OnDuty.GetOnDutyNow(ctx)
		if err != nil {
			return nil, nil, 0, 0, fmt.Errorf("alerts: resolve on-duty primary: %w", err)
		}
		if nowState.Primary != nil && nowState.Primary.MemberID != "" {
			return &recipientContact{
				MemberID: nowState.Primary.MemberID,
				Name:     nowState.Primary.Name,
				OpenID:   nowState.Primary.FeishuOpenID,
				Language: nowState.Primary.Language,
			}, nil, EscalationPrimary, s.initialEscalateDelay(severity), nil
		}
	}
	admins, err := s.loadActiveAdminContacts(ctx)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	return nil, admins, EscalationAllAdmins, 0, nil
}

func (s *Service) initialEscalateDelay(severity string) time.Duration {
	if severity == SeverityCritical {
		return s.cfg.CriticalEscalateAfter
	}
	return s.cfg.WarningEscalateAfter
}

func (s *Service) deliverNotifications(
	ctx context.Context,
	al Alert,
	targets []recipientContact,
	step string,
	alreadyPlannedInOutbox bool,
	now time.Time,
) {
	spec, _ := LookupKind(al.Kind)
	cardData := AlertToCardData(al)
	if step == "assigned" && len(targets) == 1 {
		cardData.RoutedToName = targets[0].Name
	}

	for _, rec := range targets {
		if !alreadyPlannedInOutbox && s.deps.Feishu != nil && rec.OpenID != "" {
			allow, sendDigest, suppressed := s.checkStormQuota(rec.MemberID, now)
			loc := feishu.NormalizeLocale(rec.Language)
			switch {
			case allow:
				idem := fmt.Sprintf("alert:%s:%s:lvl%d:%s", al.ID, step, al.EscalationLevel, rec.MemberID)
				msgID, err := s.deps.Feishu.SendAlertCard(ctx, rec.OpenID, loc, cardData, idem)
				if err != nil {
					s.deps.Metrics.IncDelivery("feishu", "error")
					s.logger.Warn("alerts: feishu alert card send failed", "alert_id", al.ID, "member_id", rec.MemberID, "error", err)
				} else {
					s.deps.Metrics.IncDelivery("feishu", "ok")
					if msgID != "" {
						s.deps.Feishu.TrackAlertCard(al.ID, msgID, loc)
					}
				}
			case sendDigest:
				idem := fmt.Sprintf("alert:digest:%s:%d", rec.MemberID, now.Truncate(time.Hour).Unix())
				if err := s.deps.Feishu.SendDigestCard(ctx, rec.OpenID, loc, suppressed, idem); err != nil {
					s.deps.Metrics.IncDelivery("feishu", "error")
				} else {
					s.deps.Metrics.IncDelivery("feishu", "throttled")
				}
			default:
				s.deps.Metrics.IncDelivery("feishu", "throttled")
			}
		}

		if s.deps.Push != nil {
			err := s.deps.Push.SendPush(ctx, PushMessage{
				MemberID:        rec.MemberID,
				AlertID:         al.ID,
				Kind:            al.Kind,
				Severity:        al.Severity,
				TitleKey:        al.TitleKey,
				TitleEN:         spec.TitleEN,
				TitleZhHans:     spec.TitleZhHans,
				SubjectRef:      al.SubjectRef,
				EscalationLevel: al.EscalationLevel,
			})
			if err != nil {
				s.deps.Metrics.IncDelivery("push", "error")
				s.logger.Warn("alerts: push delivery failed", "alert_id", al.ID, "member_id", rec.MemberID, "error", err)
			} else {
				s.deps.Metrics.IncDelivery("push", "ok")
			}
		}
	}
}

func (s *Service) checkStormQuota(memberID string, now time.Time) (allow, sendDigest bool, suppressed int) {
	if s.cfg.MaxCardsPerHour < 0 {
		return true, false, 0
	}
	s.stormMu.Lock()
	defer s.stormMu.Unlock()

	b := s.storms[memberID]
	if b == nil {
		b = &stormBucket{}
		s.storms[memberID] = b
	}
	cutoff := now.Add(-time.Hour)
	kept := b.sentAt[:0]
	for _, ts := range b.sentAt {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	b.sentAt = kept
	if len(b.sentAt) < s.cfg.MaxCardsPerHour {
		b.sentAt = append(b.sentAt, now)
		b.suppressed = 0
		return true, false, 0
	}
	b.suppressed++
	if b.lastDigestSent.IsZero() || now.Sub(b.lastDigestSent) >= time.Hour {
		b.lastDigestSent = now
		return false, true, b.suppressed
	}
	return false, false, b.suppressed
}

func (s *Service) requireAdminActor(ctx context.Context, actorID string) error {
	if strings.TrimSpace(actorID) == "" {
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	status, isAdmin, err := s.checkActorStatusAndAdmin(ctx, actorID)
	if err != nil {
		return err
	}
	if status != "active" {
		return newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	if !isAdmin {
		return newError(ErrRoleDenied, "alert inbox requires admin or super_admin", nil)
	}
	return nil
}

func (s *Service) checkActorStatusAndAdmin(ctx context.Context, actorID string) (string, bool, error) {
	var status string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, actorID).Scan(&status)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, newError(ErrUnauthenticated, fmt.Sprintf("member %q not found", actorID), err)
	}
	if err != nil {
		return "", false, fmt.Errorf("alerts: read actor %s: %w", actorID, err)
	}
	if s.deps.Roles == nil {
		return status, false, nil
	}
	isAdmin, rerr := s.deps.Roles.IsAdmin(ctx, actorID)
	if rerr != nil {
		return "", false, fmt.Errorf("alerts: check admin role for %s: %w", actorID, rerr)
	}
	return status, isAdmin, nil
}

func (s *Service) loadMemberContact(ctx context.Context, memberID string) (recipientContact, bool, error) {
	var (
		c      recipientContact
		status string
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT id, name, COALESCE(feishu_open_id, ''), COALESCE(language, 'zh-Hans'), status
			FROM member WHERE id = ?`, memberID).Scan(&c.MemberID, &c.Name, &c.OpenID, &c.Language, &status)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return recipientContact{}, false, nil
	}
	if err != nil {
		return recipientContact{}, false, fmt.Errorf("alerts: load member %s: %w", memberID, err)
	}
	return c, status == "active", nil
}

func (s *Service) loadActiveAdminContacts(ctx context.Context) ([]recipientContact, error) {
	if s.deps.Roles == nil {
		return nil, nil
	}
	ids, err := s.deps.Roles.ListActiveAdminIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("alerts: list active admins: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	cp := append([]string(nil), ids...)
	slices.Sort(cp)
	cp = slices.Compact(cp)

	out := make([]recipientContact, 0, len(cp))
	err = s.store.Read(ctx, func(r *store.Reader) error {
		for _, id := range cp {
			var c recipientContact
			err := r.QueryRowContext(ctx, `
				SELECT id, name, COALESCE(feishu_open_id, ''), COALESCE(language, 'zh-Hans')
				FROM member
				WHERE id = ? AND status = 'active'`, id).Scan(&c.MemberID, &c.Name, &c.OpenID, &c.Language)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("alerts: load admin %s: %w", id, err)
			}
			out = append(out, c)
		}
		return nil
	})
	return out, err
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if txAud, ok := s.deps.Audit.(TxAuditSink); ok {
		return txAud.RecordTx(ctx, w, ev)
	}
	return nil
}

const alertSelectSQL = `
SELECT a.id, a.kind, a.severity, a.source, COALESCE(a.subject_ref, ''), a.title_key, a.params_json,
       a.created_at, a.last_seen_at, a.count,
       COALESCE(a.routed_to, ''), COALESCE(mr.name, ''),
       a.escalation_level, a.next_escalation_at,
       COALESCE(a.assigned_to, ''), COALESCE(ma.name, ''),
       COALESCE(a.acked_by, ''), COALESCE(mk.name, ''), a.acked_at,
       COALESCE(a.resolved_by, ''), COALESCE(ms.name, ''), a.resolved_at,
       COALESCE(a.note, ''), a.dedupe_key
FROM alert a
LEFT JOIN member mr ON mr.id = a.routed_to
LEFT JOIN member ma ON ma.id = a.assigned_to
LEFT JOIN member mk ON mk.id = a.acked_by
LEFT JOIN member ms ON ms.id = a.resolved_by`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAlertRow(sc rowScanner) (Alert, error) {
	var (
		al         Alert
		paramsJSON string
		nextEsc    sql.NullInt64
		ackedAt    sql.NullInt64
		resolvedAt sql.NullInt64
	)
	if err := sc.Scan(
		&al.ID, &al.Kind, &al.Severity, &al.Source, &al.SubjectRef, &al.TitleKey, &paramsJSON,
		&al.CreatedAt, &al.LastSeenAt, &al.Count,
		&al.RoutedTo, &al.RoutedToName,
		&al.EscalationLevel, &nextEsc,
		&al.AssignedTo, &al.AssignedToName,
		&al.AckedBy, &al.AckedByName, &ackedAt,
		&al.ResolvedBy, &al.ResolvedByName, &resolvedAt,
		&al.Note, &al.DedupeKey,
	); err != nil {
		return Alert{}, err
	}
	if nextEsc.Valid {
		v := nextEsc.Int64
		al.NextEscalationAt = &v
	}
	if ackedAt.Valid {
		v := ackedAt.Int64
		al.AckedAt = &v
	}
	if resolvedAt.Valid {
		v := resolvedAt.Int64
		al.ResolvedAt = &v
	}
	if al.ResolvedBy == "system" && al.ResolvedByName == "" {
		al.ResolvedByName = "System"
	}
	if strings.TrimSpace(paramsJSON) != "" && paramsJSON != "{}" {
		var m map[string]string
		if err := json.Unmarshal([]byte(paramsJSON), &m); err == nil {
			al.Params = m
		}
	}
	return al, nil
}

func loadAlertByIDSQL(ctx context.Context, q sqlQuerier, id string) (Alert, error) {
	row := q.QueryRowContext(ctx, alertSelectSQL+` WHERE a.id = ?`, id)
	al, err := scanAlertRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Alert{}, newError(ErrNotFound, fmt.Sprintf("alert %q not found", id), err)
	}
	if err != nil {
		return Alert{}, fmt.Errorf("alerts: load alert %s: %w", id, err)
	}
	return al, nil
}

func loadOpenByDedupeKeySQL(ctx context.Context, q sqlQuerier, dedupeKey string) (Alert, bool, error) {
	row := q.QueryRowContext(ctx, alertSelectSQL+` WHERE a.dedupe_key = ? AND a.resolved_at IS NULL LIMIT 1`, dedupeKey)
	al, err := scanAlertRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Alert{}, false, nil
	}
	if err != nil {
		return Alert{}, false, fmt.Errorf("alerts: load open alert by dedupe_key: %w", err)
	}
	return al, true, nil
}

func loadRecentlyResolvedByDedupeKeySQL(ctx context.Context, q sqlQuerier, dedupeKey string, cutoffMs int64) (Alert, bool, error) {
	row := q.QueryRowContext(ctx, alertSelectSQL+`
		WHERE a.dedupe_key = ? AND a.resolved_at IS NOT NULL AND a.resolved_at > ?
		ORDER BY a.resolved_at DESC
		LIMIT 1`, dedupeKey, cutoffMs)
	al, err := scanAlertRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Alert{}, false, nil
	}
	if err != nil {
		return Alert{}, false, fmt.Errorf("alerts: load recent resolved alert: %w", err)
	}
	return al, true, nil
}

func queryCountsSQL(ctx context.Context, q sqlQuerier) (Counts, error) {
	rows, err := q.QueryContext(ctx, `SELECT severity, acked_at FROM alert WHERE resolved_at IS NULL`)
	if err != nil {
		return Counts{}, fmt.Errorf("alerts: count open alerts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out Counts
	for rows.Next() {
		var (
			sev     string
			ackedAt sql.NullInt64
		)
		if err := rows.Scan(&sev, &ackedAt); err != nil {
			return Counts{}, err
		}
		out.Open++
		if !ackedAt.Valid {
			out.Unacknowledged++
		}
		switch sev {
		case SeverityCritical:
			out.Critical++
		case SeverityWarning:
			out.Warning++
		case SeverityInfo:
			out.Info++
		}
	}
	return out, rows.Err()
}

func appendAlertEventTx(
	ctx context.Context,
	w *store.Writer,
	eventType string,
	al Alert,
	counts Counts,
	by string,
	clientKind string,
	idemKey string,
) error {
	payload := &v1.AlertPayload{
		Alert:      AlertToProto(al),
		By:         by,
		ClientKind: identity.ClientKindToProto(identity.ClientKind(clientKind)),
		OpenCounts: CountsToProto(counts),
	}
	raw, err := stream.EncodePayload(eventType, payload, idemKey)
	if err != nil {
		return fmt.Errorf("alerts: encode %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, TopicHub, eventType, raw); err != nil {
		return fmt.Errorf("alerts: append %s event: %w", eventType, err)
	}
	return nil
}

func appendAlertRoutedEventTx(ctx context.Context, w *store.Writer, memberID, alertID string, escLevel int32) error {
	if strings.TrimSpace(memberID) == "" {
		return nil
	}
	raw, err := stream.EncodePayload(EventAlertRouted, &v1.AlertRouted{
		AlertId:         alertID,
		EscalationLevel: escLevel,
	}, "")
	if err != nil {
		return fmt.Errorf("alerts: encode %s event: %w", EventAlertRouted, err)
	}
	if _, err := w.AppendEvent(ctx, "me:"+memberID, EventAlertRouted, raw); err != nil {
		return fmt.Errorf("alerts: append %s event: %w", EventAlertRouted, err)
	}
	return nil
}

func mergeAlertParams(params map[string]string, detail map[string]any) map[string]string {
	if len(params) == 0 && len(detail) == 0 {
		return nil
	}
	raw := make(map[string]any, len(params)+len(detail))
	for k, v := range detail {
		if k = strings.TrimSpace(k); k != "" {
			raw[k] = v
		}
	}
	for k, v := range params {
		if k = strings.TrimSpace(k); k != "" {
			raw[k] = v
		}
	}
	// Scrub any secret-looking keys/values before persisting to SQLite or sending to Feishu.
	redacted := audit.RedactDetails(raw)
	out := make(map[string]string, len(redacted))
	for k, v := range redacted {
		if v == nil {
			continue
		}
		switch tv := v.(type) {
		case string:
			out[k] = tv
		default:
			if b, err := json.Marshal(tv); err == nil {
				out[k] = string(b)
			} else {
				out[k] = fmt.Sprint(tv)
			}
		}
	}
	return out
}

func mergeStringMaps(base, overlay map[string]string) map[string]string {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func marshalParamsJSON(params map[string]string) (string, error) {
	if len(params) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(params)
	if err != nil {
		return "", fmt.Errorf("alerts: marshal params: %w", err)
	}
	return string(b), nil
}

func alertMatchesQuery(al Alert, qLower string) bool {
	if strings.Contains(strings.ToLower(al.Kind), qLower) ||
		strings.Contains(strings.ToLower(al.Source), qLower) ||
		strings.Contains(strings.ToLower(al.SubjectRef), qLower) ||
		strings.Contains(strings.ToLower(al.TitleKey), qLower) ||
		strings.Contains(strings.ToLower(al.Note), qLower) ||
		strings.Contains(strings.ToLower(al.DedupeKey), qLower) ||
		strings.Contains(strings.ToLower(al.RoutedToName), qLower) ||
		strings.Contains(strings.ToLower(al.AssignedToName), qLower) {
		return true
	}
	if spec, ok := LookupKind(al.Kind); ok {
		if strings.Contains(strings.ToLower(spec.TitleEN), qLower) ||
			strings.Contains(strings.ToLower(spec.TitleZhHans), qLower) {
			return true
		}
	}
	for k, v := range al.Params {
		if strings.Contains(strings.ToLower(k), qLower) || strings.Contains(strings.ToLower(v), qLower) {
			return true
		}
	}
	return false
}

func contactMemberIDs(list []recipientContact) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, c := range list {
		out = append(out, c.MemberID)
	}
	return out
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}
