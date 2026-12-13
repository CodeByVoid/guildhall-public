package onduty

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
)

func resolveLocation(tz string, hubLoc *time.Location) (*time.Location, string, error) {
	if hubLoc == nil {
		hubLoc = time.Local
	}
	trimmed := strings.TrimSpace(tz)
	if trimmed == "" || trimmed == DefaultTimezone {
		return hubLoc, DefaultTimezone, nil
	}
	loc, err := time.LoadLocation(trimmed)
	if err != nil {
		return nil, "", fieldError("roster.timezone", "invalid_timezone", fmt.Sprintf("invalid timezone %q: %v", trimmed, err))
	}
	return loc, trimmed, nil
}

func parseHandoffTime(raw string) (hour, minute int, normalized string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 9, 0, DefaultHandoffTime, nil
	}
	parts := strings.Split(trimmed, ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, 0, "", fieldError("roster.handoff_time", "invalid_handoff_time", fmt.Sprintf("handoff_time %q must be HH:MM (24-hour)", raw))
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, "", fieldError("roster.handoff_time", "invalid_handoff_time", fmt.Sprintf("handoff_time %q must be HH:MM between 00:00 and 23:59", raw))
	}
	return h, m, fmt.Sprintf("%02d:%02d", h, m), nil
}

func parseStartDate(raw string, now time.Time, loc *time.Location) (year int, month time.Month, day int, normalized string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		localNow := now.In(loc)
		y, m, d := localNow.Date()
		return y, m, d, fmt.Sprintf("%04d-%02d-%02d", y, int(m), d), nil
	}
	parsed, perr := time.Parse("2006-01-02", trimmed)
	if perr != nil {
		return 0, 0, 0, "", fieldError("roster.weekly_start_date", "invalid_start_date", fmt.Sprintf("weekly_start_date %q must be YYYY-MM-DD", raw))
	}
	y, m, d := parsed.Date()
	return y, m, d, fmt.Sprintf("%04d-%02d-%02d", y, int(m), d), nil
}

// materializeWeeklySlots generates primary (and optional backup) weekly slots covering
// from the week containing now through now + weeksAhead weeks (at least weeksAhead full weeks).
func materializeWeeklySlots(
	rosterID string,
	cfg WeeklyConfig,
	handoffTime string,
	tz string,
	hubLoc *time.Location,
	now time.Time,
	weeksAhead int,
) ([]Slot, string, error) {
	if len(cfg.Primary) == 0 {
		return nil, "", fieldError("roster.weekly_primary_member_ids", "empty_primary_list", "weekly rotation requires at least one primary member")
	}
	if weeksAhead <= 0 {
		weeksAhead = MaterializeWeeksAhead
	}
	loc, _, err := resolveLocation(tz, hubLoc)
	if err != nil {
		return nil, "", err
	}
	h, m, _, err := parseHandoffTime(handoffTime)
	if err != nil {
		return nil, "", err
	}
	y, mo, d, normDate, err := parseStartDate(cfg.StartDate, now, loc)
	if err != nil {
		return nil, "", err
	}

	weekStart := func(k int) time.Time {
		return time.Date(y, mo, d+7*k, h, m, 0, 0, loc)
	}

	nowLocal := now.In(loc)
	anchor := weekStart(0)

	k0 := 0
	horizon := anchor.AddDate(0, 0, 7*weeksAhead)
	if !nowLocal.Before(anchor) {
		estDays := int(nowLocal.Sub(anchor) / (24 * time.Hour))
		k0 = estDays / 7
		if k0 < 0 {
			k0 = 0
		}
		for !nowLocal.Before(weekStart(k0 + 1)) {
			k0++
		}
		for k0 > 0 && nowLocal.Before(weekStart(k0)) {
			k0--
		}
		horizon = nowLocal.AddDate(0, 0, 7*weeksAhead)
	}

	var slots []Slot
	for k := k0; ; k++ {
		st := weekStart(k)
		if !st.Before(horizon) && k >= k0+weeksAhead {
			break
		}
		en := weekStart(k + 1)
		if !en.After(st) {
			return nil, "", fieldError("roster.handoff_time", "invalid_handoff_time", "computed weekly slot has non-positive duration")
		}
		pIdx := k % len(cfg.Primary)
		primaryID := cfg.Primary[pIdx]
		startsMs := st.UTC().UnixMilli()
		endsMs := en.UTC().UnixMilli()
		slots = append(slots, Slot{
			ID:       "ods_" + ulid.Make().String(),
			RosterID: rosterID,
			MemberID: primaryID,
			Kind:     SlotKindPrimary,
			StartsAt: startsMs,
			EndsAt:   endsMs,
		})
		if len(cfg.Backup) > 0 {
			bIdx := k % len(cfg.Backup)
			backupID := cfg.Backup[bIdx]
			if backupID == primaryID {
				return nil, "", fieldError(
					"roster.weekly_backup_member_ids",
					"same_primary_and_backup",
					fmt.Sprintf("member %q cannot be both primary and backup in week %d", primaryID, k+1),
				)
			}
			slots = append(slots, Slot{
				ID:       "ods_" + ulid.Make().String(),
				RosterID: rosterID,
				MemberID: backupID,
				Kind:     SlotKindBackup,
				StartsAt: startsMs,
				EndsAt:   endsMs,
			})
		}
		if !en.Before(horizon) && (k-k0+1) >= weeksAhead {
			break
		}
	}
	return slots, normDate, nil
}

