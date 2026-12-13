package scheduler

import (
	"fmt"
	"strings"
	"time"
)

// Default exclusive window values (R37, Dev Plan §3.13, §19.18).
// These constants live ONLY as setting defaults — never hardcode them in user-visible strings (Dev Plan §16.11).
const (
	DefaultWindowStart = "01:00"
	DefaultWindowEnd   = "05:00"
	DefaultWindowTZ    = "hub_local"

	DefaultCleanupL1OffsetMin   = 90  // +1 h 30 min after window start (R12, C20)
	DefaultCleanupL2OffsetMin   = 150 // +2 h 30 min after window start on Sunday (R12, C20)
	DefaultRestoreDrillAfterMin = 30  // +30 min after window end on first Sunday (R12, R56, C20)
	DefaultWindowNoticeBefore   = 30  // -30 min before window start (C20)

	MinWindowMinutes = 60  // 1 hour minimum (R37, Dev Plan §19.18)
	MaxWindowMinutes = 480 // 8 hours maximum (R37, Dev Plan §19.18)
	WindowStepMin    = 15  // 15-minute step (Dev Plan §19.18)
)

// Canonical window validation error and warning codes (contracts/errors.md, Dev Plan §19.18).
const (
	WindowErrInvalidTime    = "invalid_time"
	WindowErrStartEqualsEnd = "start_equals_end"
	WindowErrTooShort       = "too_short"
	WindowErrTooLong        = "too_long"
	WindowErrBadDays        = "bad_days"
	WindowErrInvalidTZ      = "invalid_tz"

	WindowWarnOverlapsWeeklyBackup = "window_overlaps_weekly_backup"
	WindowWarnCleanupAfterEnd      = "window_cleanup_after_end"
	WindowWarnDisabledWhileNeeded  = "window_disabled_while_needed"
)

// WindowConfig is the `buildq.exclusive_window` setting value passed to the scheduler
// (R37, Dev Plan §3.13, settings.proto ExclusiveWindowSetting).
type WindowConfig struct {
	Enabled bool     `json:"enabled"`
	Start   string   `json:"start"` // "HH:MM" in TZ
	End     string   `json:"end"`   // "HH:MM" in TZ
	Days    []string `json:"days"`  // ["mon","tue","wed","thu","fri","sat","sun"]
	TZ      string   `json:"tz"`    // "hub_local" or IANA tz
}

// AllDays returns all seven day tokens in canonical Mon..Sun order.
func AllDays() []string {
	return []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
}

// DefaultWindowConfig returns the v6 default exclusive window setting (R37).
func DefaultWindowConfig() WindowConfig {
	return WindowConfig{
		Enabled: true,
		Start:   DefaultWindowStart,
		End:     DefaultWindowEnd,
		Days:    AllDays(),
		TZ:      DefaultWindowTZ,
	}
}

// Clone returns a deep copy of WindowConfig.
func (w WindowConfig) Clone() WindowConfig {
	cp := w
	if w.Days != nil {
		cp.Days = append([]string(nil), w.Days...)
	}
	return cp
}

// DerivedOffsets configures the window-relative offsets (Master Plan C20 Configuration).
type DerivedOffsets struct {
	CleanupNightlyOffsetMin   int // default 90
	CleanupSundayOffsetMin    int // default 150
	RestoreDrillAfterEndMin   int // default 30
	WindowNoticeBeforeStartMn int // default 30
}

// DefaultDerivedOffsets returns the C20/R12 default offsets.
func DefaultDerivedOffsets() DerivedOffsets {
	return DerivedOffsets{
		CleanupNightlyOffsetMin:   DefaultCleanupL1OffsetMin,
		CleanupSundayOffsetMin:    DefaultCleanupL2OffsetMin,
		RestoreDrillAfterEndMin:   DefaultRestoreDrillAfterMin,
		WindowNoticeBeforeStartMn: DefaultWindowNoticeBefore,
	}
}

