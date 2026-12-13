package settings

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Exclusive window defaults and constraints (R12, R37, Dev Plan §3.13, §19.18).
// Clock defaults live strictly in the setting default value — never hardcoded in user-visible strings (Dev Plan §16.11).
const (
	defaultWindowStart = "01:00"
	defaultWindowEnd   = "05:00"
	defaultWindowTZ    = "hub_local"

	minWindowMinutes = 60  // 1 hour
	maxWindowMinutes = 480 // 8 hours
	windowStepMin    = 15  // 15-minute step

	cleanupNightlyOffsetMin = 90  // +1h 30m after window start (R12)
	cleanupSundayOffsetMin  = 150 // +2h 30m after window start on Sunday (R12)
	restoreDrillAfterEndMin = 30  // +30m after window end on first Sunday (R12)

	weeklyBackupWeekday = time.Sunday
	weeklyBackupMinute  = 3*60 + 10 // Sunday 03:10
)

// Derived job names matching settings.proto UpdateSettingsResponse.derived_times and
// contracts/conformance/09_hub_profile_alerts_onduty.json.
const (
	DerivedJobCleanupNightly = "cleanup_nightly"
	DerivedJobCleanupSunday  = "cleanup_sunday"
	DerivedJobRestoreDrill   = "restore_drill"
)

// Window field validation sub-reasons (contracts/errors.md window_invalid).
const (
	WindowErrInvalidTime    = "invalid_time"
	WindowErrStartEqualsEnd = "start_equals_end"
	WindowErrTooShort       = "too_short"
	WindowErrTooLong        = "too_long"
	WindowErrBadDays        = "bad_days"
	WindowErrInvalidTZ      = "invalid_tz"
)

// DefaultExclusiveWindow returns the v6 default value for `buildq.exclusive_window` (R37).
func DefaultExclusiveWindow() ExclusiveWindow {
	return ExclusiveWindow{
		Enabled: true,
		Start:   defaultWindowStart,
		End:     defaultWindowEnd,
		Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
		TZ:      defaultWindowTZ,
	}
}

// ValidateExclusiveWindow validates and normalizes cfg per R37 and Dev Plan §3.13:
//   - start & end are HH:MM (00:00..23:45) on a 15-minute step (:00, :15, :30, :45)
//   - start differs from end (start_equals_end)
//   - duration (crossing midnight allowed) is 1 to 8 hours (too_short / too_long)
//   - days is non-empty and contains valid mon..sun entries (bad_days), deduplicated in Mon..Sun order
//   - tz is "hub_local" in v6 (empty defaults to "hub_local"; any other value fails with invalid_tz)
//   - non-blocking warning `window_overlaps_weekly_backup` when an enabled window overlaps Sunday 03:10
//     (never a refusal).
func ValidateExclusiveWindow(cfg ExclusiveWindow) (normalized ExclusiveWindow, derived map[string]string, warnings []string, err error) {
	var fields []FieldError

	startMin, startCanon, okStart := parseStepClock(cfg.Start)
	if !okStart {
		fields = append(fields, FieldError{
			Field:   "start",
			Reason:  WindowErrInvalidTime,
			Message: "start must be HH:MM on a 15-minute step",
		})
	}
	endMin, endCanon, okEnd := parseStepClock(cfg.End)
	if !okEnd {
		fields = append(fields, FieldError{
			Field:   "end",
			Reason:  WindowErrInvalidTime,
			Message: "end must be HH:MM on a 15-minute step",
		})
	}

	lengthMin := 0
	if okStart && okEnd {
		if startMin == endMin {
			fields = append(fields, FieldError{
				Field:   "end",
				Reason:  WindowErrStartEqualsEnd,
				Message: "start and end must differ",
			})
		} else {
			lengthMin = (endMin - startMin + 1440) % 1440
			if lengthMin < minWindowMinutes {
				fields = append(fields, FieldError{
					Field:   "end",
					Reason:  WindowErrTooShort,
					Message: "window must be at least 1 hour long",
				})
			} else if lengthMin > maxWindowMinutes {
				fields = append(fields, FieldError{
					Field:   "end",
					Reason:  WindowErrTooLong,
					Message: "window must be at most 8 hours long",
				})
			}
		}
	}

	normDays, weekdays, okDays := normalizeWindowDays(cfg.Days)
	if !okDays || len(normDays) == 0 {
		fields = append(fields, FieldError{
			Field:   "days",
			Reason:  WindowErrBadDays,
			Message: "days must be a non-empty list of weekdays (mon..sun)",
		})
	}

	tz := strings.TrimSpace(cfg.TZ)
	if tz == "" {
		tz = defaultWindowTZ
	}
	if tz != defaultWindowTZ {
		fields = append(fields, FieldError{
			Field:   "tz",
			Reason:  WindowErrInvalidTZ,
			Message: "tz must be hub_local in v6",
		})
	}

	if len(fields) > 0 {
		return ExclusiveWindow{}, nil, nil, newWindowInvalidError("exclusive window setting failed validation", fields...)
	}

	normalized = ExclusiveWindow{
		Enabled: cfg.Enabled,
		Start:   startCanon,
		End:     endCanon,
		Days:    normDays,
		TZ:      tz,
	}

	derived = DeriveWindowTimes(normalized)

	if normalized.Enabled {
		if windowOverlapsWeeklyBackup(startMin, endMin, weekdays) {
			warnings = append(warnings, WarnWindowOverlapsWeeklyBackup)
		}
		if lengthMin < cleanupNightlyOffsetMin || lengthMin < cleanupSundayOffsetMin {
			warnings = append(warnings, WarnWindowCleanupAfterEnd)
		}
	}

	return normalized, derived, warnings, nil
}

