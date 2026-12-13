package scheduler

import (
	"reflect"
	"testing"
	"time"
)

func TestDeriveWindowTimes(t *testing.T) {
	off := DefaultDerivedOffsets()

	cases := []struct {
		name      string
		cfg       WindowConfig
		effective bool
		want      DerivedTimes
	}{
		{
			name:      "default window 01:00-05:00 effective",
			cfg:       DefaultWindowConfig(),
			effective: true,
			want: DerivedTimes{
				CleanupNightly: "02:30",
				CleanupSunday:  "03:30",
				RestoreDrill:   "05:30",
			},
		},
		{
			name: "WP-125 acceptance midnight-crossing 23:00-03:00",
			cfg: WindowConfig{
				Enabled: true,
				Start:   "23:00",
				End:     "03:00",
				Days:    AllDays(),
				TZ:      DefaultWindowTZ,
			},
			effective: true,
			want: DerivedTimes{
				CleanupNightly: "00:30",
				CleanupSunday:  "01:30",
				RestoreDrill:   "03:30",
			},
		},
		{
			name: "C20 and conformance 09 midnight-crossing 22:00-02:00 weekdays only",
			cfg: WindowConfig{
				Enabled: true,
				Start:   "22:00",
				End:     "02:00",
				Days:    []string{"mon", "tue", "wed", "thu", "fri"},
				TZ:      DefaultWindowTZ,
			},
			effective: true,
			want: DerivedTimes{
				CleanupNightly: "23:30",
				CleanupSunday:  "00:30",
				RestoreDrill:   "02:30",
			},
		},
		{
			name: "disabled window falls back to standard 02:30/03:30/05:30",
			cfg: WindowConfig{
				Enabled: false,
				Start:   "23:00",
				End:     "03:00",
				Days:    AllDays(),
				TZ:      DefaultWindowTZ,
			},
			effective: true,
			want: DerivedTimes{
				CleanupNightly: "02:30",
				CleanupSunday:  "03:30",
				RestoreDrill:   "05:30",
			},
		},
		{
			name: "enabled but inactive (standard/plus or heavy builder present) uses standard times",
			cfg: WindowConfig{
				Enabled: true,
				Start:   "23:00",
				End:     "03:00",
				Days:    AllDays(),
				TZ:      DefaultWindowTZ,
			},
			effective: false,
			want: DerivedTimes{
				CleanupNightly: "02:30",
				CleanupSunday:  "03:30",
				RestoreDrill:   "05:30",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveWindowTimes(tc.cfg, tc.effective, off)
			if got != tc.want {
				t.Fatalf("DeriveWindowTimes = %+v, want %+v", got, tc.want)
			}
			wantMap := map[string]string{
				"cleanup_nightly": tc.want.CleanupNightly,
				"cleanup_sunday":  tc.want.CleanupSunday,
				"restore_drill":   tc.want.RestoreDrill,
			}
			if !reflect.DeepEqual(got.Map(), wantMap) {
				t.Fatalf("DerivedTimes.Map() = %v, want %v", got.Map(), wantMap)
			}
		})
	}
}

