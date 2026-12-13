package automation

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
)

// ValidateTriggerSpec validates one trigger definition (schedule, webhook, feishu_event,
// git_event, pr_event, or manual).
func ValidateTriggerSpec(tr TriggerSpec) error {
	kind := strings.ToLower(strings.TrimSpace(tr.Kind))
	switch kind {
	case TriggerSchedule:
		if strings.TrimSpace(tr.Cron) != "" {
			if _, err := parseCron(tr.Cron); err != nil {
				return err
			}
			return validateTimezone(tr.Timezone)
		}
		spec, err := triggerToScheduleSpec(tr)
		if err != nil {
			return err
		}
		if err := spec.Validate(); err != nil {
			return err
		}
		return validateTimezone(tr.Timezone)
	case TriggerWebhook, TriggerFeishuEvent:
		if strings.TrimSpace(tr.EventType) == "" {
			return fmt.Errorf("%s trigger requires event_type", kind)
		}
		return nil
	case TriggerGitEvent, TriggerPREvent:
		if strings.TrimSpace(tr.EventType) == "" {
			return fmt.Errorf("%s trigger requires event_type", kind)
		}
		return nil
	case TriggerManual:
		return nil
	default:
		return fmt.Errorf("unsupported trigger kind %q", tr.Kind)
	}
}

func validateTimezone(tz string) error {
	tz = strings.TrimSpace(tz)
	if tz == "" || tz == "hub_local" {
		return nil
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("invalid timezone %q: %w", tz, err)
	}
	return nil
}

func resolveTriggerLocation(tz string, defaultLoc *time.Location) *time.Location {
	tz = strings.TrimSpace(tz)
	if tz != "" && tz != "hub_local" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	if defaultLoc != nil {
		return defaultLoc
	}
	return time.UTC
}

// NextRunAfter computes the earliest scheduled firing strictly after `after` across all schedule
// triggers in def. Returns (nil, nil) if def has no schedule triggers.
func NextRunAfter(def Definition, after time.Time, defaultLoc *time.Location) (*int64, error) {
	var earliest time.Time
	for _, tr := range def.Triggers {
		if strings.ToLower(strings.TrimSpace(tr.Kind)) != TriggerSchedule {
			continue
		}
		next, err := nextForScheduleTrigger(tr, after, defaultLoc)
		if err != nil {
			return nil, err
		}
		if next.IsZero() {
			continue
		}
		if earliest.IsZero() || next.Before(earliest) {
			earliest = next
		}
	}
	if earliest.IsZero() {
		return nil, nil
	}
	ms := earliest.UTC().UnixMilli()
	return &ms, nil
}

func nextForScheduleTrigger(tr TriggerSpec, after time.Time, defaultLoc *time.Location) (time.Time, error) {
	loc := resolveTriggerLocation(tr.Timezone, defaultLoc)
	if strings.TrimSpace(tr.Cron) != "" {
		expr, err := parseCron(tr.Cron)
		if err != nil {
			return time.Time{}, err
		}
		return expr.nextAfter(after, loc), nil
	}
	spec, err := triggerToScheduleSpec(tr)
	if err != nil {
		return time.Time{}, err
	}
	return spec.NextAfter(after, loc), nil
}

func triggerToScheduleSpec(tr TriggerSpec) (scheduler.ScheduleSpec, error) {
	cadence := strings.ToLower(strings.TrimSpace(tr.Cadence))
	if cadence == "" && tr.IntervalSeconds > 0 {
		cadence = "interval"
	}
	switch cadence {
	case "daily":
		return scheduler.ScheduleSpec{
			Cadence: scheduler.CadenceDaily,
			Hour:    tr.Hour,
			Minute:  tr.Minute,
		}, nil
	case "workdays":
		return scheduler.ScheduleSpec{
			Cadence: scheduler.CadenceWorkdays,
			Hour:    tr.Hour,
			Minute:  tr.Minute,
		}, nil
	case "weekly":
		wd, err := parseWeekday(tr.Weekday)
		if err != nil {
			return scheduler.ScheduleSpec{}, err
		}
		return scheduler.ScheduleSpec{
			Cadence: scheduler.CadenceWeekly,
			Weekday: wd,
			Hour:    tr.Hour,
			Minute:  tr.Minute,
		}, nil
	case "hourly":
		return scheduler.ScheduleSpec{
			Cadence: scheduler.CadenceHourly,
			Minute:  tr.Minute,
		}, nil
	case "interval":
		if tr.IntervalSeconds <= 0 {
			return scheduler.ScheduleSpec{}, fmt.Errorf("interval schedule requires interval_seconds > 0")
		}
		return scheduler.ScheduleSpec{
			Cadence:  scheduler.CadenceInterval,
			Interval: time.Duration(tr.IntervalSeconds) * time.Second,
		}, nil
	default:
		return scheduler.ScheduleSpec{}, fmt.Errorf("schedule trigger requires cron expression or cadence (daily|workdays|weekly|hourly|interval)")
	}
}