func (o DerivedOffsets) withDefaults() DerivedOffsets {
	d := DefaultDerivedOffsets()
	if o.CleanupNightlyOffsetMin > 0 {
		d.CleanupNightlyOffsetMin = o.CleanupNightlyOffsetMin
	}
	if o.CleanupSundayOffsetMin > 0 {
		d.CleanupSundayOffsetMin = o.CleanupSundayOffsetMin
	}
	if o.RestoreDrillAfterEndMin > 0 {
		d.RestoreDrillAfterEndMin = o.RestoreDrillAfterEndMin
	}
	if o.WindowNoticeBeforeStartMn > 0 {
		d.WindowNoticeBeforeStartMn = o.WindowNoticeBeforeStartMn
	}
	return d
}

// DerivedTimes holds the derived "HH:MM" clock times for the three window-relative jobs (R12, C20).
// Map keys match contracts/conformance/09_hub_profile_alerts_onduty.json and settings.proto.
type DerivedTimes struct {
	CleanupNightly string `json:"cleanup_nightly"`
	CleanupSunday  string `json:"cleanup_sunday"`
	RestoreDrill   string `json:"restore_drill"`
}

// Map returns the derived times keyed by canonical entry name (`cleanup_nightly`, `cleanup_sunday`,
// `restore_drill`) matching `UpdateSettingsResponse.derived_times` and `WindowChanged.derived_times`.
func (d DerivedTimes) Map() map[string]string {
	return map[string]string{
		JobCleanupNightly: d.CleanupNightly,
		JobCleanupSunday:  d.CleanupSunday,
		JobRestoreDrill:   d.RestoreDrill,
	}
}

// WindowFieldError is one blocking validation error on WindowConfig.
type WindowFieldError struct {
	Field  string
	Reason string // contracts/errors.md window_invalid reason
}

// WindowWarning is a non-blocking warning surfaced to the P18 window editor (Dev Plan §19.18).
type WindowWarning struct {
	Code string
	Args map[string]string
}

// WindowValidation is the full validation result for a candidate WindowConfig.
type WindowValidation struct {
	Errors       []WindowFieldError
	Warnings     []WindowWarning
	DerivedTimes DerivedTimes
	LengthMin    int
	CrossesNight bool
}

// Valid reports whether no blocking validation errors were found.
func (v WindowValidation) Valid() bool {
	return len(v.Errors) == 0
}

// Err returns an error wrapping ErrInvalidWindow if v has blocking errors, else nil.
func (v WindowValidation) Err() error {
	if len(v.Errors) == 0 {
		return nil
	}
	parts := make([]string, 0, len(v.Errors))
	for _, fe := range v.Errors {
		parts = append(parts, fe.Field+":"+fe.Reason)
	}
	return fmt.Errorf("%w (%s)", ErrInvalidWindow, strings.Join(parts, ", "))
}

