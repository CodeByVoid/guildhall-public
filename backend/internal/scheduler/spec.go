package scheduler

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kind distinguishes durable scheduled jobs from monitors and polls (Master Plan C20).
// Only KindJob entries are recorded as `missed` after hub downtime; monitors and polls simply
// resume on the next tick (Dev Plan §3.4, §16.10).
type Kind string

const (
	KindJob     Kind = "job"
	KindMonitor Kind = "monitor"
	KindPoll    Kind = "poll"
)

// Rule distinguishes fixed clock entries from exclusive-window-derived entries (R12, C20).
type Rule string

const (
	RuleFixed   Rule = "fixed"
	RuleDerived Rule = "derived"
)

// RunState is the persisted lifecycle state of a row in `schedule_run` (Master Plan C20).
type RunState string

const (
	StateDue     RunState = "due"
	StateRunning RunState = "running"
	StateDone    RunState = "done"
	StateFailed  RunState = "failed"
	StateMissed  RunState = "missed"
	StateSkipped RunState = "skipped"
)

// Cadence describes how a ScheduleSpec repeats in hub local time.
type Cadence string

const (
	CadenceDaily               Cadence = "daily"                 // every day at Hour:Minute
	CadenceWorkdays            Cadence = "workdays"              // Mon–Fri at Hour:Minute
	CadenceWeekly              Cadence = "weekly"                // single Weekday at Hour:Minute
	CadenceWeekdays            Cadence = "weekdays"              // set of Weekdays at Hour:Minute
	CadenceMonthlyNthWeekday   Cadence = "monthly_nth_weekday"   // Nth Weekday of every month at Hour:Minute
	CadenceQuarterlyNthWeekday Cadence = "quarterly_nth_weekday" // Nth Weekday of Jan/Apr/Jul/Oct at Hour:Minute
	CadenceHourly              Cadence = "hourly"                // every hour at :Minute
	CadenceInterval            Cadence = "interval"              // every Interval duration
)

// ClockTime is a local wall-clock time-of-day (HH:MM, 00:00..23:59).
type ClockTime struct {
	Hour   int
	Minute int
}

// ParseClockTime parses a strict 24-hour "HH:MM" string.
func ParseClockTime(s string) (ClockTime, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return ClockTime{}, fmt.Errorf("%w: expected HH:MM, got %q", ErrInvalidSchedule, s)
	}
	h, err := strconv.Atoi(parts[0])
	if err != nil || h < 0 || h > 23 {
		return ClockTime{}, fmt.Errorf("%w: invalid hour in %q", ErrInvalidSchedule, s)
	}
	m, err := strconv.Atoi(parts[1])
	if err != nil || m < 0 || m > 59 {
		return ClockTime{}, fmt.Errorf("%w: invalid minute in %q", ErrInvalidSchedule, s)
	}
	return ClockTime{Hour: h, Minute: m}, nil
}

// Minutes returns minutes since local midnight (0..1439).
func (c ClockTime) Minutes() int {
	return c.Hour*60 + c.Minute
}

// String formats ClockTime as "HH:MM".
func (c ClockTime) String() string {
	return fmt.Sprintf("%02d:%02d", c.Hour, c.Minute)
}

// AddMinutes adds delta minutes (positive or negative), returning the wrapped ClockTime
// and the calendar day delta (-1, 0, or +1 for offsets within +/- 24 h).
func (c ClockTime) AddMinutes(delta int) (ClockTime, int) {
	total := c.Minutes() + delta
	dayDelta := 0
	for total < 0 {
		total += 1440
		dayDelta--
	}
	for total >= 1440 {
		total -= 1440
		dayDelta++
	}
	return ClockTime{Hour: total / 60, Minute: total % 60}, dayDelta
}

// ScheduleSpec defines when a schedule entry fires in hub local time.
type ScheduleSpec struct {
	Cadence  Cadence
	Hour     int
	Minute   int
	Weekday  time.Weekday
	Weekdays []time.Weekday // used by CadenceWeekdays
	Nth      int            // 1-based Nth occurrence in month (e.g. 1 = first Sunday/Monday)
	Months   []time.Month   // used by CadenceQuarterlyNthWeekday (defaults to Jan, Apr, Jul, Oct)
	Interval time.Duration  // used by CadenceInterval
}

