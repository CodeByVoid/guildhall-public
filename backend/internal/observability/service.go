package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AlertRaiser routes ALL observability alerts through internal/alerts.Service (WP-182 boundary).
type AlertRaiser interface {
	Raise(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error)
	Clear(ctx context.Context, dedupeKey string) (alerts.Alert, bool, error)
}

type alertsServiceAdapter struct {
	svc *alerts.Service
}

// NewAlertsAdapter wraps *alerts.Service onto AlertRaiser.
func NewAlertsAdapter(svc *alerts.Service) AlertRaiser {
	if svc == nil {
		return nil
	}
	return alertsServiceAdapter{svc: svc}
}

func (a alertsServiceAdapter) Raise(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error) {
	return a.svc.Raise(ctx, in)
}

func (a alertsServiceAdapter) Clear(ctx context.Context, dedupeKey string) (alerts.Alert, bool, error) {
	return a.svc.Clear(ctx, dedupeKey)
}

// Deps bundles dependencies for Service.
type Deps struct {
	Store        *store.Store
	Alerts       AlertRaiser
	MetricsReg   *metrics.Registry
	Rules        RuleConfig
	RingCapacity int
	Now          func() time.Time
}

// Service manages WP-505 hub observability: 24h/7d ring-buffer series, optional SQLite
// persistence, Prometheus text metrics, and alert rule evaluation via alerts.Service.
type Service struct {
	store  *store.Store
	alerts AlertRaiser
	prom   *PromMetrics
	rules  RuleConfig
	ring   *RingBuffer
	now    func() time.Time

	stateMu     sync.Mutex
	warnSince   *time.Time
	activeKeys  map[string]bool
	schemaReady bool
}

// New constructs an observability Service and registers its Prometheus metrics on MetricsReg.
func New(deps Deps) (*Service, error) {
	if deps.Alerts == nil {
		return nil, errors.New("observability: Alerts raiser is required")
	}
	prom, err := RegisterPromMetrics(deps.MetricsReg)
	if err != nil {
		return nil, err
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store:      deps.Store,
		alerts:     deps.Alerts,
		prom:       prom,
		rules:      deps.Rules.withDefaults(),
		ring:       NewRingBuffer(deps.RingCapacity),
		now:        nowFn,
		activeKeys: make(map[string]bool),
	}, nil
}

