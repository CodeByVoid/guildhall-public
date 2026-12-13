package mempressure

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const bytesPerGiB = float64(uint64(1) << 30)

// SwapWearStripWarning describes the P18 status-strip warning when daily swap writes exceed
// limits.Caps.SwapWearDailyBytes() (Master Plan 21.6, 21.12; WP-104 step 3).
type SwapWearStripWarning struct {
	Active         bool
	Day            string
	TodayBytes     uint64
	ThresholdBytes uint64
	TodayGiB       float64
	ThresholdGiB   float64
	Key            string // "hub.swapWear"
	BannerKey      string // "hub.swapWear.banner"
	SummaryLine    string // "Swap writes today: 21.0 GB"
	BannerLine     string // "Swap writes today: 21.0 GB · heavy swapping wears the SSD; see Hub profile help"
}

// WeeklySwapWearSummary is the 7-day swap-wear series and report line exposed to the weekly
// reporter (Master Plan 21.6, 21.14; Dev Plan §19.5; WP-104 step 3).
type WeeklySwapWearSummary struct {
	Days              []DailyStats
	ThresholdBytes    uint64
	DaysOverThreshold int
	ScaleOutTrigger   bool // true when >= 3 days in the week exceed ThresholdBytes (Master Plan 21.6, 21.14)
	PeakDay           string
	PeakBytes         uint64
	TotalBytes        uint64
	SummaryLine       string
}

// SwapWearWarning is emitted once per hub-local calendar day when cumulative swap writes exceed
// Caps.SwapWearDailyBytes() (20 GiB lean / 40 GiB standard & plus; R20, Dev Plan §19.5).
type SwapWearWarning struct {
	Day            string
	TodayBytes     uint64
	ThresholdBytes uint64
	At             time.Time
}

// SwapWearStatus is the current day's swap-wear state.
type SwapWearStatus struct {
	Day            string
	TodayBytes     uint64
	PeakSwapUsed   uint64
	PeakCompressed uint64
	ThresholdBytes uint64
	Warning        bool
}

// DailyStats is one row of metrics_daily (Master Plan 21.6, migration 0002_v5.sql).
type DailyStats struct {
	Day            string
	SwapOutBytes   uint64
	PeakSwapUsed   uint64
	PeakCompressed uint64
}

// SwapWearOptions configures SwapWearTracker.
type SwapWearOptions struct {
	DailyThresholdBytes uint64
	Store               *store.Store
	Location            *time.Location
	PersistInterval     time.Duration
	OnWarning           func(SwapWearWarning)
	Alerts              AlertSink
	Audit               AuditSink
	Logger              *slog.Logger
}

// SwapWearTracker accumulates daily swap-out writes from cumulative VM swap-out counters,
// handling host reboots and hub-local day rollovers, and persists to metrics_daily.
type SwapWearTracker struct {
	threshold       uint64
	store           *store.Store
	loc             *time.Location
	persistInterval time.Duration
	onWarning       func(SwapWearWarning)
	alerts          AlertSink
	audit           AuditSink
	log             *slog.Logger

	mu                   sync.Mutex
	initialized          bool
	day                  string
	lastSwapOut          uint64
	todayBytes           uint64
	peakSwapUsed         uint64
	peakCompressed       uint64
	warnedDay            string
	lastPersisted        time.Time
	dirty                bool
	externalAlertHandler bool
	onWarningCtx         func(context.Context, SwapWearWarning)
}