// Validate checks that s is well-formed.
func (s ScheduleSpec) Validate() error {
	switch s.Cadence {
	case CadenceDaily, CadenceWorkdays:
		return validateHM(s.Hour, s.Minute)
	case CadenceWeekly:
		if s.Weekday < time.Sunday || s.Weekday > time.Saturday {
			return fmt.Errorf("%w: invalid weekday %d", ErrInvalidSchedule, s.Weekday)
		}
		return validateHM(s.Hour, s.Minute)
	case CadenceWeekdays:
		if err := validateHM(s.Hour, s.Minute); err != nil {
			return err
		}
		for _, wd := range s.Weekdays {
			if wd < time.Sunday || wd > time.Saturday {
				return fmt.Errorf("%w: invalid weekday %d", ErrInvalidSchedule, wd)
			}
		}
		return nil
	case CadenceMonthlyNthWeekday:
		if s.Nth < 1 || s.Nth > 5 {
			return fmt.Errorf("%w: invalid nth weekday %d", ErrInvalidSchedule, s.Nth)
		}
		if s.Weekday < time.Sunday || s.Weekday > time.Saturday {
			return fmt.Errorf("%w: invalid weekday %d", ErrInvalidSchedule, s.Weekday)
		}
		return validateHM(s.Hour, s.Minute)
	case CadenceQuarterlyNthWeekday:
		if s.Nth < 1 || s.Nth > 5 {
			return fmt.Errorf("%w: invalid nth weekday %d", ErrInvalidSchedule, s.Nth)
		}
		if s.Weekday < time.Sunday || s.Weekday > time.Saturday {
			return fmt.Errorf("%w: invalid weekday %d", ErrInvalidSchedule, s.Weekday)
		}
		return validateHM(s.Hour, s.Minute)
	case CadenceHourly:
		if s.Minute < 0 || s.Minute > 59 {
			return fmt.Errorf("%w: invalid minute %d", ErrInvalidSchedule, s.Minute)
		}
		return nil
	case CadenceInterval:
		if s.Interval <= 0 {
			return fmt.Errorf("%w: interval must be > 0", ErrInvalidSchedule)
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown cadence %q", ErrInvalidSchedule, s.Cadence)
	}
}

func validateHM(h, m int) error {
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return fmt.Errorf("%w: invalid time %02d:%02d", ErrInvalidSchedule, h, m)
	}
	return nil
}

// ClockString returns the "HH:MM" clock time (or ":MM" for hourly, or interval string).
func (s ScheduleSpec) ClockString() string {
	switch s.Cadence {
	case CadenceHourly:
		return fmt.Sprintf(":%02d", s.Minute)
	case CadenceInterval:
		return s.Interval.String()
	default:
		return fmt.Sprintf("%02d:%02d", s.Hour, s.Minute)
	}
}

// NextAfter returns the earliest firing strictly after `after` in loc.
// Returns the zero time if CadenceWeekdays has no enabled weekdays.
func (s ScheduleSpec) NextAfter(after time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.Local
	}
	base := after.In(loc)

	switch s.Cadence {
	case CadenceInterval:
		if s.Interval <= 0 {
			return time.Time{}
		}
		return base.Add(s.Interval)

	case CadenceHourly:
		cand := time.Date(base.Year(), base.Month(), base.Day(), base.Hour(), s.Minute, 0, 0, loc)
		if !cand.After(base) {
			cand = cand.Add(time.Hour)
			// Re-anchor minute in case of DST offset shift.
			cand = time.Date(cand.Year(), cand.Month(), cand.Day(), cand.Hour(), s.Minute, 0, 0, loc)
			if !cand.After(base) {
				cand = cand.Add(time.Hour)
			}
		}
		return cand

	case CadenceDaily:
		y, m, d := base.Date()
		cand := time.Date(y, m, d, s.Hour, s.Minute, 0, 0, loc)
		if !cand.After(base) {
			cand = time.Date(y, m, d+1, s.Hour, s.Minute, 0, 0, loc)
		}
		return cand

	case CadenceWorkdays:
		y, m, d := base.Date()
		for off := 0; off < 10; off++ {
			cand := time.Date(y, m, d+off, s.Hour, s.Minute, 0, 0, loc)
			wd := cand.Weekday()
			if wd >= time.Monday && wd <= time.Friday && cand.After(base) {
				return cand
			}
		}
		return time.Time{}

	case CadenceWeekly:
		y, m, d := base.Date()
		for off := 0; off < 14; off++ {
			cand := time.Date(y, m, d+off, s.Hour, s.Minute, 0, 0, loc)
			if cand.Weekday() == s.Weekday && cand.After(base) {
				return cand
			}
		}
		return time.Time{}

	case CadenceWeekdays:
		if len(s.Weekdays) == 0 {
			return time.Time{}
		}
		allowed := make(map[time.Weekday]bool, len(s.Weekdays))
		for _, wd := range s.Weekdays {
			allowed[wd] = true
		}
		y, m, d := base.Date()
		for off := 0; off < 14; off++ {
			cand := time.Date(y, m, d+off, s.Hour, s.Minute, 0, 0, loc)
			if allowed[cand.Weekday()] && cand.After(base) {
				return cand
			}
		}
		return time.Time{}

	case CadenceMonthlyNthWeekday:
		y, m, _ := base.Date()
		for mOff := 0; mOff < 24; mOff++ {
			tYear, tMonth := addMonths(y, m, mOff)
			cand, ok := nthWeekdayOfMonth(tYear, tMonth, s.Weekday, s.Nth, s.Hour, s.Minute, loc)
			if ok && cand.After(base) {
				return cand
			}
		}
		return time.Time{}

	case CadenceQuarterlyNthWeekday:
		months := s.Months
		if len(months) == 0 {
			months = []time.Month{time.January, time.April, time.July, time.October}
		}
		monthSet := make(map[time.Month]bool, len(months))
		for _, mo := range months {
			monthSet[mo] = true
		}
		y, m, _ := base.Date()
		for mOff := 0; mOff < 36; mOff++ {
			tYear, tMonth := addMonths(y, m, mOff)
			if !monthSet[tMonth] {
				continue
			}
			cand, ok := nthWeekdayOfMonth(tYear, tMonth, s.Weekday, s.Nth, s.Hour, s.Minute, loc)
			if ok && cand.After(base) {
				return cand
			}
		}
		return time.Time{}
	}

	return time.Time{}
}