// EnsureSchema creates the idempotent SQLite `obs_series` table when Store is configured.
func (s *Service) EnsureSchema(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS obs_series (
				ts_ms INTEGER PRIMARY KEY,
				sample_json TEXT NOT NULL
			)`)
		return err
	})
	if err != nil {
		return fmt.Errorf("observability: create obs_series table: %w", err)
	}
	s.stateMu.Lock()
	s.schemaReady = true
	s.stateMu.Unlock()
	return nil
}

// RecordAndEvaluate stores sample in the 7-day ring buffer, publishes Prometheus gauges, persists
// to SQLite if EnsureSchema ran, and evaluates all WP-505 alert rules through alerts.Service.
func (s *Service) RecordAndEvaluate(ctx context.Context, sample Sample) (EvalOutcome, error) {
	nowTime := s.now().UTC()
	if sample.TimestampMs == 0 {
		sample.TimestampMs = nowTime.UnixMilli()
	} else {
		nowTime = time.UnixMilli(sample.TimestampMs).UTC()
	}
	if sample.MemoryPressure == "" {
		sample.MemoryPressure = PressureNormal
	}

	s.ring.Push(sample)
	s.prom.RecordSample(sample)

	s.stateMu.Lock()
	persist := s.store != nil && s.schemaReady
	s.stateMu.Unlock()
	if persist {
		if raw, err := json.Marshal(sample); err == nil {
			_ = s.store.Tx(ctx, func(w *store.Writer) error {
				_, e := w.ExecContext(ctx,
					`INSERT OR REPLACE INTO obs_series (ts_ms, sample_json) VALUES (?, ?)`,
					sample.TimestampMs, string(raw))
				return e
			})
		}
	}

	return s.evaluateRules(ctx, sample, nowTime)
}

// QuerySeries returns ordered samples and peak summary statistics for Window24h or Window7d.
func (s *Service) QuerySeries(window SeriesWindow) SeriesResult {
	nowMs := s.now().UTC().UnixMilli()
	fromMs := nowMs - window.Duration().Milliseconds()
	samples := s.ring.Query(fromMs, nowMs)

	summary := SeriesSummary{
		SampleCount:        len(samples),
		PeakMemoryPressure: PressureNormal,
	}
	for i := range samples {
		pt := samples[i]
		if pt.MemoryPressure.NumericLevel() > summary.PeakMemoryPressure.NumericLevel() {
			summary.PeakMemoryPressure = pt.MemoryPressure
		}
		if pt.MemoryPressure == PressureCritical {
			summary.CriticalSpikeCount++
		}
		if pt.QueueWaitP95Ms > summary.MaxQueueWaitP95Ms {
			summary.MaxQueueWaitP95Ms = pt.QueueWaitP95Ms
		}
		if pt.SwapUsedBytes > summary.MaxSwapUsedBytes {
			summary.MaxSwapUsedBytes = pt.SwapUsedBytes
		}
		if pt.CompressedMemoryBytes > summary.MaxCompressedBytes {
			summary.MaxCompressedBytes = pt.CompressedMemoryBytes
		}
		if pt.TurnLatencyP95Ms > summary.MaxTurnLatencyP95Ms {
			summary.MaxTurnLatencyP95Ms = pt.TurnLatencyP95Ms
		}
		if pt.FanoutLatencyMs > summary.MaxFanoutLatencyMs {
			summary.MaxFanoutLatencyMs = pt.FanoutLatencyMs
		}
		if pt.DiskUsedPercent > summary.MaxDiskUsedPercent {
			summary.MaxDiskUsedPercent = pt.DiskUsedPercent
		}
	}
	if len(samples) > 0 {
		last := cloneSample(samples[len(samples)-1])
		summary.Latest = &last
	}

	return SeriesResult{
		Window:  window,
		FromMs:  fromMs,
		ToMs:    nowMs,
		Samples: samples,
		Summary: summary,
	}
}

func (s *Service) evaluateRules(ctx context.Context, sample Sample, now time.Time) (EvalOutcome, error) {
	var out EvalOutcome

	raise := func(in alerts.RaiseInput) error {
		res, err := s.alerts.Raise(ctx, in)
		if err != nil {
			return err
		}
		s.stateMu.Lock()
		s.activeKeys[in.DedupeKey] = true
		s.stateMu.Unlock()
		out.RaisedAlertIDs = append(out.RaisedAlertIDs, res.Alert.ID)
		out.RaisedKeys = append(out.RaisedKeys, in.DedupeKey)
		return nil
	}
	clearIfActive := func(dedupeKey string) error {
		s.stateMu.Lock()
		active := s.activeKeys[dedupeKey]
		s.stateMu.Unlock()
		if !active {
			return nil
		}
		if _, ok, err := s.alerts.Clear(ctx, dedupeKey); err != nil {
			return err
		} else if ok {
			out.ClearedKeys = append(out.ClearedKeys, dedupeKey)
		}
		s.stateMu.Lock()
		delete(s.activeKeys, dedupeKey)
		s.stateMu.Unlock()
		return nil
	}

	// Rule 1: Memory guard critical (immediate critical alert) or sustained warn > 30 min.
	const keyMem = "obs:hub_memory_pressure"
	switch sample.MemoryPressure {
	case PressureCritical:
		s.stateMu.Lock()
		s.warnSince = nil
		s.stateMu.Unlock()
		if err := raise(alerts.RaiseInput{
			Kind:       alerts.KindHubMemoryPressure,
			Severity:   alerts.SeverityCritical,
			Source:     "observability",
			SubjectRef: "hub",
			DedupeKey:  keyMem,
			Params: map[string]string{
				"level":            string(PressureCritical),
				"swap_used_bytes":  strconv.FormatInt(sample.SwapUsedBytes, 10),
				"compressed_bytes": strconv.FormatInt(sample.CompressedMemoryBytes, 10),
			},
		}); err != nil {
			return out, err
		}
	case PressureWarn:
		s.stateMu.Lock()
		if s.warnSince == nil {
			t := now
			s.warnSince = &t
		}
		sustained := now.Sub(*s.warnSince) >= s.rules.MemWarnSustainedFor
		s.stateMu.Unlock()
		if sustained {
			if err := raise(alerts.RaiseInput{
				Kind:       alerts.KindHubMemoryPressure,
				Severity:   alerts.SeverityWarning,
				Source:     "observability",
				SubjectRef: "hub",
				DedupeKey:  keyMem,
				Params: map[string]string{
					"level":            string(PressureWarn),
					"swap_used_bytes":  strconv.FormatInt(sample.SwapUsedBytes, 10),
					"compressed_bytes": strconv.FormatInt(sample.CompressedMemoryBytes, 10),
				},
			}); err != nil {
				return out, err
			}
		}
	default:
		s.stateMu.Lock()
		s.warnSince = nil
		s.stateMu.Unlock()
		if err := clearIfActive(keyMem); err != nil {
			return out, err
		}
	}

	// Rule 2: Disk >= 85% (critical) or >= 80% (warning).
	const keyDisk = "obs:disk_threshold"
	switch {
	case sample.DiskUsedPercent >= s.rules.DiskCriticalPercent:
		if err := raise(alerts.RaiseInput{
			Kind:       alerts.KindDiskThreshold,
			Severity:   alerts.SeverityCritical,
			Source:     "observability",
			SubjectRef: "hub_disk",
			DedupeKey:  keyDisk,
			Params: map[string]string{
				"disk_used_percent": fmt.Sprintf("%.1f", sample.DiskUsedPercent),
			},
		}); err != nil {
			return out, err
		}
	case sample.DiskUsedPercent >= s.rules.DiskWarnPercent:
		if err := raise(alerts.RaiseInput{
			Kind:       alerts.KindDiskThreshold,
			Severity:   alerts.SeverityWarning,
			Source:     "observability",
			SubjectRef: "hub_disk",
			DedupeKey:  keyDisk,
			Params: map[string]string{
				"disk_used_percent": fmt.Sprintf("%.1f", sample.DiskUsedPercent),
			},
		}); err != nil {
			return out, err
		}
	default:
		if err := clearIfActive(keyDisk); err != nil {
			return out, err
		}
	}

	// Rule 3: Build node offline > 10 minutes.
	for _, n := range sample.NodeStates {
		keyNode := "obs:node_offline:" + n.NodeID
		if n.State == "offline" && n.OfflineFor > s.rules.NodeOfflineAfter {
			if err := raise(alerts.RaiseInput{
				Kind:       alerts.KindNodeOffline,
				Severity:   alerts.SeverityWarning,
				Source:     "observability",
				SubjectRef: "node:" + n.NodeID,
				DedupeKey:  keyNode,
				Params: map[string]string{
					"node_id":         n.NodeID,
					"node_name":       n.Name,
					"offline_minutes": strconv.Itoa(int(n.OfflineFor.Minutes())),
				},
			}); err != nil {
				return out, err
			}
		} else if n.State == "online" {
			if err := clearIfActive(keyNode); err != nil {
				return out, err
			}
		}
	}

	// Rule 4: Queue wait p95 > 15 minutes.
	const keyQueue = "obs:queue_wait_high"
	if time.Duration(sample.QueueWaitP95Ms)*time.Millisecond > s.rules.QueueWaitP95Threshold {
		if err := raise(alerts.RaiseInput{
			Kind:       alerts.KindQueueWaitHigh,
			Severity:   alerts.SeverityWarning,
			Source:     "observability",
			SubjectRef: "buildq",
			DedupeKey:  keyQueue,
			Params: map[string]string{
				"queue_wait_p95_ms": strconv.FormatInt(sample.QueueWaitP95Ms, 10),
			},
		}); err != nil {
			return out, err
		}
	} else {
		if err := clearIfActive(keyQueue); err != nil {
			return out, err
		}
	}

	// Rule 5: Daily swap writes exceeding threshold (20 GiB lean).
	const keySwap = "obs:swap_wear"
	if sample.SwapWritesDailyBytes > s.rules.SwapWritesDailyBytesLimit {
		if err := raise(alerts.RaiseInput{
			Kind:       alerts.KindSwapWear,
			Severity:   alerts.SeverityWarning,
			Source:     "observability",
			SubjectRef: "hub_swap",
			DedupeKey:  keySwap,
			Params: map[string]string{
				"swap_writes_daily_bytes": strconv.FormatInt(sample.SwapWritesDailyBytes, 10),
			},
		}); err != nil {
			return out, err
		}
	} else {
		if err := clearIfActive(keySwap); err != nil {
			return out, err
		}
	}

	// Rule 6: Watchdog restarts > 3 in 10 minutes.
	const keyWatchdog = "obs:watchdog_restart"
	if sample.WatchdogRestarts10m > s.rules.WatchdogRestartsLimit10m {
		if err := raise(alerts.RaiseInput{
			Kind:       alerts.KindWatchdogRestart,
			Severity:   alerts.SeverityWarning,
			Source:     "observability",
			SubjectRef: "hub_watchdog",
			DedupeKey:  keyWatchdog,
			Params: map[string]string{
				"restarts_10m": strconv.Itoa(sample.WatchdogRestarts10m),
			},
		}); err != nil {
			return out, err
		}
	} else {
		if err := clearIfActive(keyWatchdog); err != nil {
			return out, err
		}
	}

	return out, nil
}
