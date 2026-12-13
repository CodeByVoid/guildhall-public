package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// ---------- Deferred startup adapters for profile.Start ----------

// deferredProfileAudit implements profile.AuditSink so profile.Start can resolve immutable caps
// BEFORE store.Open (Master Plan C16) while still persisting any start-up refusal audit entries
// (hub.profile_refused, hub.disk_class_refused) into the real hash-chained audit log as soon as it opens.
type deferredProfileAudit struct {
	mu      sync.Mutex
	sink    profile.AuditSink
	pending []profile.AuditEvent
}

func newDeferredProfileAudit() *deferredProfileAudit {
	return &deferredProfileAudit{}
}

func (a *deferredProfileAudit) Record(ctx context.Context, ev profile.AuditEvent) error {
	a.mu.Lock()
	sink := a.sink
	if sink == nil {
		a.pending = append(a.pending, ev)
		a.mu.Unlock()
		return nil
	}
	a.mu.Unlock()
	return sink.Record(ctx, ev)
}

// Attach flushes all buffered start-up audit events to sink in order and switches future calls
// (such as AdminService.SetHubProfile) to write directly to sink.
func (a *deferredProfileAudit) Attach(ctx context.Context, sink profile.AuditSink) error {
	if sink == nil {
		return errors.New("guildd: deferred profile audit sink is nil")
	}
	a.mu.Lock()
	queued := a.pending
	a.pending = nil
	a.sink = sink
	a.mu.Unlock()

	for _, ev := range queued {
		if err := sink.Record(ctx, ev); err != nil {
			return fmt.Errorf("flush profile audit %s: %w", ev.Action, err)
		}
	}
	return nil
}

type queuedPublish struct {
	topic   string
	event   string
	payload any
}

// deferredProfilePublisher implements profile.Publisher so profile.Start's initial hub.profile
// publication is flushed into stream.Hub as soon as the store and stream hub are ready, and all
// subsequent SetHubProfile updates publish live.
type deferredProfilePublisher struct {
	mu      sync.Mutex
	pub     profile.Publisher
	pending []queuedPublish
}

func newDeferredProfilePublisher() *deferredProfilePublisher {
	return &deferredProfilePublisher{}
}

