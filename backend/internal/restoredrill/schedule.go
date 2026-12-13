package restoredrill

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
)

// DerivedClockTime returns the dynamically derived "HH:MM" clock time for the monthly restore
// drill: configured exclusive window end + 30 minutes when enabled & effective, otherwise the
// disabled fallback (05:30) computed via scheduler.DeriveWindowTimes (R12, R37, Part 23.6).
func DerivedClockTime(win scheduler.WindowConfig, effective bool) (hour, minute int, hhmm string) {
	derived := scheduler.DeriveWindowTimes(win, effective, scheduler.DefaultDerivedOffsets())
	hhmm = derived.RestoreDrill
	ct, err := scheduler.ParseClockTime(hhmm)
	if err != nil {
		// Fallback via default derived offsets (never hardcodes exclusive window times).
		def := scheduler.DeriveWindowTimes(scheduler.DefaultWindowConfig(), false, scheduler.DefaultDerivedOffsets())
		hhmm = def.RestoreDrill
		ct, _ = scheduler.ParseClockTime(hhmm)
	}
	return ct.Hour, ct.Minute, hhmm
}

// ComputeNextDrillTime returns the next first-Sunday-of-the-month timestamp at the dynamically
// derived drill clock time strictly after `now` (or equal to `now` if exact match).
func ComputeNextDrillTime(now time.Time, win scheduler.WindowConfig, effective bool, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	if win.TZ != "" && win.TZ != scheduler.DefaultWindowTZ {
		if parsed, err := time.LoadLocation(win.TZ); err == nil {
			loc = parsed
		}
	}
	hour, minute, _ := DerivedClockTime(win, effective)
	localNow := now.In(loc)

	candidate := firstSundayAt(localNow.Year(), localNow.Month(), hour, minute, loc)
	if candidate.Before(localNow) {
		nextMonth := time.Date(localNow.Year(), localNow.Month()+1, 1, 0, 0, 0, 0, loc)
		candidate = firstSundayAt(nextMonth.Year(), nextMonth.Month(), hour, minute, loc)
	}
	return candidate
}

// IsDue reports whether `now` falls on the first Sunday of the month at or after the derived
// drill time and the drill has not yet run this calendar month.
func IsDue(now time.Time, lastRun *time.Time, win scheduler.WindowConfig, effective bool, loc *time.Location) bool {
	if loc == nil {
		loc = time.UTC
	}
	if win.TZ != "" && win.TZ != scheduler.DefaultWindowTZ {
		if parsed, err := time.LoadLocation(win.TZ); err == nil {
			loc = parsed
		}
	}
	hour, minute, _ := DerivedClockTime(win, effective)
	localNow := now.In(loc)
	thisMonthDrill := firstSundayAt(localNow.Year(), localNow.Month(), hour, minute, loc)
	if localNow.Before(thisMonthDrill) {
		return false
	}
	if lastRun != nil {
		lr := lastRun.In(loc)
		if lr.Year() == localNow.Year() && lr.Month() == localNow.Month() && !lr.Before(thisMonthDrill) {
			return false
		}
	}
	return true
}

// FormatWeeklyReport formats a bilingual weekly report summary using the dynamically computed
// next drill time (never hardcoding exclusive window clock times).
func FormatWeeklyReport(rep DrillReport, nextDrill time.Time, locale feishu.Locale) WeeklyReportSection {
	_ = feishu.NormalizeLocale(string(locale))
	nextStr := nextDrill.Format("2006-01-02 15:04 MST")

	var en, zh string
	switch rep.Result {
	case ResultOK:
		en = fmt.Sprintf("Restore drill passed (set %s, %d audit rows verified, %d tables checked, %dms); next first-Sunday drill: %s.",
			rep.BackupSetID, rep.AuditChecked, len(rep.TableCounts), rep.DurationMs, nextStr)
		zh = fmt.Sprintf("恢复演练通过（备份集 %s，已校验 %d 条审计链记录，检查 %d 张表，耗时 %dms）；下次每月首个周日演练：%s。",
			rep.BackupSetID, rep.AuditChecked, len(rep.TableCounts), rep.DurationMs, nextStr)
	case ResultSkippedDisk:
		en = fmt.Sprintf("%s (set %s); next first-Sunday drill: %s.", SkipDiskWarningEN, rep.BackupSetID, nextStr)
		zh = fmt.Sprintf("%s（备份集 %s）；下次每月首个周日演练：%s。", SkipDiskWarningZH, rep.BackupSetID, nextStr)
	default:
		en = fmt.Sprintf("Restore drill FAILED (set %s): %s; next first-Sunday drill: %s.", rep.BackupSetID, rep.Error, nextStr)
		zh = fmt.Sprintf("恢复演练失败（备份集 %s）：%s；下次每月首个周日演练：%s。", rep.BackupSetID, rep.Error, nextStr)
	}

	return WeeklyReportSection{
		Result:      rep.Result,
		BackupSetID: rep.BackupSetID,
		NextDrillAt: nextDrill,
		SummaryEN:   en,
		SummaryZH:   zh,
	}
}

func firstSundayAt(year int, month time.Month, hour, minute int, loc *time.Location) time.Time {
	first := time.Date(year, month, 1, hour, minute, 0, 0, loc)
	offset := (int(time.Sunday) - int(first.Weekday()) + 7) % 7
	return first.AddDate(0, 0, offset)
}
