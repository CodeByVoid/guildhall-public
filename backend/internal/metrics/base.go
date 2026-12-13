package metrics

import (
	"os"
	"runtime"
	"runtime/debug"
	"time"
)

// StoreRecorder receives observations from internal/store (Master Plan C9, ADR 0022).
type StoreRecorder interface {
	SetQueueLength(n int)
	ObserveTx(duration time.Duration, events int, err error)
	IncBusy()
}

// StreamRecorder receives observations from internal/stream (Master Plan C2, WP-016).
type StreamRecorder interface {
	SetConnections(n int)
	AddConnections(delta int)
	SetSubscriptions(n int)
	IncEventsPublished(n int)
	IncFrame(frameType string)
	IncResync(reason string)
	IncGap()
	ObserveFanout(d time.Duration)
}

// AuditRecorder receives observations from internal/audit (Master Plan C11, WP-018).
type AuditRecorder interface {
	IncRecord(domain string)
	SetVerifyLastSuccess(unixSeconds float64)
	IncVerifyFailure()
}

type storeRecorder struct {
	queueLen *Gauge
	txSec    *Histogram
	commits  *Counter
	errors   *Counter
	events   *Counter
	busy     *Counter
}

func (s *storeRecorder) SetQueueLength(n int) { s.queueLen.Set(float64(n)) }

func (s *storeRecorder) ObserveTx(duration time.Duration, events int, err error) {
	s.txSec.Observe(duration.Seconds())
	if err != nil {
		s.errors.Inc()
		return
	}
	s.commits.Inc()
	if events > 0 {
		s.events.Add(float64(events))
	}
}

func (s *storeRecorder) IncBusy() { s.busy.Inc() }

type streamRecorder struct {
	conns   *Gauge
	subs    *Gauge
	events  *Counter
	frames  *CounterVec
	resyncs *CounterVec
	gaps    *Counter
	fanout  *Histogram
}

func (s *streamRecorder) SetConnections(n int)          { s.conns.Set(float64(n)) }
func (s *streamRecorder) AddConnections(delta int)      { s.conns.Add(float64(delta)) }
func (s *streamRecorder) SetSubscriptions(n int)        { s.subs.Set(float64(n)) }
func (s *streamRecorder) IncEventsPublished(n int)      { s.events.Add(float64(n)) }
func (s *streamRecorder) IncFrame(frameType string)     { s.frames.With(frameType).Inc() }
func (s *streamRecorder) IncResync(reason string)       { s.resyncs.With(reason).Inc() }
func (s *streamRecorder) IncGap()                       { s.gaps.Inc() }
func (s *streamRecorder) ObserveFanout(d time.Duration) { s.fanout.Observe(d.Seconds()) }

type auditRecorder struct {
	records        *CounterVec
	lastVerifyOK   *Gauge
	verifyFailures *Counter
}

func (a *auditRecorder) IncRecord(domain string) {
	if domain == "" {
		domain = "unknown"
	}
	a.records.With(domain).Inc()
}

func (a *auditRecorder) SetVerifyLastSuccess(unixSeconds float64) { a.lastVerifyOK.Set(unixSeconds) }
func (a *auditRecorder) IncVerifyFailure()                        { a.verifyFailures.Inc() }

// Store returns the StoreRecorder wired to this registry.
func (r *Registry) Store() StoreRecorder { return r.storeRec }

// Stream returns the StreamRecorder wired to this registry.
func (r *Registry) Stream() StreamRecorder { return r.streamRec }