func TestValidateWindow(t *testing.T) {
	off := DefaultDerivedOffsets()

	t.Run("default valid with weekly backup overlap warning", func(t *testing.T) {
		v := ValidateWindow(DefaultWindowConfig(), true, off)
		if !v.Valid() {
			t.Fatalf("expected valid default window, got errors: %+v", v.Errors)
		}
		if v.LengthMin != 240 || v.CrossesNight {
			t.Fatalf("unexpected length=%d crosses=%v", v.LengthMin, v.CrossesNight)
		}
		if !hasWarning(v.Warnings, WindowWarnOverlapsWeeklyBackup) {
			t.Fatalf("expected %s warning for default 01:00-05:00 covering Sun 03:10, got %+v",
				WindowWarnOverlapsWeeklyBackup, v.Warnings)
		}
	})

	t.Run("23:00-03:00 valid crosses midnight and no weekly backup overlap", func(t *testing.T) {
		cfg := WindowConfig{Enabled: true, Start: "23:00", End: "03:00", Days: AllDays(), TZ: DefaultWindowTZ}
		v := ValidateWindow(cfg, true, off)
		if !v.Valid() {
			t.Fatalf("expected valid, got errors: %+v", v.Errors)
		}
		if v.LengthMin != 240 || !v.CrossesNight {
			t.Fatalf("expected length=240 crosses=true, got %d %v", v.LengthMin, v.CrossesNight)
		}
		if hasWarning(v.Warnings, WindowWarnOverlapsWeeklyBackup) {
			t.Fatalf("23:00-03:00 should not overlap Sun 03:10, got warnings %+v", v.Warnings)
		}
	})

	t.Run("short 1h window warns cleanup after end", func(t *testing.T) {
		cfg := WindowConfig{Enabled: true, Start: "01:00", End: "02:00", Days: AllDays(), TZ: DefaultWindowTZ}
		v := ValidateWindow(cfg, true, off)
		if !v.Valid() {
			t.Fatalf("1h window should be valid, got %+v", v.Errors)
		}
		if !hasWarning(v.Warnings, WindowWarnCleanupAfterEnd) {
			t.Fatalf("expected %s warning, got %+v", WindowWarnCleanupAfterEnd, v.Warnings)
		}
	})

	t.Run("disabled while needed warns", func(t *testing.T) {
		cfg := WindowConfig{Enabled: false, Start: "01:00", End: "05:00", Days: AllDays(), TZ: DefaultWindowTZ}
		v := ValidateWindow(cfg, true, off)
		if !v.Valid() {
			t.Fatalf("disabled window should be valid, got %+v", v.Errors)
		}
		if !hasWarning(v.Warnings, WindowWarnDisabledWhileNeeded) {
			t.Fatalf("expected %s warning, got %+v", WindowWarnDisabledWhileNeeded, v.Warnings)
		}
	})

	t.Run("rejects invalid steps, same start/end, too short, too long, empty days, bad tz", func(t *testing.T) {
		invalids := []struct {
			name   string
			cfg    WindowConfig
			reason string
		}{
			{
				name:   "non-15-min step",
				cfg:    WindowConfig{Enabled: true, Start: "01:10", End: "05:00", Days: AllDays(), TZ: DefaultWindowTZ},
				reason: WindowErrInvalidTime,
			},
			{
				name:   "start equals end",
				cfg:    WindowConfig{Enabled: true, Start: "02:00", End: "02:00", Days: AllDays(), TZ: DefaultWindowTZ},
				reason: WindowErrStartEqualsEnd,
			},
			{
				name:   "too short 45m",
				cfg:    WindowConfig{Enabled: true, Start: "01:00", End: "01:45", Days: AllDays(), TZ: DefaultWindowTZ},
				reason: WindowErrTooShort,
			},
			{
				name:   "too long 8h15m",
				cfg:    WindowConfig{Enabled: true, Start: "01:00", End: "09:15", Days: AllDays(), TZ: DefaultWindowTZ},
				reason: WindowErrTooLong,
			},
			{
				name:   "no days when enabled",
				cfg:    WindowConfig{Enabled: true, Start: "01:00", End: "05:00", Days: nil, TZ: DefaultWindowTZ},
				reason: WindowErrBadDays,
			},
			{
				name:   "invalid day token",
				cfg:    WindowConfig{Enabled: true, Start: "01:00", End: "05:00", Days: []string{"funday"}, TZ: DefaultWindowTZ},
				reason: WindowErrBadDays,
			},
			{
				name:   "invalid timezone",
				cfg:    WindowConfig{Enabled: true, Start: "01:00", End: "05:00", Days: AllDays(), TZ: "Mars/Olympus"},
				reason: WindowErrInvalidTZ,
			},
		}
		for _, tc := range invalids {
			v := ValidateWindow(tc.cfg, true, off)
			if v.Valid() {
				t.Fatalf("%s: expected invalid, got valid", tc.name)
			}
			found := false
			for _, fe := range v.Errors {
				if fe.Reason == tc.reason {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s: expected error reason %q, got %+v", tc.name, tc.reason, v.Errors)
			}
		}
	})
}

func TestSpecOverlapsWindowMidnightCrossing(t *testing.T) {
	// Window Mon 23:00 -> Tue 03:00.
	win := WindowConfig{
		Enabled: true,
		Start:   "23:00",
		End:     "03:00",
		Days:    []string{"mon"},
		TZ:      DefaultWindowTZ,
	}

	if !SpecOverlapsWindow(ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Monday, Hour: 23, Minute: 30}, win) {
		t.Fatal("expected Monday 23:30 to overlap Mon 23:00-03:00 window")
	}
	if !SpecOverlapsWindow(ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Tuesday, Hour: 1, Minute: 0}, win) {
		t.Fatal("expected Tuesday 01:00 to overlap Mon 23:00-03:00 midnight-crossing window")
	}
	if SpecOverlapsWindow(ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Tuesday, Hour: 3, Minute: 0}, win) {
		t.Fatal("Tuesday 03:00 is the exclusive end boundary and must not overlap")
	}
	if SpecOverlapsWindow(ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Wednesday, Hour: 1, Minute: 0}, win) {
		t.Fatal("Wednesday 01:00 must not overlap Monday-only window")
	}
}

func hasWarning(ws []WindowWarning, code string) bool {
	for _, w := range ws {
		if w.Code == code {
			return true
		}
	}
	return false
}