func (p *deferredProfilePublisher) Publish(ctx context.Context, topic, event string, payload any) error {
	p.mu.Lock()
	pub := p.pub
	if pub == nil {
		p.pending = append(p.pending, queuedPublish{topic: topic, event: event, payload: payload})
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()
	return pub.Publish(ctx, topic, event, payload)
}

func (p *deferredProfilePublisher) Attach(ctx context.Context, pub profile.Publisher) error {
	if pub == nil {
		return errors.New("guildd: deferred profile publisher is nil")
	}
	p.mu.Lock()
	queued := p.pending
	p.pending = nil
	p.pub = pub
	p.mu.Unlock()

	for _, q := range queued {
		if err := pub.Publish(ctx, q.topic, q.event, q.payload); err != nil {
			return fmt.Errorf("flush profile publish %s/%s: %w", q.topic, q.event, err)
		}
	}
	return nil
}

// ---------- Late-binding Reauthorizer (breaks identity <-> stream cycle) ----------

type lateReauthorizer struct {
	hub atomic.Pointer[stream.Hub]
}

func (r *lateReauthorizer) Set(h *stream.Hub) {
	r.hub.Store(h)
}

func (r *lateReauthorizer) RevokeDevice(ctx context.Context, deviceID string) error {
	if h := r.hub.Load(); h != nil {
		return h.RevokeDevice(ctx, deviceID)
	}
	return nil
}

func (r *lateReauthorizer) ReauthorizeMember(ctx context.Context, memberID string, rolesVersion int64) error {
	if h := r.hub.Load(); h != nil {
		return h.ReauthorizeMember(ctx, memberID, rolesVersion)
	}
	return nil
}

// ---------- Late-binding WallPairer (breaks identity <-> wall cycle) ----------

type lateWallPairer struct {
	mu     sync.RWMutex
	pairer identity.WallPairer
}

func (l *lateWallPairer) Set(p identity.WallPairer) {
	l.mu.Lock()
	l.pairer = p
	l.mu.Unlock()
}

func (l *lateWallPairer) PairWall(ctx context.Context, in identity.WallPairInput) (identity.WallPairOutput, error) {
	l.mu.RLock()
	p := l.pairer
	l.mu.RUnlock()
	if p == nil {
		return identity.WallPairOutput{}, errors.New("guildd: wall service not initialized")
	}
	return p.PairWall(ctx, in)
}

// ---------- Late-binding WelcomeProvider (wraps identity with WP-518 feature flags) ----------

type lateWelcomeProvider struct {
	mu sync.RWMutex
	p  stream.WelcomeProvider
}

func (l *lateWelcomeProvider) Set(p stream.WelcomeProvider) {
	l.mu.Lock()
	l.p = p
	l.mu.Unlock()
}

func (l *lateWelcomeProvider) LoadWelcome(ctx context.Context, sess identity.Session) (stream.MemberWelcome, error) {
	l.mu.RLock()
	p := l.p
	l.mu.RUnlock()
	if p == nil {
		return stream.MemberWelcome{}, nil
	}
	return p.LoadWelcome(ctx, sess)
}

// ---------- Late-binding Stream WallVerifier & AuditSink (breaks stream <-> wall cycle) ----------

type lateStreamWallVerifier struct {
	mu sync.RWMutex
	v  stream.WallVerifier
}

func (l *lateStreamWallVerifier) Set(v stream.WallVerifier) {
	l.mu.Lock()
	l.v = v
	l.mu.Unlock()
}

func (l *lateStreamWallVerifier) VerifyWallToken(ctx context.Context, rawToken string) (stream.WallSession, error) {
	l.mu.RLock()
	v := l.v
	l.mu.RUnlock()
	if v == nil {
		return stream.WallSession{}, identity.ErrTokenExpired
	}
	return v.VerifyWallToken(ctx, rawToken)
}

type lateStreamAuditSink struct {
	mu   sync.RWMutex
	sink stream.AuditSink
}

func (l *lateStreamAuditSink) Set(s stream.AuditSink) {
	l.mu.Lock()
	l.sink = s
	l.mu.Unlock()
}

func (l *lateStreamAuditSink) Record(ctx context.Context, ev stream.AuditEvent) error {
	l.mu.RLock()
	s := l.sink
	l.mu.RUnlock()
	if s == nil {
		return nil
	}
	return s.Record(ctx, ev)
}

// ---------- Late-binding TurnTokenVerifier (breaks buildq <-> turns cycle) ----------

type lateTurnTokenVerifier struct {
	mu sync.RWMutex
	v  buildq.TurnTokenVerifier
}

func (l *lateTurnTokenVerifier) Set(v buildq.TurnTokenVerifier) {
	l.mu.Lock()
	l.v = v
	l.mu.Unlock()
}

func (l *lateTurnTokenVerifier) VerifyTurnToken(ctx context.Context, rawToken string) (buildq.TurnClaims, error) {
	l.mu.RLock()
	v := l.v
	l.mu.RUnlock()
	if v == nil {
		return buildq.TurnClaims{}, buildq.ErrUnauthenticated
	}
	return v.VerifyTurnToken(ctx, rawToken)
}

// ---------- BuildQueue adapter for turns.BuildQueuePort ----------

type turnsBuildQueueAdapter struct {
	q *buildq.Queue
}

func (a turnsBuildQueueAdapter) CancelTurnJobs(ctx context.Context, turnID string) error {
	if a.q == nil || turnID == "" {
		return nil
	}
	jobs, _, err := a.q.ListQueue(ctx, buildq.ListOptions{})
	if err != nil {
		return err
	}
	var errs []error
	for _, j := range jobs {
		if j.TurnID == turnID && !j.State.IsTerminal() {
			if _, cerr := a.q.Cancel(ctx, j.ID, "system", "turn_stopped", ""); cerr != nil {
				errs = append(errs, cerr)
			}
		}
	}
	return errors.Join(errs...)
}

func (a turnsBuildQueueAdapter) PendingFor(ctx context.Context, turnID string) (int, error) {
	if a.q == nil || turnID == "" {
		return 0, nil
	}
	jobs, _, err := a.q.ListQueue(ctx, buildq.ListOptions{})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, j := range jobs {
		if j.TurnID == turnID && !j.State.IsTerminal() {
			n++
		}
	}
	return n, nil
}

// ---------- AlertSink bridging pre-init buffering -> live *alerts.Service (WP-182) ----------

// loggingAlertSink buffers early-boot alerts until alerts.Service is initialized and attached,
// then forwards every Raise/Clear strictly to alerts.Service (Dev Plan §1: only internal/alerts
// writes alert rows).
type loggingAlertSink struct {
	log     *slog.Logger
	mu      sync.Mutex
	svc     *alerts.Service
	pending []alerts.RaiseInput
}

func (s *loggingAlertSink) Attach(ctx context.Context, svc *alerts.Service) error {
	if svc == nil {
		return errors.New("guildd: alerts service is nil")
	}
	s.mu.Lock()
	queued := s.pending
	s.pending = nil
	s.svc = svc
	s.mu.Unlock()

	for _, in := range queued {
		if _, err := svc.Raise(ctx, in); err != nil {
			s.log.Warn("flush buffered boot alert failed", "kind", in.Kind, "err", err)
		}
	}
	return nil
}

func (s *loggingAlertSink) raise(source, kind, severity, subject, dedupeKey string, detail map[string]any) {
	in := alerts.RaiseInput{
		Kind:       kind,
		Severity:   severity,
		Source:     source,
		SubjectRef: subject,
		DedupeKey:  dedupeKey,
		Detail:     detail,
	}
	s.mu.Lock()
	svc := s.svc
	if svc == nil {
		s.pending = append(s.pending, in)
		s.mu.Unlock()
		s.log.Info("alert buffered prior to alerts.Service attach", "source", source, "kind", kind, "dedupe_key", dedupeKey)
		return
	}
	s.mu.Unlock()

	if _, err := svc.Raise(context.Background(), in); err != nil {
		s.log.Warn("alerts.Service.Raise failed", "source", source, "kind", kind, "dedupe_key", dedupeKey, "err", err)
	}
}

func (s *loggingAlertSink) clear(source, dedupeKey string) {
	s.mu.Lock()
	svc := s.svc
	s.mu.Unlock()
	if svc == nil {
		return
	}
	if _, _, err := svc.Clear(context.Background(), dedupeKey); err != nil {
		s.log.Warn("alerts.Service.Clear failed", "source", source, "dedupe_key", dedupeKey, "err", err)
	}
}

func (s *loggingAlertSink) Profile() profile.AlertSink         { return profileAlertAdapter{s} }
func (s *loggingAlertSink) Secrets() secrets.AlertSink         { return secretsAlertAdapter{s} }
func (s *loggingAlertSink) Identity() identity.AlertSink       { return identityAlertAdapter{s} }
func (s *loggingAlertSink) Providers() providers.AlertSink     { return providersAlertAdapter{s} }
func (s *loggingAlertSink) Mempressure() mempressure.AlertSink { return memAlertAdapter{s} }
func (s *loggingAlertSink) Disk() disk.AlertSink               { return diskAlertAdapter{s} }
func (s *loggingAlertSink) Watchdog() hubstatus.AlertRaiser    { return watchdogAlertAdapter{s} }

type profileAlertAdapter struct{ s *loggingAlertSink }

func (a profileAlertAdapter) Raise(_ context.Context, al profile.Alert) error {
	a.s.raise("profile", al.Kind, al.Severity, "hub", al.DedupeKey, al.Detail)
	return nil
}

type secretsAlertAdapter struct{ s *loggingAlertSink }

func (a secretsAlertAdapter) Raise(_ context.Context, al secrets.Alert) error {
	a.s.raise("secrets", al.Kind, al.Severity, al.Subject, al.DedupeKey, al.Detail)
	return nil
}

type identityAlertAdapter struct{ s *loggingAlertSink }

func (a identityAlertAdapter) Raise(_ context.Context, al identity.Alert) error {
	a.s.raise("identity", al.Kind, al.Severity, al.Subject, al.DedupeKey, al.Detail)
	return nil
}

type providersAlertAdapter struct{ s *loggingAlertSink }

func (a providersAlertAdapter) Raise(_ context.Context, al providers.Alert) error {
	a.s.raise("providers", al.Kind, al.Severity, al.Subject, al.DedupeKey, al.Detail)
	return nil
}

type memAlertAdapter struct{ s *loggingAlertSink }

func (a memAlertAdapter) Raise(_ context.Context, al mempressure.Alert) error {
	a.s.raise("mempressure", al.Kind, al.Severity, "hub", al.DedupeKey, al.Detail)
	return nil
}

func (a memAlertAdapter) Clear(_ context.Context, dedupeKey string) error {
	a.s.clear("mempressure", dedupeKey)
	return nil
}

type diskAlertAdapter struct{ s *loggingAlertSink }

func (a diskAlertAdapter) Raise(_ context.Context, al disk.Alert) error {
	a.s.raise("disk", al.Kind, al.Severity, "hub", al.DedupeKey, al.Detail)
	return nil
}

func (a diskAlertAdapter) Clear(_ context.Context, dedupeKey string) error {
	a.s.clear("disk", dedupeKey)
	return nil
}

type watchdogAlertAdapter struct{ s *loggingAlertSink }

func (a watchdogAlertAdapter) Raise(_ context.Context, occ hubstatus.AlertOccurrence) error {
	a.s.raise(occ.Source, occ.Kind, occ.Severity, occ.SubjectRef, occ.DedupeKey, occ.Detail)
	return nil
}

// ---------- AuditSink adapters onto *audit.Log ----------

type locksAuditAdapter struct{ log *audit.Log }

func (a locksAuditAdapter) Record(ctx context.Context, ev locks.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type secretsAuditAdapter struct{ log *audit.Log }

func (a secretsAuditAdapter) Record(ctx context.Context, ev secrets.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

type identityAuditAdapter struct{ log *audit.Log }

func (a identityAuditAdapter) Record(ctx context.Context, ev identity.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type streamAuditAdapter struct{ log *audit.Log }

func (a streamAuditAdapter) Record(ctx context.Context, ev stream.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type memAuditAdapter struct{ log *audit.Log }

func (a memAuditAdapter) Record(ctx context.Context, ev mempressure.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type policyAuditAdapter struct{ log *audit.Log }

var _ policy.TxAuditSink = policyAuditAdapter{}

func (a policyAuditAdapter) Record(ctx context.Context, ev policy.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

func (a policyAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev policy.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type twopersonAuditAdapter struct{ log *audit.Log }

var _ twoperson.TxAuditSink = twopersonAuditAdapter{}

func (a twopersonAuditAdapter) Record(ctx context.Context, ev twoperson.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

func (a twopersonAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev twoperson.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

// ---------- Policy PermissionChecker adapter for internal/api ----------

type policyPermissionChecker struct {
	eng *policy.Engine
}

func (c policyPermissionChecker) Allow(ctx context.Context, memberID, permission, scope string) (bool, error) {
	if c.eng == nil {
		return false, nil
	}
	var target policy.Target
	if pid, ok := strings.CutPrefix(scope, "project:"); ok {
		target.ProjectID = pid
	} else if did, ok := strings.CutPrefix(scope, "dept:"); ok {
		target.DepartmentID = did
	}
	dec := c.eng.Evaluate(ctx, policy.Request{
		ActorIDs: []string{memberID},
		Action:   permission,
		Target:   target,
	})
	return dec.Allowed, nil
}

// ---------- Component Prometheus metric adapters ----------

type componentMetrics struct {
	locks  *locksMetricsAdapter
	mem    *memMetricsAdapter
	disk   *diskMetricsAdapter
	tokens *tokensMetricsAdapter
	policy *policyMetricsAdapter
}

func registerComponentMetrics(reg *metrics.Registry) (*componentMetrics, error) {
	locksHeld, err := reg.RegisterGauge("guildhall_locks_held", "Currently held branch/resource locks.")
	if err != nil {
		return nil, err
	}
	lockWait, err := reg.RegisterHistogram("guildhall_lock_wait_seconds", "Time spent waiting to acquire a resource lock.",
		[]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 15, 30, 60})
	if err != nil {
		return nil, err
	}
	lockExpired, err := reg.RegisterCounter("guildhall_lock_expired_total", "Total resource locks expired.")
	if err != nil {
		return nil, err
	}
	lockStale, err := reg.RegisterCounter("guildhall_lock_stale_token_total", "Total stale fencing token rejections.")
	if err != nil {
		return nil, err
	}

	memLevel, err := reg.RegisterGauge("guildhall_memory_guard_level", "Current memory guard level (0=normal, 1=warn, 2=critical).")
	if err != nil {
		return nil, err
	}
	memSwap, err := reg.RegisterGauge("guildhall_memory_swap_used_bytes", "Observed host swap used in bytes.")
	if err != nil {
		return nil, err
	}
	memComp, err := reg.RegisterGauge("guildhall_memory_compressed_bytes", "Observed host compressed memory in bytes.")
	if err != nil {
		return nil, err
	}
	memTrans, err := reg.RegisterCounterVec("guildhall_memory_guard_transitions_total", "Memory guard level transitions by target level.", "level")
	if err != nil {
		return nil, err
	}

	diskUsed, err := reg.RegisterGauge("guildhall_disk_used_ratio", "Data volume used ratio in [0, 1].")
	if err != nil {
		return nil, err
	}

	tokRefresh, err := reg.RegisterCounterVec("guildhall_token_refresh_total", "External OAuth token refresh attempts by kind and result.", "kind", "result")
	if err != nil {
		return nil, err
	}

	polDecisions, err := reg.RegisterCounterVec("guildhall_policy_decisions_total", "Policy engine evaluations by action and decision.", "action", "decision")
	if err != nil {
		return nil, err
	}

	return &componentMetrics{
		locks: &locksMetricsAdapter{
			held:    locksHeld,
			wait:    lockWait,
			expired: lockExpired,
			stale:   lockStale,
		},
		mem: &memMetricsAdapter{
			level:       memLevel,
			swap:        memSwap,
			compressed:  memComp,
			transitions: memTrans,
		},
		disk: &diskMetricsAdapter{
			usedRatio: diskUsed,
		},
		tokens: &tokensMetricsAdapter{
			refreshes: tokRefresh,
		},
		policy: &policyMetricsAdapter{
			decisions: polDecisions,
		},
	}, nil
}

type locksMetricsAdapter struct {
	held    *metrics.Gauge
	wait    *metrics.Histogram
	expired *metrics.Counter
	stale   *metrics.Counter
}

func (m *locksMetricsAdapter) SetLocksHeld(n int)          { m.held.Set(float64(n)) }
func (m *locksMetricsAdapter) ObserveWait(d time.Duration) { m.wait.Observe(d.Seconds()) }
func (m *locksMetricsAdapter) IncExpired()                 { m.expired.Inc() }
func (m *locksMetricsAdapter) IncStaleToken()              { m.stale.Inc() }

type memMetricsAdapter struct {
	level       *metrics.Gauge
	swap        *metrics.Gauge
	compressed  *metrics.Gauge
	transitions *metrics.CounterVec
}

func (m *memMetricsAdapter) ObserveSample(s mempressure.Sample, lvl mempressure.Level) {
	m.level.Set(float64(lvl))
	m.swap.Set(float64(s.SwapUsedBytes))
	m.compressed.Set(float64(s.CompressedBytes))
}

func (m *memMetricsAdapter) IncTransition(to mempressure.Level) {
	m.transitions.With(to.String()).Inc()
}

type diskMetricsAdapter struct {
	usedRatio *metrics.Gauge
}

func (m *diskMetricsAdapter) SetDiskUsedRatio(r float64) { m.usedRatio.Set(r) }

type tokensMetricsAdapter struct {
	refreshes *metrics.CounterVec
}

func (m *tokensMetricsAdapter) IncTokenRefresh(kind, result string) {
	m.refreshes.With(kind, result).Inc()
}

type policyMetricsAdapter struct {
	decisions *metrics.CounterVec
}

func (m *policyMetricsAdapter) IncDecision(action, decision string) {
	m.decisions.With(action, decision).Inc()
}

// ---------- Atomic YAML ConfigWriter for profile.SetHubProfile ----------

// yamlConfigWriter persists dotted keys (currently "hub.profile") atomically into guildd.yaml.
type yamlConfigWriter struct {
	mu   sync.Mutex
	path string
	log  *slog.Logger
}

func (w *yamlConfigWriter) SetValue(_ context.Context, key, value string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if strings.TrimSpace(w.path) == "" {
		if w.log != nil {
			w.log.Warn("config writer has no config file path; updating in-memory profile state only", "key", key, "value", value)
		}
		return nil
	}
	parts := strings.Split(strings.TrimSpace(key), ".")
	if len(parts) == 0 {
		return fmt.Errorf("config writer: empty key")
	}

	var doc yaml.Node
	raw, err := os.ReadFile(w.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("config writer: read %s: %w", w.path, err)
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("config writer: parse %s: %w", w.path, err)
		}
	}
	if doc.Kind == 0 {
		doc = yaml.Node{
			Kind:    yaml.DocumentNode,
			Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}},
		}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("config writer: %s root is not a YAML mapping", w.path)
	}
	setYAMLMappingPath(root, parts, value)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return fmt.Errorf("config writer: encode %s: %w", w.path, err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("config writer: close encoder: %w", err)
	}

	dir := filepath.Dir(w.path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("config writer: mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".guildd.yaml-*.tmp")
	if err != nil {
		return fmt.Errorf("config writer: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config writer: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config writer: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config writer: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config writer: close temp file: %w", err)
	}
	if err := os.Rename(tmpName, w.path); err != nil {
		return fmt.Errorf("config writer: rename %s -> %s: %w", tmpName, w.path, err)
	}
	keep = true
	return nil
}

func setYAMLMappingPath(m *yaml.Node, path []string, value string) {
	cur := m
	for i := 0; i < len(path)-1; i++ {
		seg := path[i]
		var next *yaml.Node
		for j := 0; j+1 < len(cur.Content); j += 2 {
			if cur.Content[j].Value == seg {
				next = cur.Content[j+1]
				break
			}
		}
		if next == nil || next.Kind != yaml.MappingNode {
			next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			cur.Content = append(cur.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: seg},
				next,
			)
		}
		cur = next
	}
	leaf := path[len(path)-1]
	for j := 0; j+1 < len(cur.Content); j += 2 {
		if cur.Content[j].Value == leaf {
			cur.Content[j+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
			return
		}
	}
	cur.Content = append(cur.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: leaf},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}