// ValidateWindow validates cfg against R37 and Dev Plan §19.18 rules (15-min steps, start != end,
// length 1–8 hours crossing midnight allowed, valid non-empty days when enabled, valid tz) and
// computes non-blocking warnings and preview derived times.
func ValidateWindow(cfg WindowConfig, needed bool, offsets DerivedOffsets) WindowValidation {
	off := offsets.withDefaults()
	var res WindowValidation

	start, errStart := ParseClockTime(cfg.Start)
	if errStart != nil || start.Minute%WindowStepMin != 0 {
		res.Errors = append(res.Errors, WindowFieldError{Field: "start", Reason: WindowErrInvalidTime})
	}
	end, errEnd := ParseClockTime(cfg.End)
	if errEnd != nil || end.Minute%WindowStepMin != 0 {
		res.Errors = append(res.Errors, WindowFieldError{Field: "end", Reason: WindowErrInvalidTime})
	}

	if errStart == nil && errEnd == nil {
		if start == end {
			res.Errors = append(res.Errors, WindowFieldError{Field: "end", Reason: WindowErrStartEqualsEnd})
		} else {
			length := (end.Minutes() - start.Minutes() + 1440) % 1440
			res.LengthMin = length
			res.CrossesNight = end.Minutes() < start.Minutes()
			if length < MinWindowMinutes {
				res.Errors = append(res.Errors, WindowFieldError{Field: "end", Reason: WindowErrTooShort})
			} else if length > MaxWindowMinutes {
				res.Errors = append(res.Errors, WindowFieldError{Field: "end", Reason: WindowErrTooLong})
			}
		}
	}

	weekdays, errDays := parseDayStrings(cfg.Days)
	if errDays != nil || (cfg.Enabled && len(weekdays) == 0) {
		res.Errors = append(res.Errors, WindowFieldError{Field: "days", Reason: WindowErrBadDays})
	}

	if cfg.TZ != "" && cfg.TZ != DefaultWindowTZ {
		if _, err := time.LoadLocation(cfg.TZ); err != nil {
			res.Errors = append(res.Errors, WindowFieldError{Field: "tz", Reason: WindowErrInvalidTZ})
		}
	}

	if !res.Valid() {
		res.DerivedTimes = DeriveWindowTimes(DefaultWindowConfig(), false, off)
		return res
	}

	// Preview derived times show what this window produces when enabled (or defaults when disabled).
	res.DerivedTimes = PreviewDerivedTimes(cfg, off)

	if cfg.Enabled {
		// Warning: overlaps weekly backup (Sunday 03:10; R37, Dev Plan §19.18).
		weeklyBackup := ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Sunday, Hour: 3, Minute: 10}
		if SpecOverlapsWindow(weeklyBackup, cfg) {
			res.Warnings = append(res.Warnings, WindowWarning{
				Code: WindowWarnOverlapsWeeklyBackup,
				Args: map[string]string{"time": "03:10"},
			})
		}
		// Warning: clean-up passes fall after window end (Dev Plan §19.18).
		if res.LengthMin < off.CleanupNightlyOffsetMin || res.LengthMin < off.CleanupSundayOffsetMin {
			res.Warnings = append(res.Warnings, WindowWarning{
				Code: WindowWarnCleanupAfterEnd,
				Args: map[string]string{
					"t1": res.DerivedTimes.CleanupNightly,
					"t2": res.DerivedTimes.CleanupSunday,
				},
			})
		}
	} else if needed {
		res.Warnings = append(res.Warnings, WindowWarning{
			Code: WindowWarnDisabledWhileNeeded,
		})
	}

	return res
}

// DeriveWindowTimes computes the active derived clock times for `cleanup_nightly`, `cleanup_sunday`
// and `restore_drill` (R12, R56, Master Plan C20). When effective is false (window disabled or
// inactive because the hub is standard/plus or has a heavy-capable builder), standard offsets are
// applied to the default window (giving 02:30, 03:30 and 05:30).
func DeriveWindowTimes(cfg WindowConfig, effective bool, offsets DerivedOffsets) DerivedTimes {
	off := offsets.withDefaults()
	base := cfg
	if !effective || !cfg.Enabled {
		base = DefaultWindowConfig()
	}
	start, errS := ParseClockTime(base.Start)
	end, errE := ParseClockTime(base.End)
	if errS != nil || errE != nil {
		base = DefaultWindowConfig()
		start, _ = ParseClockTime(base.Start)
		end, _ = ParseClockTime(base.End)
	}
	c1, _ := start.AddMinutes(off.CleanupNightlyOffsetMin)
	c2, _ := start.AddMinutes(off.CleanupSundayOffsetMin)
	drill, _ := end.AddMinutes(off.RestoreDrillAfterEndMin)
	return DerivedTimes{
		CleanupNightly: c1.String(),
		CleanupSunday:  c2.String(),
		RestoreDrill:   drill.String(),
	}
}

// PreviewDerivedTimes returns the derived times a candidate WindowConfig produces for P18 UI
// preview (when cfg.Enabled is true, derives from cfg.Start/cfg.End; when false, standard times).
func PreviewDerivedTimes(cfg WindowConfig, offsets DerivedOffsets) DerivedTimes {
	return DeriveWindowTimes(cfg, cfg.Enabled, offsets)
}

// windowDaySlice represents a contiguous [startMin, endMin) interval on a single weekday
// (0 <= startMin < endMin <= 1440).
type windowDaySlice struct {
	weekday  time.Weekday
	startMin int
	endMin   int
}