// NewSwapWearTracker builds a tracker with DailyThresholdBytes sourced from limits.Caps.
func NewSwapWearTracker(opts SwapWearOptions) *SwapWearTracker {
	loc := opts.Location
	if loc == nil {
		loc = time.Local
	}
	persist := opts.PersistInterval
	if persist <= 0 {
		persist = DefaultPersistInterval
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &SwapWearTracker{
		threshold:       opts.DailyThresholdBytes,
		store:           opts.Store,
		loc:             loc,
		persistInterval: persist,
		onWarning:       opts.OnWarning,
		alerts:          opts.Alerts,
		audit:           opts.Audit,
		log:             logger,
	}
}

// Load restores today's accumulated swapout_bytes and peaks from metrics_daily if Store is set.
func (t *SwapWearTracker) Load(ctx context.Context, now time.Time) error {
	if t.store == nil {
		return nil
	}
	day := now.In(t.loc).Format("2006-01-02")
	var (
		swapOut  sql.NullInt64
		peakSwap sql.NullInt64
		peakComp sql.NullInt64
	)
	err := t.store.Read(ctx, func(rd *store.Reader) error {
		qerr := rd.QueryRowContext(ctx,
			`SELECT swapout_bytes, peak_swap_used, peak_compressed FROM metrics_daily WHERE day = ?`, day).
			Scan(&swapOut, &peakSwap, &peakComp)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		return qerr
	})
	if err != nil {
		return fmt.Errorf("mempressure: load metrics_daily(%s): %w", day, err)
	}

	t.mu.Lock()
	t.day = day
	if swapOut.Valid && swapOut.Int64 > 0 {
		t.todayBytes = uint64(swapOut.Int64)
	}
	if peakSwap.Valid && peakSwap.Int64 > 0 {
		t.peakSwapUsed = uint64(peakSwap.Int64)
	}
	if peakComp.Valid && peakComp.Int64 > 0 {
		t.peakCompressed = uint64(peakComp.Int64)
	}
	if t.threshold > 0 && t.todayBytes > t.threshold {
		t.warnedDay = day
	}
	t.mu.Unlock()
	return nil
}

// Observe incorporates one Sample's cumulative SwapOutBytes, SwapUsedBytes and CompressedBytes.
func (t *SwapWearTracker) Observe(ctx context.Context, s Sample) SwapWearStatus {
	day := s.At.In(t.loc).Format("2006-01-02")

	t.mu.Lock()
	var (
		prevToFlush *DailyStats
		shouldFlush bool
		warning     *SwapWearWarning
	)

	if t.day != "" && t.day != day {
		if t.dirty && t.store != nil {
			prevToFlush = &DailyStats{
				Day:            t.day,
				SwapOutBytes:   t.todayBytes,
				PeakSwapUsed:   t.peakSwapUsed,
				PeakCompressed: t.peakCompressed,
			}
		}
		t.day = day
		t.todayBytes = 0
		t.peakSwapUsed = 0
		t.peakCompressed = 0
		t.dirty = false
	}
	if t.day == "" {
		t.day = day
	}

	if !t.initialized {
		t.initialized = true
		t.lastSwapOut = s.SwapOutBytes
	} else {
		var delta uint64
		if s.SwapOutBytes >= t.lastSwapOut {
			delta = s.SwapOutBytes - t.lastSwapOut
		} else {
			// Counter reset across host reboot (Dev Plan §19.5).
			delta = s.SwapOutBytes
		}
		t.lastSwapOut = s.SwapOutBytes
		if delta > 0 {
			t.todayBytes += delta
			t.dirty = true
		}
	}

	if s.SwapUsedBytes > t.peakSwapUsed {
		t.peakSwapUsed = s.SwapUsedBytes
		t.dirty = true
	}
	if s.CompressedBytes > t.peakCompressed {
		t.peakCompressed = s.CompressedBytes
		t.dirty = true
	}

	if t.threshold > 0 && t.todayBytes > t.threshold && t.warnedDay != day {
		t.warnedDay = day
		warning = &SwapWearWarning{
			Day:            day,
			TodayBytes:     t.todayBytes,
			ThresholdBytes: t.threshold,
			At:             s.At,
		}
	}

	if t.store != nil && t.dirty && (t.lastPersisted.IsZero() || s.At.Sub(t.lastPersisted) >= t.persistInterval) {
		shouldFlush = true
	}

	st := t.statusLocked()
	var curToFlush *DailyStats
	if shouldFlush {
		curToFlush = &DailyStats{
			Day:            t.day,
			SwapOutBytes:   t.todayBytes,
			PeakSwapUsed:   t.peakSwapUsed,
			PeakCompressed: t.peakCompressed,
		}
		t.lastPersisted = s.At
		t.dirty = false
	}
	t.mu.Unlock()

	if prevToFlush != nil {
		if err := t.persist(ctx, *prevToFlush); err != nil {
			t.log.Error("mempressure: persist rolled-over metrics_daily failed", "day", prevToFlush.Day, "err", err)
		}
	}
	if curToFlush != nil {
		if err := t.persist(ctx, *curToFlush); err != nil {
			t.log.Error("mempressure: persist metrics_daily failed", "day", curToFlush.Day, "err", err)
		}
	}
	if warning != nil {
		t.emitWarning(ctx, *warning)
	}
	return st
}

func (t *SwapWearTracker) setWarningHandler(suppressOwnAlerts bool, fn func(context.Context, SwapWearWarning)) {
	t.mu.Lock()
	t.externalAlertHandler = suppressOwnAlerts
	t.onWarningCtx = fn
	t.mu.Unlock()
}

func (t *SwapWearTracker) emitWarning(ctx context.Context, w SwapWearWarning) {
	t.log.Warn("daily swap wear threshold exceeded",
		"day", w.Day,
		"today_bytes", w.TodayBytes,
		"threshold_bytes", w.ThresholdBytes,
	)
	detail := swapWearAlertDetail(w)
	if t.audit != nil {
		if err := t.audit.Record(ctx, AuditEvent{
			Action: "hub.swap_wear_warning",
			Actor:  "system",
			Target: w.Day,
			Detail: detail,
		}); err != nil {
			t.log.Error("mempressure: audit hub.swap_wear_warning failed", "err", err)
		}
	}

	t.mu.Lock()
	suppressOwn := t.externalAlertHandler
	handler := t.onWarningCtx
	t.mu.Unlock()

	if !suppressOwn && t.alerts != nil {
		if err := t.alerts.Raise(ctx, Alert{
			Kind:      AlertKindMemoryPressure,
			Severity:  "warning",
			DedupeKey: DedupeKeySwapWearPrefix + w.Day,
			Detail:    detail,
		}); err != nil {
			t.log.Error("mempressure: raise hub_memory_pressure (swap_wear) failed", "err", err)
		}
	}
	if handler != nil {
		handler(ctx, w)
	}
	if t.onWarning != nil {
		t.onWarning(w)
	}
}

func swapWearAlertDetail(w SwapWearWarning) map[string]any {
	return map[string]any{
		"subkind":         "swap_wear",
		"day":             w.Day,
		"today_bytes":     w.TodayBytes,
		"today_gb":        formatGiB(w.TodayBytes),
		"threshold_bytes": w.ThresholdBytes,
		"threshold_gb":    formatGiB(w.ThresholdBytes),
		"summary_key":     SwapWearKey,
		"banner_key":      SwapWearBannerKey,
	}
}

func formatGiB(b uint64) string {
	gb := float64(b) / bytesPerGiB
	rounded := math.Round(gb*10) / 10
	if math.Abs(rounded-math.Round(rounded)) < 1e-9 {
		return fmt.Sprintf("%.0f", rounded)
	}
	return fmt.Sprintf("%.1f", rounded)
}

// Flush writes today's in-memory metrics to metrics_daily immediately when Store is configured.
func (t *SwapWearTracker) Flush(ctx context.Context) error {
	if t.store == nil {
		return nil
	}
	t.mu.Lock()
	if t.day == "" {
		t.mu.Unlock()
		return nil
	}
	row := DailyStats{
		Day:            t.day,
		SwapOutBytes:   t.todayBytes,
		PeakSwapUsed:   t.peakSwapUsed,
		PeakCompressed: t.peakCompressed,
	}
	t.dirty = false
	t.mu.Unlock()
	return t.persist(ctx, row)
}

func (t *SwapWearTracker) persist(ctx context.Context, row DailyStats) error {
	return t.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO metrics_daily (day, swapout_bytes, peak_swap_used, peak_compressed)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(day) DO UPDATE SET
				swapout_bytes   = excluded.swapout_bytes,
				peak_swap_used  = MAX(COALESCE(metrics_daily.peak_swap_used, 0), excluded.peak_swap_used),
				peak_compressed = MAX(COALESCE(metrics_daily.peak_compressed, 0), excluded.peak_compressed)`,
			row.Day, int64(row.SwapOutBytes), int64(row.PeakSwapUsed), int64(row.PeakCompressed))
		if err != nil {
			return fmt.Errorf("mempressure: upsert metrics_daily(%s): %w", row.Day, err)
		}
		return nil
	})
}

// History reads up to the most recent days rows from metrics_daily (oldest first).
func (t *SwapWearTracker) History(ctx context.Context, days int) ([]DailyStats, error) {
	if t.store == nil || days <= 0 {
		return nil, nil
	}
	var out []DailyStats
	err := t.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT day, COALESCE(swapout_bytes, 0), COALESCE(peak_swap_used, 0), COALESCE(peak_compressed, 0)
			FROM metrics_daily
			ORDER BY day DESC
			LIMIT ?`, days)
		if err != nil {
			return fmt.Errorf("mempressure: query metrics_daily: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				d          string
				sw, ps, pc int64
			)
			if err := rows.Scan(&d, &sw, &ps, &pc); err != nil {
				return err
			}
			out = append(out, DailyStats{
				Day:            d,
				SwapOutBytes:   uint64(max(sw, 0)),
				PeakSwapUsed:   uint64(max(ps, 0)),
				PeakCompressed: uint64(max(pc, 0)),
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	// Reverse to chronological order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// Status returns the current day's swap-wear snapshot.
func (t *SwapWearTracker) Status() SwapWearStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.statusLocked()
}

// StatusStripWarning returns the P18 status-strip warning state for today's swap writes.
func (t *SwapWearTracker) StatusStripWarning() SwapWearStripWarning {
	st := t.Status()
	todayGiB := float64(st.TodayBytes) / bytesPerGiB
	threshGiB := float64(st.ThresholdBytes) / bytesPerGiB
	gbText := formatGiB(st.TodayBytes)
	return SwapWearStripWarning{
		Active:         st.Warning,
		Day:            st.Day,
		TodayBytes:     st.TodayBytes,
		ThresholdBytes: st.ThresholdBytes,
		TodayGiB:       todayGiB,
		ThresholdGiB:   threshGiB,
		Key:            SwapWearKey,
		BannerKey:      SwapWearBannerKey,
		SummaryLine:    fmt.Sprintf("Swap writes today: %s GB", gbText),
		BannerLine:     fmt.Sprintf("Swap writes today: %s GB · heavy swapping wears the SSD; see Hub profile help", gbText),
	}
}

// WeeklyReport returns the swap-wear series for the last days (default 7) including live today's
// in-memory accumulator, along with the formatted weekly-report summary line (Master Plan 21.6).
func (t *SwapWearTracker) WeeklyReport(ctx context.Context, days int) (WeeklySwapWearSummary, error) {
	if days <= 0 {
		days = 7
	}
	hist, err := t.History(ctx, days)
	if err != nil {
		return WeeklySwapWearSummary{}, err
	}
	cur := t.Status()
	if cur.Day != "" {
		live := DailyStats{
			Day:            cur.Day,
			SwapOutBytes:   cur.TodayBytes,
			PeakSwapUsed:   cur.PeakSwapUsed,
			PeakCompressed: cur.PeakCompressed,
		}
		merged := false
		for i := range hist {
			if hist[i].Day == cur.Day {
				if live.SwapOutBytes > hist[i].SwapOutBytes {
					hist[i].SwapOutBytes = live.SwapOutBytes
				}
				if live.PeakSwapUsed > hist[i].PeakSwapUsed {
					hist[i].PeakSwapUsed = live.PeakSwapUsed
				}
				if live.PeakCompressed > hist[i].PeakCompressed {
					hist[i].PeakCompressed = live.PeakCompressed
				}
				merged = true
				break
			}
		}
		if !merged {
			hist = append(hist, live)
			if len(hist) > days {
				hist = hist[len(hist)-days:]
			}
		}
	}
	return BuildWeeklySwapWearSummary(hist, cur.ThresholdBytes), nil
}

// BuildWeeklySwapWearSummary summarizes a chronological slice of daily swap-wear stats into a
// weekly report payload and human-readable line (Master Plan 21.6, 21.14; Dev Plan §19.5).
func BuildWeeklySwapWearSummary(days []DailyStats, thresholdBytes uint64) WeeklySwapWearSummary {
	out := WeeklySwapWearSummary{
		Days:           append([]DailyStats(nil), days...),
		ThresholdBytes: thresholdBytes,
	}
	series := make([]string, 0, len(days))
	for _, d := range days {
		out.TotalBytes += d.SwapOutBytes
		if d.SwapOutBytes > out.PeakBytes || out.PeakDay == "" {
			out.PeakBytes = d.SwapOutBytes
			out.PeakDay = d.Day
		}
		if thresholdBytes > 0 && d.SwapOutBytes > thresholdBytes {
			out.DaysOverThreshold++
		}
		series = append(series, fmt.Sprintf("%s: %s GB", d.Day, formatGiB(d.SwapOutBytes)))
	}
	out.ScaleOutTrigger = out.DaysOverThreshold >= 3
	threshText := formatGiB(thresholdBytes)
	if len(days) == 0 {
		out.SummaryLine = fmt.Sprintf("Swap wear (7d): 0 days over %s GB threshold (no data yet)", threshText)
		return out
	}
	dayWord := "days"
	if out.DaysOverThreshold == 1 {
		dayWord = "day"
	}
	base := fmt.Sprintf(
		"Swap wear (%dd): %d %s over %s GB threshold (peak %s GB on %s; series: %s)",
		len(days),
		out.DaysOverThreshold,
		dayWord,
		threshText,
		formatGiB(out.PeakBytes),
		out.PeakDay,
		strings.Join(series, ", "),
	)
	if out.ScaleOutTrigger {
		base += " · scale-out trigger reached: lower caps or add a build node"
	}
	out.SummaryLine = base
	return out
}

func (t *SwapWearTracker) statusLocked() SwapWearStatus {
	return SwapWearStatus{
		Day:            t.day,
		TodayBytes:     t.todayBytes,
		PeakSwapUsed:   t.peakSwapUsed,
		PeakCompressed: t.peakCompressed,
		ThresholdBytes: t.threshold,
		Warning:        t.threshold > 0 && t.todayBytes > t.threshold,
	}
}
