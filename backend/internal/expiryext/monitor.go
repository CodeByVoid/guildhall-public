package expiryext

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

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Deps bundles dependencies for Monitor.
type Deps struct {
	Store           *store.Store
	Alerts          AlertRaiser
	Sources         []ExpiriesSource
	Memberships     MembershipReader
	WindowsProvider WindowsProviderReader
	ReleaseManagers ReleaseManagerLister
	Audit           AuditSink
	Now             func() time.Time
}

// Monitor runs the WP-502 extended expiry and renewal sweep over ops items, confirmed Apple/Google
// memberships, domains, Tailscale node keys, GitHub App private keys, Feishu app secret rotation
// dates, and Windows code-signing certificates.
type Monitor struct {
	deps Deps
	now  func() time.Time
}

// New constructs an extended expiry Monitor.
func New(deps Deps) (*Monitor, error) {
	if deps.Store == nil {
		return nil, errors.New("expiryext: store is required")
	}
	if deps.Alerts == nil {
		return nil, errors.New("expiryext: Alerts raiser is required")
	}
	if deps.Memberships == nil {
		deps.Memberships = SQLiteMembershipReader{Store: deps.Store}
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Monitor{deps: deps, now: nowFn}, nil
}

// Run mirrors all extended expiry items into SQLite `credential_expiries`, evaluates T-30/-14/-7/-1
// and expired thresholds against `notified_levels`, emits each newly crossed notice ONCE through
// `alerts.Service.Raise` (`signing_expiry`), and handles V6 Windows informational state
// (`none` / `self_signed_test` -> "No production certificate configured", never alert > info).
func (m *Monitor) Run(ctx context.Context) (*RunResult, error) {
	nowUTC := m.now().UTC()

	// 1. Collect items from ops sources, confirmed developer_account memberships, and Windows provider.
	items, winInfoRow, clearWindowsRow, err := m.collectItems(ctx)
	if err != nil {
		return nil, err
	}

	// 2. Resolve active release managers (non-fatal if unavailable).
	var rmIDs []string
	if m.deps.ReleaseManagers != nil {
		if ids, rerr := m.deps.ReleaseManagers.ListActiveReleaseManagerIDs(ctx); rerr == nil {
			rmIDs = ids
		}
	}

	// 3. Upsert into SQLite `credential_expiries`, preserving notified_levels when expires_at is
	// unchanged and resetting notified_levels when an item is renewed.
	notifiedByID := make(map[string][]string, len(items))
	err = m.deps.Store.Tx(ctx, func(w *store.Writer) error {
		if clearWindowsRow {
			if _, derr := w.ExecContext(ctx, `DELETE FROM credential_expiries WHERE id = ?`, signer.WindowsCredentialExpiryID); derr != nil {
				return fmt.Errorf("expiryext: delete stale windows row: %w", derr)
			}
		}
		for _, it := range items {
			if it.Informational || it.ExpiresAt == nil {
				continue
			}
			expMs := it.ExpiresAt.UTC().UnixMilli()
			var (
				existingExp      sql.NullInt64
				existingNotified string
			)
			qerr := w.QueryRowContext(ctx,
				`SELECT expires_at, notified_levels FROM credential_expiries WHERE id = ?`, it.ID).
				Scan(&existingExp, &existingNotified)
			switch {
			case errors.Is(qerr, sql.ErrNoRows):
				if _, ierr := w.ExecContext(ctx, `
					INSERT INTO credential_expiries (id, kind, path, expires_at, notified_levels)
					VALUES (?, ?, ?, ?, '[]')`,
					it.ID, it.Kind, it.Path, expMs); ierr != nil {
					return fmt.Errorf("expiryext: insert credential_expiries %s: %w", it.ID, ierr)
				}
				notifiedByID[it.ID] = nil
			case qerr != nil:
				return fmt.Errorf("expiryext: query credential_expiries %s: %w", it.ID, qerr)
			default:
				changed := !existingExp.Valid || existingExp.Int64 != expMs
				if changed {
					if _, uerr := w.ExecContext(ctx, `
						UPDATE credential_expiries
						SET kind = ?, path = ?, expires_at = ?, notified_levels = '[]'
						WHERE id = ?`,
						it.Kind, it.Path, expMs, it.ID); uerr != nil {
						return fmt.Errorf("expiryext: reset renewed credential_expiries %s: %w", it.ID, uerr)
					}
					notifiedByID[it.ID] = nil
				} else {
					if _, uerr := w.ExecContext(ctx, `
						UPDATE credential_expiries SET kind = ?, path = ? WHERE id = ?`,
						it.Kind, it.Path, it.ID); uerr != nil {
						return fmt.Errorf("expiryext: update credential_expiries %s: %w", it.ID, uerr)
					}
					notifiedByID[it.ID] = decodeLevels(existingNotified)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 4. Evaluate thresholds, raise alerts for newly crossed thresholds via alerts.Service.Raise,
	//    and build the unified expiry timeline.
	result := &RunResult{
		CheckedCount: len(items),
		WindowsState: winInfoRow,
		Timeline:     make([]TimelineRow, 0, len(items)+1),
	}
	if winInfoRow != nil {
		result.Timeline = append(result.Timeline, *winInfoRow)
	}

	updatedNotified := make(map[string][]string)
	for _, it := range items {
		if it.Informational || it.ExpiresAt == nil {
			continue
		}
		expUTC := it.ExpiresAt.UTC()
		expMs := expUTC.UnixMilli()
		daysRem := daysUntil(nowUTC, expUTC)
		level := thresholdLevelForDays(daysRem)
		notified := append([]string(nil), notifiedByID[it.ID]...)

		if level != "" && !slices.Contains(notified, level) {
			sev := severityForLevel(level)
			params := map[string]string{
				"item_id":        it.ID,
				"kind":           it.Kind,
				"path":           it.Path,
				"level":          level,
				"days_remaining": strconv.Itoa(daysRem),
				"expires_at":     expUTC.Format("2006-01-02"),
			}
			if it.Owner != "" {
				params["owner"] = it.Owner
			}
			if it.RenewURLLabel != "" {
				params["renew_url_label"] = it.RenewURLLabel
			}
			if len(rmIDs) > 0 {
				params["release_manager_ids"] = strings.Join(rmIDs, ",")
			}

			raised, rerr := m.deps.Alerts.Raise(ctx, alerts.RaiseInput{
				Kind:       alerts.KindSigningExpiry,
				Severity:   sev,
				Source:     "expiryext",
				SubjectRef: it.ID,
				DedupeKey:  fmt.Sprintf("signing_expiry:%s:%s", it.ID, level),
				Params:     params,
			})
			if rerr != nil {
				return nil, fmt.Errorf("expiryext: raise signing_expiry alert for %s: %w", it.ID, rerr)
			}
			notified = append(notified, level)
			updatedNotified[it.ID] = notified
			result.Notices = append(result.Notices, Notice{
				ItemID:            it.ID,
				Kind:              it.Kind,
				Level:             level,
				Severity:          sev,
				DaysRemaining:     daysRem,
				ExpiresAtMs:       expMs,
				AlertID:           raised.Alert.ID,
				AlertKind:         raised.Alert.Kind,
				RoutedTo:          raised.Alert.RoutedTo,
				ReleaseManagerIDs: append([]string(nil), rmIDs...),
			})
		}

		tlLevel := level
		if tlLevel == "" {
			tlLevel = "ok"
		}
		dCopy := daysRem
		eCopy := expMs
		result.Timeline = append(result.Timeline, TimelineRow{
			ID:             it.ID,
			Kind:           it.Kind,
			Path:           it.Path,
			Owner:          it.Owner,
			RenewURLLabel:  it.RenewURLLabel,
			ExpiresAtMs:    &eCopy,
			DaysRemaining:  &dCopy,
			Level:          tlLevel,
			NotifiedLevels: notified,
		})
	}

	// 5. Persist updated notified_levels so re-runs at the same threshold produce 0 duplicates.
	if len(updatedNotified) > 0 {
		err = m.deps.Store.Tx(ctx, func(w *store.Writer) error {
			for id, levels := range updatedNotified {
				raw, merr := json.Marshal(levels)
				if merr != nil {
					return merr
				}
				if _, uerr := w.ExecContext(ctx,
					`UPDATE credential_expiries SET notified_levels = ? WHERE id = ?`,
					string(raw), id); uerr != nil {
					return fmt.Errorf("expiryext: persist notified_levels for %s: %w", id, uerr)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	// Sort timeline deterministically (expiring soonest first, informational rows last).
	sort.Slice(result.Timeline, func(i, j int) bool {
		a, b := result.Timeline[i], result.Timeline[j]
		if a.Informational != b.Informational {
			return !a.Informational
		}
		if a.ExpiresAtMs != nil && b.ExpiresAtMs != nil && *a.ExpiresAtMs != *b.ExpiresAtMs {
			return *a.ExpiresAtMs < *b.ExpiresAtMs
		}
		return a.ID < b.ID
	})

	if m.deps.Audit != nil {
		_ = m.deps.Audit.Record(ctx, "system", AuditActionExtendedMonitorRun, "credential_expiries", map[string]any{
			"checked_count": len(items),
			"notices_count": len(result.Notices),
			"windows_info":  winInfoRow != nil,
		})
	}

	return result, nil
}

func (m *Monitor) collectItems(ctx context.Context) ([]TrackedItem, *TimelineRow, bool, error) {
	byID := make(map[string]TrackedItem)

	// 1. Confirmed Apple & Google developer_account memberships (Master Plan Part 23.2 V6).
	if m.deps.Memberships != nil {
		memberships, err := m.deps.Memberships.ListConfirmedMemberships(ctx)
		if err != nil {
			return nil, nil, false, fmt.Errorf("expiryext: list confirmed memberships: %w", err)
		}
		for _, dm := range memberships {
			if dm.ExpiresAt == nil {
				continue
			}
			kind := KindAppleMembership
			if dm.Platform == "google_play" {
				kind = KindGoogleMembership
			}
			id := fmt.Sprintf("%s:%s", kind, dm.AccountKey)
			byID[id] = TrackedItem{
				ID:            id,
				Kind:          kind,
				Path:          fmt.Sprintf("developer_account/%s/%s", dm.Platform, dm.AccountKey),
				Platform:      dm.Platform,
				Owner:         dm.Owner,
				RenewURLLabel: "P19 › Developer info and signing",
				ExpiresAt:     dm.ExpiresAt,
			}
		}
	}

	// 2. Ops expiry sources (`ops/expiries.yaml`, Tailscale keys, domains, GitHub App keys, Feishu secrets).
	for _, src := range m.deps.Sources {
		if src == nil {
			continue
		}
		entries, err := src.LoadOpsExpiries(ctx)
		if err != nil {
			return nil, nil, false, err
		}
		for _, e := range entries {
			id := strings.TrimSpace(e.ID)
			if id == "" {
				continue
			}
			exp, err := resolveEntryExpiry(e)
			if err != nil {
				return nil, nil, false, fmt.Errorf("expiryext: entry %q: %w", id, err)
			}
			kind := normalizeOpsKind(e.Kind)
			path := strings.TrimSpace(e.Path)
			if path == "" {
				path = "ops/expiries.yaml#" + id
			}
			byID[id] = TrackedItem{
				ID:            id,
				Kind:          kind,
				Path:          path,
				AppKey:        e.AppKey,
				Platform:      e.Platform,
				Owner:         e.Owner,
				RenewURLLabel: e.RenewURLLabel,
				ExpiresAt:     &exp,
			}
		}
	}

	// 3. Windows signing provider state (V6 R45, Part 23.2).
	var (
		winInfoRow      *TimelineRow
		clearWindowsRow bool
	)
	if m.deps.WindowsProvider != nil {
		ws, err := m.deps.WindowsProvider.ReadWindowsProvider(ctx)
		if err != nil {
			return nil, nil, false, fmt.Errorf("expiryext: read windows provider: %w", err)
		}
		prov := strings.TrimSpace(ws.Provider)
		if prov == "" || prov == signer.WindowsProviderNone || prov == signer.WindowsProviderSelfSignedTest {
			clearWindowsRow = true
			winInfoRow = &TimelineRow{
				ID:            signer.WindowsCredentialExpiryID,
				Kind:          KindWindowsCert,
				Path:          "signing.windows.provider:" + nonEmpty(prov, signer.WindowsProviderNone),
				Level:         "info",
				Informational: true,
				StateTextEN:   NoProductionCertEN,
				StateTextZH:   NoProductionCertZH,
				NextStepEN:    NoProductionCertNextEN,
				NextStepZH:    NoProductionCertNextZH,
			}
		} else if ws.ExpiresAt != nil {
			byID[signer.WindowsCredentialExpiryID] = TrackedItem{
				ID:            signer.WindowsCredentialExpiryID,
				Kind:          KindWindowsCert,
				Path:          nonEmpty(ws.Path, "windows/certs/production.pfx.sops"),
				Platform:      "windows",
				RenewURLLabel: "P19 › Developer info and signing",
				ExpiresAt:     ws.ExpiresAt,
			}
		}
	}

	items := make([]TrackedItem, 0, len(byID))
	for _, it := range byID {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, winInfoRow, clearWindowsRow, nil
}

func resolveEntryExpiry(e OpsExpiryEntry) (time.Time, error) {
	if strings.TrimSpace(e.Expires) != "" {
		return ParseExpiryDate(e.Expires)
	}
	baseRaw := strings.TrimSpace(e.LastRotated)
	if baseRaw == "" {
		baseRaw = strings.TrimSpace(e.Created)
	}
	if baseRaw != "" && strings.TrimSpace(e.RotateEvery) != "" {
		base, err := ParseExpiryDate(baseRaw)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse base date %q: %w", baseRaw, err)
		}
		dur, err := ParseRotationDuration(e.RotateEvery)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse rotate_every %q: %w", e.RotateEvery, err)
		}
		return base.Add(dur).UTC(), nil
	}
	return time.Time{}, errors.New("either expires or (last_rotated/created + rotate_every) is required")
}

func normalizeOpsKind(raw string) string {
	k := strings.TrimSpace(raw)
	if k == "" {
		return "ops.other"
	}
	if k == KindWindowsCert || strings.HasPrefix(k, "ops.") {
		return k
	}
	return "ops." + k
}

func daysUntil(nowUTC, expiresUTC time.Time) int {
	diff := expiresUTC.Sub(nowUTC)
	if diff <= 0 {
		return int(math.Floor(diff.Hours() / 24))
	}
	return int(math.Ceil(diff.Hours() / 24))
}

func thresholdLevelForDays(days int) string {
	switch {
	case days <= 0:
		return LevelExpired
	case days <= 1:
		return LevelT1
	case days <= 7:
		return LevelT7
	case days <= 14:
		return LevelT14
	case days <= 30:
		return LevelT30
	default:
		return ""
	}
}

func severityForLevel(level string) string {
	switch level {
	case LevelExpired, LevelT1:
		return alerts.SeverityCritical
	case LevelT7:
		return alerts.SeverityWarning
	default:
		return alerts.SeverityInfo
	}
}

func decodeLevels(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}