func parseWeekday(s string) (time.Weekday, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "sun", "sunday", "0", "7":
		return time.Sunday, nil
	case "mon", "monday", "1":
		return time.Monday, nil
	case "tue", "tuesday", "2":
		return time.Tuesday, nil
	case "wed", "wednesday", "3":
		return time.Wednesday, nil
	case "thu", "thursday", "4":
		return time.Thursday, nil
	case "fri", "friday", "5":
		return time.Friday, nil
	case "sat", "saturday", "6":
		return time.Saturday, nil
	default:
		return 0, fmt.Errorf("invalid weekday %q", s)
	}
}

// cronExpr is a parsed standard 5-field cron expression: minute hour dom month dow.
type cronExpr struct {
	minutes [60]bool
	hours   [24]bool
	doms    [32]bool // 1..31
	months  [13]bool // 1..12
	dows    [7]bool  // 0=Sun..6=Sat
	domAny  bool
	dowAny  bool
}

func parseCron(raw string) (cronExpr, error) {
	s := strings.TrimSpace(raw)
	switch s {
	case "@hourly":
		s = "0 * * * *"
	case "@daily", "@midnight":
		s = "0 0 * * *"
	case "@weekly":
		s = "0 0 * * 0"
	case "@monthly":
		s = "0 0 1 * *"
	}
	fields := strings.Fields(s)
	if len(fields) != 5 {
		return cronExpr{}, fmt.Errorf("cron expression must have 5 fields (min hour dom month dow), got %q", raw)
	}
	var c cronExpr
	mins, _, err := parseCronField(fields[0], 0, 59, false)
	if err != nil {
		return cronExpr{}, fmt.Errorf("cron minute: %w", err)
	}
	for v := range mins {
		c.minutes[v] = true
	}
	hrs, _, err := parseCronField(fields[1], 0, 23, false)
	if err != nil {
		return cronExpr{}, fmt.Errorf("cron hour: %w", err)
	}
	for v := range hrs {
		c.hours[v] = true
	}
	doms, domAny, err := parseCronField(fields[2], 1, 31, false)
	if err != nil {
		return cronExpr{}, fmt.Errorf("cron dom: %w", err)
	}
	c.domAny = domAny
	for v := range doms {
		c.doms[v] = true
	}
	months, _, err := parseCronField(fields[3], 1, 12, false)
	if err != nil {
		return cronExpr{}, fmt.Errorf("cron month: %w", err)
	}
	for v := range months {
		c.months[v] = true
	}
	dows, dowAny, err := parseCronField(fields[4], 0, 7, true)
	if err != nil {
		return cronExpr{}, fmt.Errorf("cron dow: %w", err)
	}
	c.dowAny = dowAny
	for v := range dows {
		c.dows[v%7] = true
	}
	return c, nil
}