// expandWindowSlices converts a WindowConfig into per-weekday [startMin, endMin) intervals,
// properly splitting midnight-crossing windows across day D and nextDay(D).
func expandWindowSlices(cfg WindowConfig) ([]windowDaySlice, bool) {
	if !cfg.Enabled {
		return nil, false
	}
	start, errS := ParseClockTime(cfg.Start)
	end, errE := ParseClockTime(cfg.End)
	days, errD := parseDayStrings(cfg.Days)
	if errS != nil || errE != nil || errD != nil || len(days) == 0 || start == end {
		return nil, false
	}
	sMin := start.Minutes()
	eMin := end.Minutes()
	slices := make([]windowDaySlice, 0, len(days)*2)
	for _, wd := range days {
		if eMin > sMin {
			slices = append(slices, windowDaySlice{weekday: wd, startMin: sMin, endMin: eMin})
		} else {
			// Crosses midnight: [sMin, 1440) on wd and [0, eMin) on next weekday.
			slices = append(slices, windowDaySlice{weekday: wd, startMin: sMin, endMin: 1440})
			if eMin > 0 {
				nextWD := time.Weekday((int(wd) + 1) % 7)
				slices = append(slices, windowDaySlice{weekday: nextWD, startMin: 0, endMin: eMin})
			}
		}
	}
	return slices, true
}

// SpecOverlapsWindow reports whether any firing of spec falls inside the exclusive window
// `[start, end)` on any configured window day (R12: used to refuse fixed heavy jobs inside the
// window and to warn when the window overlaps Sunday 03:10 weekly backup).
func SpecOverlapsWindow(spec ScheduleSpec, cfg WindowConfig) bool {
	slices, ok := expandWindowSlices(cfg)
	if !ok {
		return false
	}
	switch spec.Cadence {
	case CadenceInterval:
		// Any repeating interval fires continuously across all times of day.
		return spec.Interval > 0
	case CadenceHourly:
		for _, sl := range slices {
			// Check each hour h in 0..23 where h:Minute falls in [startMin, endMin).
			for h := 0; h < 24; h++ {
				t := h*60 + spec.Minute
				if t >= sl.startMin && t < sl.endMin {
					return true
				}
			}
		}
		return false
	case CadenceDaily:
		t := spec.Hour*60 + spec.Minute
		for _, sl := range slices {
			if t >= sl.startMin && t < sl.endMin {
				return true
			}
		}
		return false
	case CadenceWorkdays:
		t := spec.Hour*60 + spec.Minute
		for _, sl := range slices {
			if sl.weekday >= time.Monday && sl.weekday <= time.Friday && t >= sl.startMin && t < sl.endMin {
				return true
			}
		}
		return false
	case CadenceWeekly, CadenceMonthlyNthWeekday, CadenceQuarterlyNthWeekday:
		t := spec.Hour*60 + spec.Minute
		for _, sl := range slices {
			if sl.weekday == spec.Weekday && t >= sl.startMin && t < sl.endMin {
				return true
			}
		}
		return false
	case CadenceWeekdays:
		t := spec.Hour*60 + spec.Minute
		daySet := make(map[time.Weekday]bool, len(spec.Weekdays))
		for _, wd := range spec.Weekdays {
			daySet[wd] = true
		}
		for _, sl := range slices {
			if daySet[sl.weekday] && t >= sl.startMin && t < sl.endMin {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func parseDayStrings(days []string) ([]time.Weekday, error) {
	if len(days) == 0 {
		return nil, nil
	}
	out := make([]time.Weekday, 0, len(days))
	for _, raw := range days {
		wd, ok := dayStringToWeekday(raw)
		if !ok {
			return nil, fmt.Errorf("invalid day %q", raw)
		}
		out = append(out, wd)
	}
	return sortWeekdays(out), nil
}

func dayStringToWeekday(s string) (time.Weekday, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "mon", "monday":
		return time.Monday, true
	case "tue", "tuesday":
		return time.Tuesday, true
	case "wed", "wednesday":
		return time.Wednesday, true
	case "thu", "thursday":
		return time.Thursday, true
	case "fri", "friday":
		return time.Friday, true
	case "sat", "saturday":
		return time.Saturday, true
	case "sun", "sunday":
		return time.Sunday, true
	default:
		return 0, false
	}
}

func shiftWeekdays(days []time.Weekday, delta int) []time.Weekday {
	if delta == 0 {
		return sortWeekdays(days)
	}
	out := make([]time.Weekday, 0, len(days))
	for _, wd := range days {
		shifted := (int(wd) + delta%7 + 7) % 7
		out = append(out, time.Weekday(shifted))
	}
	return sortWeekdays(out)
}