// validateSlots enforces slot invariants: valid kind, ends_at > starts_at, no overlapping
// primary slots, no overlapping backup slots, and no member simultaneously primary and backup.
func validateSlots(slots []Slot) error {
	var primaries, backups []Slot
	for i, s := range slots {
		if strings.TrimSpace(s.MemberID) == "" {
			return fieldError(fmt.Sprintf("slots[%d].member_id", i), "member_required", "slot member_id is required")
		}
		if s.EndsAt <= s.StartsAt {
			return fieldError(fmt.Sprintf("slots[%d]", i), "invalid_time_range", "slot ends_at must be strictly after starts_at")
		}
		switch s.Kind {
		case SlotKindPrimary:
			primaries = append(primaries, s)
		case SlotKindBackup:
			backups = append(backups, s)
		default:
			return fieldError(fmt.Sprintf("slots[%d].kind", i), "invalid_slot_kind", fmt.Sprintf("invalid slot kind %q", s.Kind))
		}
	}

	sortByStart := func(a, b Slot) int {
		if a.StartsAt != b.StartsAt {
			if a.StartsAt < b.StartsAt {
				return -1
			}
			return 1
		}
		if a.EndsAt < b.EndsAt {
			return -1
		}
		if a.EndsAt > b.EndsAt {
			return 1
		}
		return strings.Compare(a.MemberID, b.MemberID)
	}
	slices.SortFunc(primaries, sortByStart)
	slices.SortFunc(backups, sortByStart)

	for i := 1; i < len(primaries); i++ {
		prev, cur := primaries[i-1], primaries[i]
		if prev.EndsAt > cur.StartsAt {
			return fieldError(
				"slots",
				"overlapping_primary",
				fmt.Sprintf("primary slots overlap between %s (%d..%d) and %s (%d..%d)",
					prev.MemberID, prev.StartsAt, prev.EndsAt, cur.MemberID, cur.StartsAt, cur.EndsAt),
			)
		}
	}
	for i := 1; i < len(backups); i++ {
		prev, cur := backups[i-1], backups[i]
		if prev.EndsAt > cur.StartsAt {
			return fieldError(
				"slots",
				"overlapping_backup",
				fmt.Sprintf("backup slots overlap between %s (%d..%d) and %s (%d..%d)",
					prev.MemberID, prev.StartsAt, prev.EndsAt, cur.MemberID, cur.StartsAt, cur.EndsAt),
			)
		}
	}
	for _, p := range primaries {
		for _, b := range backups {
			if p.MemberID == b.MemberID && p.StartsAt < b.EndsAt && b.StartsAt < p.EndsAt {
				return fieldError(
					"slots",
					"same_primary_and_backup",
					fmt.Sprintf("member %q cannot hold overlapping primary and backup slots", p.MemberID),
				)
			}
		}
	}
	return nil
}

// detectPrimaryGaps finds every uncovered gap in primary coverage across [windowStartMs, windowEndMs).
func detectPrimaryGaps(slots []Slot, windowStartMs, windowEndMs int64) []GapWarning {
	if windowEndMs <= windowStartMs {
		return nil
	}
	type interval struct {
		start int64
		end   int64
	}
	var covered []interval
	for _, s := range slots {
		if s.Kind != SlotKindPrimary {
			continue
		}
		if s.EndsAt <= windowStartMs || s.StartsAt >= windowEndMs {
			continue
		}
		st := s.StartsAt
		if st < windowStartMs {
			st = windowStartMs
		}
		en := s.EndsAt
		if en > windowEndMs {
			en = windowEndMs
		}
		if en > st {
			covered = append(covered, interval{start: st, end: en})
		}
	}
	slices.SortFunc(covered, func(a, b interval) int {
		if a.start < b.start {
			return -1
		}
		if a.start > b.start {
			return 1
		}
		if a.end < b.end {
			return -1
		}
		if a.end > b.end {
			return 1
		}
		return 0
	})

	var warnings []GapWarning
	cursor := windowStartMs
	for _, iv := range covered {
		if iv.start > cursor {
			warnings = append(warnings, GapWarning{
				StartsAt: cursor,
				EndsAt:   iv.start,
				Message: fmt.Sprintf("No primary on duty from %s to %s: alerts go to all admins",
					time.UnixMilli(cursor).UTC().Format(time.RFC3339),
					time.UnixMilli(iv.start).UTC().Format(time.RFC3339)),
			})
		}
		if iv.end > cursor {
			cursor = iv.end
		}
	}
	if cursor < windowEndMs {
		warnings = append(warnings, GapWarning{
			StartsAt: cursor,
			EndsAt:   windowEndMs,
			Message: fmt.Sprintf("No primary on duty from %s to %s: alerts go to all admins",
				time.UnixMilli(cursor).UTC().Format(time.RFC3339),
				time.UnixMilli(windowEndMs).UTC().Format(time.RFC3339)),
		})
	}
	return warnings
}