func parseCronField(field string, minVal, maxVal int, wrapSeven bool) (map[int]struct{}, bool, error) {
	field = strings.TrimSpace(field)
	if field == "" {
		return nil, false, fmt.Errorf("empty field")
	}
	isWildcard := field == "*"
	out := make(map[int]struct{})
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, false, fmt.Errorf("empty list segment in %q", field)
		}
		step := 1
		rangeStr := part
		if strings.Contains(part, "/") {
			halves := strings.Split(part, "/")
			if len(halves) != 2 {
				return nil, false, fmt.Errorf("invalid step syntax %q", part)
			}
			rangeStr = halves[0]
			s, err := strconv.Atoi(halves[1])
			if err != nil || s <= 0 {
				return nil, false, fmt.Errorf("invalid step value in %q", part)
			}
			step = s
		}
		var lo, hi int
		if rangeStr == "*" {
			lo = minVal
			hi = maxVal
			if wrapSeven && hi == 7 {
				hi = 6
			}
		} else if strings.Contains(rangeStr, "-") {
			bounds := strings.Split(rangeStr, "-")
			if len(bounds) != 2 {
				return nil, false, fmt.Errorf("invalid range %q", rangeStr)
			}
			var err error
			lo, err = strconv.Atoi(bounds[0])
			if err != nil {
				return nil, false, fmt.Errorf("invalid range start %q", bounds[0])
			}
			hi, err = strconv.Atoi(bounds[1])
			if err != nil {
				return nil, false, fmt.Errorf("invalid range end %q", bounds[1])
			}
			if lo < minVal || hi > maxVal || lo > hi {
				return nil, false, fmt.Errorf("range %d-%d out of bounds [%d,%d]", lo, hi, minVal, maxVal)
			}
		} else {
			v, err := strconv.Atoi(rangeStr)
			if err != nil {
				return nil, false, fmt.Errorf("invalid value %q", rangeStr)
			}
			if v < minVal || v > maxVal {
				return nil, false, fmt.Errorf("value %d out of bounds [%d,%d]", v, minVal, maxVal)
			}
			lo = v
			if strings.Contains(part, "/") {
				hi = maxVal
				if wrapSeven && hi == 7 {
					hi = 6
				}
			} else {
				hi = v
			}
		}
		for v := lo; v <= hi; v += step {
			val := v
			if wrapSeven && val == 7 {
				val = 0
			}
			out[val] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil, false, fmt.Errorf("field %q matched no values", field)
	}
	return out, isWildcard, nil
}

func (c cronExpr) matchDay(t time.Time) bool {
	domMatch := c.doms[t.Day()]
	dowMatch := c.dows[int(t.Weekday())]
	if c.domAny && c.dowAny {
		return true
	}
	if c.domAny {
		return dowMatch
	}
	if c.dowAny {
		return domMatch
	}
	// Standard Vixie cron semantics when both DOM and DOW are restricted: union.
	return domMatch || dowMatch
}

func (c cronExpr) nextAfter(after time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	// Start at the next whole minute strictly after `after`.
	t := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(4, 0, 0) // up to 4 years (handles leap day Feb 29)
	for !t.After(limit) {
		if !c.months[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.matchDay(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.hours[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if !c.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

// matchesEvent checks whether TriggerSpec matches TriggerEvent.
func matchesEvent(tr TriggerSpec, ev TriggerEvent) bool {
	trKind := strings.ToLower(strings.TrimSpace(tr.Kind))
	evKind := strings.ToLower(strings.TrimSpace(ev.Kind))
	switch trKind {
	case TriggerWebhook, TriggerFeishuEvent:
		if evKind != trKind {
			return false
		}
	case TriggerGitEvent, TriggerPREvent:
		// Allow git_event and pr_event to match their respective kind (and pr.* on git_event if event_type matches).
		if evKind != trKind && (trKind != TriggerGitEvent || evKind != TriggerPREvent) {
			return false
		}
	default:
		return false
	}
	if tr.EventType != "" && tr.EventType != "*" && !strings.EqualFold(tr.EventType, ev.EventType) {
		return false
	}
	if tr.RepositoryID != "" && tr.RepositoryID != ev.RepositoryID {
		return false
	}
	if tr.Branch != "" && !matchBranchPattern(tr.Branch, ev.Branch) {
		return false
	}
	for k, want := range tr.Filter {
		if got, ok := ev.Attributes[k]; !ok || got != want {
			return false
		}
	}
	return true
}

func matchBranchPattern(pattern, branch string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(branch, prefix)
	}
	return branch == pattern
}
