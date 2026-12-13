package scheduler

import (
	"testing"
	"time"
)

func TestScheduleSpecNextAfterAndDueInRange(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	t.Run("workdays skips weekend", func(t *testing.T) {
		spec := ScheduleSpec{Cadence: CadenceWorkdays, Hour: 8, Minute: 30}
		// Friday 2026-12-11 08:30 -> next is Monday 2026-12-14 08:30.
		fri := time.Date(2026, 12, 11, 8, 30, 0, 0, loc)
		got := spec.NextAfter(fri, loc)
		want := time.Date(2026, 12, 14, 8, 30, 0, 0, loc)
		if !got.Equal(want) {
			t.Fatalf("NextAfter(%v) = %v, want %v", fri, got, want)
		}
	})

	t.Run("first sunday monthly restore drill", func(t *testing.T) {
		spec := ScheduleSpec{Cadence: CadenceMonthlyNthWeekday, Weekday: time.Sunday, Nth: 1, Hour: 5, Minute: 30}
		// 2026-12-06 is the 1st Sunday of Dec 2026; 2027-01-03 is the 1st Sunday of Jan 2027.
		dec1 := time.Date(2026, 12, 1, 0, 0, 0, 0, loc)
		got1 := spec.NextAfter(dec1, loc)
		want1 := time.Date(2026, 12, 6, 5, 30, 0, 0, loc)
		if !got1.Equal(want1) {
			t.Fatalf("first Sunday Dec = %v, want %v", got1, want1)
		}
		got2 := spec.NextAfter(got1, loc)
		want2 := time.Date(2027, 1, 3, 5, 30, 0, 0, loc)
		if !got2.Equal(want2) {
			t.Fatalf("first Sunday Jan = %v, want %v", got2, want2)
		}
	})

	t.Run("quarterly access review first Monday Jan Apr Jul Oct 10:00", func(t *testing.T) {
		spec := ScheduleSpec{
			Cadence: CadenceQuarterlyNthWeekday,
			Weekday: time.Monday,
			Nth:     1,
			Months:  []time.Month{time.January, time.April, time.July, time.October},
			Hour:    10,
			Minute:  0,
		}
		cursor := time.Date(2026, 12, 31, 23, 0, 0, 0, loc)
		wantDates := []time.Time{
			time.Date(2027, 1, 4, 10, 0, 0, 0, loc),  // 1st Monday of Jan 2027
			time.Date(2027, 4, 5, 10, 0, 0, 0, loc),  // 1st Monday of Apr 2027
			time.Date(2027, 7, 5, 10, 0, 0, 0, loc),  // 1st Monday of Jul 2027
			time.Date(2027, 10, 4, 10, 0, 0, 0, loc), // 1st Monday of Oct 2027
		}
		for _, want := range wantDates {
			got := spec.NextAfter(cursor, loc)
			if !got.Equal(want) {
				t.Fatalf("quarterly NextAfter(%v) = %v, want %v", cursor, got, want)
			}
			cursor = got
		}
	})

	t.Run("hourly at :15", func(t *testing.T) {
		spec := ScheduleSpec{Cadence: CadenceHourly, Minute: 15}
		from := time.Date(2026, 12, 14, 8, 0, 0, 0, loc)
		to := time.Date(2026, 12, 14, 10, 15, 0, 0, loc)

		excl := spec.DueInRange(from, to, false, loc)
		if len(excl) != 2 {
			t.Fatalf("exclusive DueInRange got %d (%v), want 2", len(excl), excl)
		}
		incl := spec.DueInRange(from, to, true, loc)
		if len(incl) != 3 {
			t.Fatalf("inclusive DueInRange got %d (%v), want 3", len(incl), incl)
		}
	})

	t.Run("DST transition keeps local clock time", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Skipf("America/New_York tzdata unavailable: %v", err)
		}
		spec := ScheduleSpec{Cadence: CadenceDaily, Hour: 8, Minute: 30}
		// 2026-03-08 is US spring-forward day (02:00 -> 03:00).
		before := time.Date(2026, 3, 7, 9, 0, 0, 0, ny)
		got := spec.NextAfter(before, ny)
		if got.Hour() != 8 || got.Minute() != 30 || got.Day() != 8 {
			t.Fatalf("DST day firing = %v, want 2026-03-08 08:30 local", got)
		}
	})
}

func TestParseClockTimeAndAddMinutes(t *testing.T) {
	ct, err := ParseClockTime("23:00")
	if err != nil {
		t.Fatalf("ParseClockTime(23:00): %v", err)
	}
	c1, d1 := ct.AddMinutes(90)
	if c1.String() != "00:30" || d1 != 1 {
		t.Fatalf("23:00 + 90m = %s (dayDelta=%d), want 00:30 (+1)", c1, d1)
	}
	c2, d2 := ct.AddMinutes(150)
	if c2.String() != "01:30" || d2 != 1 {
		t.Fatalf("23:00 + 150m = %s (dayDelta=%d), want 01:30 (+1)", c2, d2)
	}

	midnight, _ := ParseClockTime("00:00")
	notice, dN := midnight.AddMinutes(-30)
	if notice.String() != "23:30" || dN != -1 {
		t.Fatalf("00:00 - 30m = %s (dayDelta=%d), want 23:30 (-1)", notice, dN)
	}

	for _, bad := range []string{"", "1:00", "24:00", "12:60", "-1:00", "aa:bb"} {
		if _, err := ParseClockTime(bad); err == nil {
			t.Fatalf("ParseClockTime(%q) succeeded, want error", bad)
		}
	}
}