// DeriveWindowTimes computes the R12 window-relative schedule clock times (`cleanup_nightly`,
// `cleanup_sunday`, `restore_drill`). When cfg.Enabled is false, standard fallback offsets are
// derived from DefaultExclusiveWindow.
func DeriveWindowTimes(cfg ExclusiveWindow) map[string]string {
	base := cfg
	if !cfg.Enabled {
		base = DefaultExclusiveWindow()
	}
	startMin, _, okS := parseStepClock(base.Start)
	endMin, _, okE := parseStepClock(base.End)
	if !okS || !okE {
		def := DefaultExclusiveWindow()
		startMin, _, _ = parseStepClock(def.Start)
		endMin, _, _ = parseStepClock(def.End)
	}
	return map[string]string{
		DerivedJobCleanupNightly: formatClockMinutes(startMin + cleanupNightlyOffsetMin),
		DerivedJobCleanupSunday:  formatClockMinutes(startMin + cleanupSundayOffsetMin),
		DerivedJobRestoreDrill:   formatClockMinutes(endMin + restoreDrillAfterEndMin),
	}
}

func parseStepClock(raw string) (minutes int, canonical string, ok bool) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, "", false
	}
	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil {
		return 0, "", false
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, "", false
	}
	if m%windowStepMin != 0 {
		return 0, "", false
	}
	return h*60 + m, fmt.Sprintf("%02d:%02d", h, m), true
}

func formatClockMinutes(total int) string {
	m := ((total % 1440) + 1440) % 1440
	return fmt.Sprintf("%02d:%02d", m/60, m%60)
}

var canonicalDayOrder = []struct {
	token   string
	weekday time.Weekday
}{
	{"mon", time.Monday},
	{"tue", time.Tuesday},
	{"wed", time.Wednesday},
	{"thu", time.Thursday},
	{"fri", time.Friday},
	{"sat", time.Saturday},
	{"sun", time.Sunday},
}

func normalizeWindowDays(raw []string) ([]string, []time.Weekday, bool) {
	if len(raw) == 0 {
		return nil, nil, false
	}
	seen := make(map[time.Weekday]bool, len(raw))
	for _, entry := range raw {
		wd, ok := parseDayToken(entry)
		if !ok {
			return nil, nil, false
		}
		seen[wd] = true
	}
	days := make([]string, 0, len(seen))
	wds := make([]time.Weekday, 0, len(seen))
	for _, item := range canonicalDayOrder {
		if seen[item.weekday] {
			days = append(days, item.token)
			wds = append(wds, item.weekday)
		}
	}
	return days, wds, true
}

func parseDayToken(s string) (time.Weekday, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "mon":
		return time.Monday, true
	case "tue":
		return time.Tuesday, true
	case "wed":
		return time.Wednesday, true
	case "thu":
		return time.Thursday, true
	case "fri":
		return time.Friday, true
	case "sat":
		return time.Saturday, true
	case "sun":
		return time.Sunday, true
	default:
		return 0, false
	}
}

func windowOverlapsWeeklyBackup(startMin, endMin int, weekdays []time.Weekday) bool {
	for _, wd := range weekdays {
		if endMin > startMin {
			if wd == weeklyBackupWeekday && weeklyBackupMinute >= startMin && weeklyBackupMinute < endMin {
				return true
			}
		} else {
			// Crosses midnight: [startMin, 1440) on wd and [0, endMin) on next weekday.
			if wd == weeklyBackupWeekday && weeklyBackupMinute >= startMin && weeklyBackupMinute < 1440 {
				return true
			}
			nextWD := time.Weekday((int(wd) + 1) % 7)
			if endMin > 0 && nextWD == weeklyBackupWeekday && weeklyBackupMinute >= 0 && weeklyBackupMinute < endMin {
				return true
			}
		}
	}
	return false
}