// DueInRange returns every firing time t of s in (after, until] (when inclusiveEnd is true) or
// (after, until) (when inclusiveEnd is false), sorted ascending.
// Interval cadences return nil because polls/monitors are never swept over historical ranges.
func (s ScheduleSpec) DueInRange(after, until time.Time, inclusiveEnd bool, loc *time.Location) []time.Time {
	if s.Cadence == CadenceInterval {
		return nil
	}
	if !until.After(after) {
		return nil
	}
	if loc == nil {
		loc = time.Local
	}
	var out []time.Time
	cursor := after.In(loc)
	limit := until.In(loc)
	// Safety cap against pathological inputs (e.g. multi-year gaps): 100k firings (~11 years hourly).
	for i := 0; i < 100_000; i++ {
		next := s.NextAfter(cursor, loc)
		if next.IsZero() {
			break
		}
		if inclusiveEnd {
			if next.After(limit) {
				break
			}
		} else {
			if !next.Before(limit) {
				break
			}
		}
		out = append(out, next)
		cursor = next
	}
	return out
}

// PeriodKey identifies the calendar period in which t falls for s (used to ensure a mid-day
// exclusive window edit does not run a derived daily/Sunday/monthly job a second time in the
// same period; Master Plan C20 Tests).
func (s ScheduleSpec) PeriodKey(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	lt := t.In(loc)
	switch s.Cadence {
	case CadenceDaily, CadenceWorkdays, CadenceWeekdays:
		return lt.Format("2006-01-02")
	case CadenceWeekly:
		// ISO year+week keeps Sunday in its own consistent week bucket.
		y, w := lt.ISOWeek()
		return fmt.Sprintf("%04d-W%02d-%d", y, w, lt.Weekday())
	case CadenceMonthlyNthWeekday, CadenceQuarterlyNthWeekday:
		return lt.Format("2006-01")
	case CadenceHourly:
		return lt.Format("2006-01-02T15")
	default:
		return ""
	}
}

// PeriodEnd returns the exclusive end timestamp of the period containing t in loc, so advancing
// past it guarantees NextAfter lands in the following period.
func (s ScheduleSpec) PeriodEnd(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.Local
	}
	lt := t.In(loc)
	y, m, d := lt.Date()
	switch s.Cadence {
	case CadenceDaily, CadenceWorkdays, CadenceWeekdays, CadenceWeekly:
		return time.Date(y, m, d+1, 0, 0, 0, 0, loc)
	case CadenceMonthlyNthWeekday, CadenceQuarterlyNthWeekday:
		ny, nm := addMonths(y, m, 1)
		return time.Date(ny, nm, 1, 0, 0, 0, 0, loc)
	case CadenceHourly:
		return time.Date(y, m, d, lt.Hour(), 0, 0, 0, loc).Add(time.Hour)
	default:
		return lt
	}
}

func addMonths(year int, month time.Month, delta int) (int, time.Month) {
	total := (year * 12) + int(month-1) + delta
	return total / 12, time.Month(total%12 + 1)
}

func nthWeekdayOfMonth(year int, month time.Month, wd time.Weekday, nth, hour, min int, loc *time.Location) (time.Time, bool) {
	first := time.Date(year, month, 1, hour, min, 0, 0, loc)
	offset := (int(wd) - int(first.Weekday()) + 7) % 7
	day := 1 + offset + (nth-1)*7
	cand := time.Date(year, month, day, hour, min, 0, 0, loc)
	if cand.Month() != month {
		return time.Time{}, false
	}
	return cand, true
}

// sortWeekdays deduplicates and sorts weekdays in Mon..Sun order.
func sortWeekdays(days []time.Weekday) []time.Weekday {
	seen := make(map[time.Weekday]bool, len(days))
	out := make([]time.Weekday, 0, len(days))
	for _, wd := range days {
		if !seen[wd] {
			seen[wd] = true
			out = append(out, wd)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return mondayOrder(out[i]) < mondayOrder(out[j])
	})
	return out
}

func mondayOrder(wd time.Weekday) int {
	if wd == time.Sunday {
		return 7
	}
	return int(wd)
}