// Audit returns the AuditRecorder wired to this registry.
func (r *Registry) Audit() AuditRecorder { return r.auditRec }

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func (r *Registry) initBase(opts Options) {
	startedAt := time.Now()

	// Process metrics (Master Plan C23/C24 & WP-018).
	procInfo := must(r.RegisterGaugeVec(
		"guildhall_process_info",
		"Static metadata for the running guildd process.",
		"boot_id", "profile", "version",
	))
	procInfo.With(opts.BootID, opts.Profile, opts.Version).Set(1)

	startTime := must(r.RegisterGauge(
		"guildhall_process_start_time_seconds",
		"Process start time in Unix epoch seconds.",
	))
	startTime.Set(float64(startedAt.UnixNano()) / 1e9)

	uptime := must(r.RegisterGauge(
		"guildhall_process_uptime_seconds",
		"Seconds since guildd started.",
	))
	goroutines := must(r.RegisterGauge(
		"guildhall_process_goroutines",
		"Current number of goroutines.",
	))
	heapAlloc := must(r.RegisterGauge(
		"guildhall_process_heap_alloc_bytes",
		"Bytes of allocated heap objects.",
	))
	heapInuse := must(r.RegisterGauge(
		"guildhall_process_heap_inuse_bytes",
		"Bytes in in-use heap spans.",
	))
	sysBytes := must(r.RegisterGauge(
		"guildhall_process_sys_bytes",
		"Total bytes of memory obtained from the OS.",
	))
	goMemLimit := must(r.RegisterGauge(
		"guildhall_process_gomemlimit_bytes",
		"Effective Go runtime soft memory limit (GOMEMLIMIT) in bytes.",
	))

	// Store metrics (Master Plan C9, ADR 0022).
	r.storeRec = &storeRecorder{
		queueLen: must(r.RegisterGauge("guildhall_store_queue_length", "Current depth of the SQLite writer queue.")),
		txSec: must(r.RegisterHistogram("guildhall_store_tx_seconds", "Duration of SQLite write commit groups in seconds.",
			[]float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5})),
		commits: must(r.RegisterCounter("guildhall_store_commits_total", "Total SQLite write commit groups committed.")),
		errors:  must(r.RegisterCounter("guildhall_store_errors_total", "Total SQLite write commit group errors.")),
		events:  must(r.RegisterCounter("guildhall_store_events_appended_total", "Total stream events appended to the store.")),
		busy:    must(r.RegisterCounter("guildhall_store_busy_total", "Total store write requests rejected with ErrBusy.")),
	}
	dbBytes := must(r.RegisterGauge("guildhall_store_db_bytes", "Size of the SQLite database file in bytes."))
	walBytes := must(r.RegisterGauge("guildhall_store_wal_bytes", "Size of the SQLite WAL file in bytes."))

	// Stream metrics (Master Plan C2).
	r.streamRec = &streamRecorder{
		conns:   must(r.RegisterGauge("guildhall_stream_connections", "Active stream WebSocket connections.")),
		subs:    must(r.RegisterGauge("guildhall_stream_subscriptions", "Active stream topic subscriptions.")),
		events:  must(r.RegisterCounter("guildhall_stream_events_published_total", "Total events published onto stream topics.")),
		frames:  must(r.RegisterCounterVec("guildhall_stream_frames_total", "Total stream frames sent by type.", "type")),
		resyncs: must(r.RegisterCounterVec("guildhall_stream_resyncs_total", "Total stream resyncs sent by reason.", "reason")),
		gaps:    must(r.RegisterCounter("guildhall_stream_gaps_total", "Total stream sequence gaps detected.")),
		fanout: must(r.RegisterHistogram("guildhall_stream_fanout_seconds", "Append-to-send stream fanout latency in seconds.",
			[]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2})),
	}

	// Audit metrics (Master Plan C11).
	r.auditRec = &auditRecorder{
		records:        must(r.RegisterCounterVec("guildhall_audit_records_total", "Total audit records appended by action domain.", "domain")),
		lastVerifyOK:   must(r.RegisterGauge("guildhall_audit_verify_last_success_timestamp", "Unix timestamp of the last passing audit chain verification.")),
		verifyFailures: must(r.RegisterCounter("guildhall_audit_verify_failures_total", "Total failed audit chain verifications.")),
	}

	// Self-metric (Master Plan C24).
	r.seriesG = must(r.RegisterGauge("guildhall_metrics_series", "Current number of registered metric series."))

	r.AddCollector(func() {
		uptime.Set(time.Since(startedAt).Seconds())
		goroutines.Set(float64(runtime.NumGoroutine()))
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		heapAlloc.Set(float64(ms.HeapAlloc))
		heapInuse.Set(float64(ms.HeapInuse))
		sysBytes.Set(float64(ms.Sys))
		goMemLimit.Set(float64(debug.SetMemoryLimit(-1)))
		if opts.DBPath != "" {
			dbBytes.Set(fileSizeBytes(opts.DBPath))
			walBytes.Set(fileSizeBytes(opts.DBPath + "-wal"))
		}
	})
}

func fileSizeBytes(path string) float64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return float64(fi.Size())
}
