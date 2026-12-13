package hubstatus

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
)

// Options configures an Aggregator. Every source port is optional; nil sources degrade gracefully
// to neutral healthy defaults so components can be wired incrementally.
type Options struct {
	Profile      ProfileSource
	Memory       MemorySource
	Disk         DiskSource
	Queue        QueueSource
	Window       WindowSource
	UPS          UPSSource
	KillSwitch   KillSwitchSource
	Recovering   RecoveringSource
	Alerts       AlertsSource
	OnDuty       OnDutySource
	Runtime      RuntimeSource
	MemberImpact MemberImpactSource

	Broadcaster          Broadcaster
	Publisher            Publisher
	MinBroadcastInterval time.Duration // default DefaultMinBroadcastInterval (2 s)
	Now                  func() time.Time
	Logger               *slog.Logger
}

// DetailsSnapshot extends the wire HubStatus with rich operational metrics for P18, /local-admin,
// and diagnostics (none of which contain secret values or private thread text).
type DetailsSnapshot struct {
	Status     *v1.HubStatus
	Strip      *v1.StatusStrip
	Profile    ProfileSnapshot
	Memory     MemorySnapshot
	Disk       DiskSnapshot
	Queue      QueueSnapshot
	Window     WindowSnapshot
	UPS        UPSSnapshot
	KillSwitch KillSwitchSnapshot
	Recovering bool
	Alerts     AlertCountsSnapshot
	OnDuty     OnDutySnapshot
	Runtime    RuntimeSnapshot
}

// Aggregator collects live signals from hub subsystem ports into canonical v1.HubStatus messages,
// computes per-member affects_me and role-based redaction, and rate-limits change-driven broadcasts
// to at most once per MinBroadcastInterval (2 s per Dev Plan §2.4).
type Aggregator struct {
	opts        Options
	minInterval time.Duration
	now         func() time.Time
	log         *slog.Logger

	mu             sync.Mutex
	lastBroadcast  time.Time
	lastSentBytes  []byte
	pending        bool
	pendingStatus  *v1.HubStatus
	notifyCh       chan struct{}
	broadcastCount int64
}

// New creates a HubStatus Aggregator.
func New(opts Options) *Aggregator {
	minInterval := opts.MinBroadcastInterval
	if minInterval <= 0 {
		minInterval = DefaultMinBroadcastInterval
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Aggregator{
		opts:        opts,
		minInterval: minInterval,
		now:         nowFn,
		log:         log,
		notifyCh:    make(chan struct{}, 1),
	}
}

// Details collects every configured port into a single consistent DetailsSnapshot and canonical
// admin-view v1.HubStatus.
func (a *Aggregator) Details(ctx context.Context) DetailsSnapshot {
	now := a.now().UTC()
	nowMs := now.UnixMilli()

	var (
		prof ProfileSnapshot
		mem  MemorySnapshot
		dsk  DiskSnapshot
		q    QueueSnapshot
		win  WindowSnapshot
		ups  UPSSnapshot
		ks   KillSwitchSnapshot
		rec  bool
		al   AlertCountsSnapshot
		od   OnDutySnapshot
		rt   RuntimeSnapshot
	)

	if a.opts.Profile != nil {
		prof = a.opts.Profile.ProfileSnapshot(ctx)
	}
	if a.opts.Memory != nil {
		mem = a.opts.Memory.MemorySnapshot(ctx)
	}
	if a.opts.Disk != nil {
		dsk = a.opts.Disk.DiskSnapshot(ctx)
	}
	if dsk.Class == "" {
		dsk.Class = prof.DiskClass
	}
	if a.opts.Queue != nil {
		q = a.opts.Queue.QueueSnapshot(ctx)
	}
	if a.opts.Window != nil {
		win = a.opts.Window.WindowSnapshot(ctx)
	}
	if win.HeavyJobsWaiting == 0 && q.HeavyJobsWaiting > 0 {
		win.HeavyJobsWaiting = q.HeavyJobsWaiting
	}
	if a.opts.UPS != nil {
		ups = a.opts.UPS.UPSSnapshot(ctx)
	}
	if a.opts.KillSwitch != nil {
		ks = a.opts.KillSwitch.KillSwitchSnapshot(ctx)
	}
	if a.opts.Recovering != nil {
		rec = a.opts.Recovering.Recovering()
	}
	if a.opts.Alerts != nil {
		al = a.opts.Alerts.AlertCounts(ctx)
	}
	if a.opts.OnDuty != nil {
		od = a.opts.OnDuty.OnDutySnapshot(ctx)
	} else {
		od.RosterState = RosterStateNone
	}
	if od.RosterState == "" {
		switch {
		case !od.RosterConfigured:
			od.RosterState = RosterStateNone
		case od.Primary == nil:
			od.RosterState = RosterStateGap
		default:
			od.RosterState = RosterStateOK
		}
	}
	if a.opts.Runtime != nil {
		rt = a.opts.Runtime.RuntimeSnapshot(ctx)
	}

	status := buildHubStatusProto(nowMs, prof, mem, dsk, q, win, ups, ks, rec, al, od)
	strip := buildStatusStrip(prof, status)

	return DetailsSnapshot{
		Status:     status,
		Strip:      strip,
		Profile:    prof,
		Memory:     mem,
		Disk:       dsk,
		Queue:      q,
		Window:     win,
		UPS:        ups,
		KillSwitch: ks,
		Recovering: rec,
		Alerts:     al,
		OnDuty:     od,
		Runtime:    rt,
	}
}

// Snapshot returns the canonical admin-view v1.HubStatus aggregated from all configured ports.
func (a *Aggregator) Snapshot(ctx context.Context) *v1.HubStatus {
	return a.Details(ctx).Status
}

// SnapshotForMember returns a v1.HubStatus tailored to memberID with per-member affects_me and
// role-appropriate field redaction (Dev Plan §2.4).
func (a *Aggregator) SnapshotForMember(ctx context.Context, memberID string, isAdmin bool) *v1.HubStatus {
	base := a.Snapshot(ctx)
	affectsMe := a.AffectsMe(ctx, memberID, base)
	return RedactForMember(base, isAdmin, affectsMe)
}

// AffectsMe implements stream.AffectsMeProvider: computes the priority-ordered subset of
// status.Degraded kinds that directly touch memberID right now (Dev Plan §2.4).
func (a *Aggregator) AffectsMe(ctx context.Context, memberID string, status *v1.HubStatus) []v1.DegradedKind {
	if memberID == "" || status == nil || len(status.GetDegraded()) == 0 || a.opts.MemberImpact == nil {
		return nil
	}
	active := make(map[v1.DegradedKind]bool, len(status.GetDegraded()))
	for _, r := range status.GetDegraded() {
		active[r.GetKind()] = true
	}
	impact, err := a.opts.MemberImpact.MemberImpact(ctx, memberID)
	if err != nil {
		a.log.Warn("hubstatus: member impact lookup failed", "member_id", memberID, "err", err)
		return nil
	}
	var out []v1.DegradedKind
	if active[v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE] && impact.HasMemoryWaitingTurn {
		out = append(out, v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE)
	}
	if active[v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED] && impact.HasQueuedBuildJob {
		out = append(out, v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED)
	}
	if active[v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE] && (impact.HasWaitingCodingTurn || impact.HasQueuedHeavyJob) {
		out = append(out, v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE)
	}
	sortDegradedKinds(out)
	return out
}

// GetHubStatusResponse builds the full AdminService.GetHubStatus response for P18.
func (a *Aggregator) GetHubStatusResponse(ctx context.Context) *v1.GetHubStatusResponse {
	det := a.Details(ctx)
	rt := det.Runtime
	if rt.HermesCap == 0 && det.Profile.Caps.Name() != "" {
		rt.HermesCap = int32(det.Profile.Caps.HermesProcesses()) //nolint:gosec // small cap
	}
	if rt.ExecutorsCap == 0 && det.Profile.Caps.Name() != "" {
		rt.ExecutorsCap = int32(det.Profile.Caps.ExecutorProcessesTotal()) //nolint:gosec // small cap
	}
	if rt.TurnsCap == 0 && det.Profile.Caps.Name() != "" {
		rt.TurnsCap = int32(det.Profile.Caps.AgentTurnsTotal()) //nolint:gosec // small cap
	}
	drainingTurns := rt.DrainingTurns
	if drainingTurns == 0 && det.Window.DrainingTurns > 0 {
		drainingTurns = det.Window.DrainingTurns
	}
	var uptimeS int64
	if !rt.StartedAt.IsZero() {
		uptimeS = int64(a.now().Sub(rt.StartedAt).Seconds())
		if uptimeS < 0 {
			uptimeS = 0
		}
	}
	return &v1.GetHubStatusResponse{
		Status:        det.Status,
		Strip:         det.Strip,
		HermesLive:    rt.HermesLive,
		HermesCap:     rt.HermesCap,
		ExecutorsLive: rt.ExecutorsLive,
		ExecutorsCap:  rt.ExecutorsCap,
		TurnsRunning:  rt.TurnsRunning,
		TurnsCap:      rt.TurnsCap,
		DrainingTurns: drainingTurns,
		BootId:        rt.BootID,
		GuilddVersion: rt.GuilddVersion,
		UptimeS:       uptimeS,
	}
}

// OnDutyNow builds the AdminService.GetOnDutyNow payload, redacting backup and member IDs for non-admins.
func (a *Aggregator) OnDutyNow(ctx context.Context, isAdmin bool) *v1.OnDutyNow {
	var od OnDutySnapshot
	if a.opts.OnDuty != nil {
		od = a.opts.OnDuty.OnDutySnapshot(ctx)
	}
	full := onDutyToProto(od)
	if isAdmin {
		return full
	}
	if full.GetPrimary() != nil && full.GetPrimary().GetName() != "" {
		return &v1.OnDutyNow{
			Primary: &v1.OnDutyPerson{
				Name: full.GetPrimary().GetName(),
			},
			RosterConfigured: full.GetRosterConfigured(),
		}
	}
	return &v1.OnDutyNow{
		RosterConfigured: full.GetRosterConfigured(),
	}
}

// NotifyChange recomputes HubStatus and broadcasts it to Broadcaster if its semantic content changed
// (or if this is the first broadcast), enforcing the MinBroadcastInterval (2 s) rate limit.
// When called inside the rate-limit window, the latest status is buffered for FlushPending / Run.
// It returns true if a broadcast was emitted immediately.
func (a *Aggregator) NotifyChange(ctx context.Context) bool {
	st := a.Snapshot(ctx)
	return a.emitOrThrottle(st, false)
}

// ForceBroadcast immediately recomputes and broadcasts HubStatus when allowed by MinBroadcastInterval,
// or buffers it for trailing flush if inside the rate-limit window, even if unchanged.
func (a *Aggregator) ForceBroadcast(ctx context.Context) bool {
	st := a.Snapshot(ctx)
	return a.emitOrThrottle(st, true)
}

// FlushPending emits any throttled pending HubStatus once MinBroadcastInterval has elapsed since
// the previous broadcast. Returns true if a pending update was flushed.
func (a *Aggregator) FlushPending(_ context.Context) bool {
	a.mu.Lock()
	if !a.pending || a.pendingStatus == nil {
		a.mu.Unlock()
		return false
	}
	now := a.now()
	if !a.lastBroadcast.IsZero() && now.Sub(a.lastBroadcast) < a.minInterval {
		a.mu.Unlock()
		return false
	}
	st := a.pendingStatus
	a.pending = false
	a.pendingStatus = nil
	a.lastBroadcast = now
	a.lastSentBytes = statusFingerprint(st)
	a.broadcastCount++
	b := a.opts.Broadcaster
	a.mu.Unlock()

	if b != nil {
		b.UpdateHubStatus(st)
	}
	return true
}

// BroadcastCount returns the number of broadcasts emitted through Broadcaster (useful in metrics/tests).
func (a *Aggregator) BroadcastCount() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.broadcastCount
}

// Run drives trailing flushes for rate-limited NotifyChange calls until ctx is cancelled.
func (a *Aggregator) Run(ctx context.Context) {
	var (
		timer *time.Timer
		ch    <-chan time.Time
	)
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
			ch = nil
		}
	}
	defer stopTimer()

	for {
		select {
		case <-ctx.Done():
			return
		case <-a.notifyCh:
			a.mu.Lock()
			pending := a.pending
			wait := a.minInterval - a.now().Sub(a.lastBroadcast)
			a.mu.Unlock()
			if !pending {
				continue
			}
			if wait <= 0 {
				stopTimer()
				a.FlushPending(ctx)
				continue
			}
			if timer == nil {
				timer = time.NewTimer(wait)
				ch = timer.C
			}
		case <-ch:
			timer = nil
			ch = nil
			a.FlushPending(ctx)
		}
	}
}

// PublishHubEvent publishes an event on topic "hub" through the configured Publisher port.
func (a *Aggregator) PublishHubEvent(ctx context.Context, eventType string, payload any) error {
	if a.opts.Publisher == nil {
		return nil
	}
	return a.opts.Publisher.Publish(ctx, "hub", eventType, payload)
}

func (a *Aggregator) emitOrThrottle(st *v1.HubStatus, force bool) bool {
	fp := statusFingerprint(st)

	a.mu.Lock()
	if !force && len(a.lastSentBytes) > 0 && slices.Equal(a.lastSentBytes, fp) {
		a.mu.Unlock()
		return false
	}
	now := a.now()
	if !a.lastBroadcast.IsZero() && now.Sub(a.lastBroadcast) < a.minInterval {
		a.pending = true
		a.pendingStatus = proto.Clone(st).(*v1.HubStatus)
		a.mu.Unlock()
		select {
		case a.notifyCh <- struct{}{}:
		default:
		}
		return false
	}
	a.pending = false
	a.pendingStatus = nil
	a.lastBroadcast = now
	a.lastSentBytes = fp
	a.broadcastCount++
	b := a.opts.Broadcaster
	a.mu.Unlock()

	if b != nil {
		b.UpdateHubStatus(st)
	}
	return true
}

// statusFingerprint deterministically serializes HubStatus ignoring SentAt so unchanged snapshots
// do not trigger redundant broadcasts.
func statusFingerprint(st *v1.HubStatus) []byte {
	if st == nil {
		return nil
	}
	cp := proto.Clone(st).(*v1.HubStatus)
	cp.SentAt = 0
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(cp)
	return b
}

// RedactForMember returns a cloned v1.HubStatus filtered according to Dev Plan §2.4:
//   - Admins receive all fields plus sorted affects_me.
//   - Non-admins receive redacted memory (pressure only), disk (level only), profile (name + display only),
//     UPS (on_battery + state only), nil alerts, and primary on-duty name only.
func RedactForMember(base *v1.HubStatus, isAdmin bool, affectsMe []v1.DegradedKind) *v1.HubStatus {
	var out *v1.HubStatus
	if base == nil {
		out = &v1.HubStatus{}
	} else {
		out = proto.Clone(base).(*v1.HubStatus)
	}
	normalizeDegradedInPlace(out)

	if len(affectsMe) > 0 {
		active := make(map[v1.DegradedKind]bool, len(out.Degraded))
		for _, r := range out.Degraded {
			active[r.GetKind()] = true
		}
		seen := make(map[v1.DegradedKind]bool, len(affectsMe))
		filtered := make([]v1.DegradedKind, 0, len(affectsMe))
		for _, k := range affectsMe {
			if k == v1.DegradedKind_DEGRADED_KIND_UNSPECIFIED ||
				k == v1.DegradedKind_DEGRADED_KIND_HUB_UNREACHABLE ||
				seen[k] || !active[k] {
				continue
			}
			seen[k] = true
			filtered = append(filtered, k)
		}
		sortDegradedKinds(filtered)
		out.AffectsMe = filtered
	} else {
		out.AffectsMe = nil
	}

	if isAdmin {
		return out
	}

	if out.Memory != nil {
		out.Memory = &v1.MemoryStatus{
			Pressure: out.Memory.GetPressure(),
		}
	}
	if out.Disk != nil {
		out.Disk = &v1.DiskStatus{
			Level: out.Disk.GetLevel(),
		}
	}
	if out.Profile != nil {
		out.Profile = &v1.HubProfile{
			Name:        out.Profile.GetName(),
			DisplayName: out.Profile.GetDisplayName(),
			DisplayKey:  out.Profile.GetDisplayKey(),
		}
	}
	if out.Ups != nil {
		out.Ups = &v1.UpsStatus{
			OnBattery: out.Ups.GetOnBattery(),
			State:     out.Ups.GetState(),
		}
	}
	out.Alerts = nil
	if out.OnDuty != nil {
		if out.OnDuty.GetPrimary() != nil && out.OnDuty.GetPrimary().GetName() != "" {
			out.OnDuty = &v1.OnDutyNow{
				Primary: &v1.OnDutyPerson{
					Name: out.OnDuty.GetPrimary().GetName(),
				},
			}
		} else {
			out.OnDuty = nil
		}
	}
	return out
}

func buildHubStatusProto(
	nowMs int64,
	prof ProfileSnapshot,
	mem MemorySnapshot,
	dsk DiskSnapshot,
	q QueueSnapshot,
	win WindowSnapshot,
	ups UPSSnapshot,
	ks KillSwitchSnapshot,
	rec bool,
	al AlertCountsSnapshot,
	od OnDutySnapshot,
) *v1.HubStatus {
	st := &v1.HubStatus{
		SentAt:     nowMs,
		Recovering: rec,
		Memory:     memoryToProto(mem),
		Disk:       diskToProto(dsk),
		Queue:      queueToProto(q),
		Window:     windowToProto(win),
		Ups:        upsToProto(ups),
		KillSwitch: &v1.KillSwitchStatus{
			On:                 ks.On,
			Scope:              ks.Scope,
			IncludeBuildIntake: ks.IncludeBuildIntake,
		},
		Alerts: &v1.AlertCounts{
			Open:           al.Open,
			Critical:       al.Critical,
			Warning:        al.Warning,
			Info:           al.Info,
			Unacknowledged: al.Unacknowledged,
		},
		OnDuty: onDutyToProto(od),
	}
	if prof.Name != "" || prof.DisplayName != "" || prof.DisplayKey != "" {
		st.Profile = profileToProto(prof)
	}

	var degraded []*v1.DegradedReason

	// 1. On battery (highest hub-side priority, Master Plan 21.12).
	if ups.OnBattery || ups.State == v1.UpsState_UPS_STATE_ON_BATTERY ||
		ups.State == v1.UpsState_UPS_STATE_DRAINING || ups.State == v1.UpsState_UPS_STATE_FLUSHING {
		since := ups.Since
		if since <= 0 {
			since = nowMs
		}
		params := map[string]string{
			"what_to_do": WhatToDoOnBattery,
			"state":      upsStateString(ups.State),
		}
		r := &v1.DegradedReason{
			Kind:   v1.DegradedKind_DEGRADED_KIND_ON_BATTERY,
			Since:  since,
			Params: params,
		}
		if ups.Percent > 0 {
			params["pct"] = strconv.Itoa(int(ups.Percent))
		}
		if ups.MinutesLeft > 0 {
			params["minutes"] = strconv.Itoa(int(ups.MinutesLeft))
			durS := int64(ups.MinutesLeft) * 60
			r.ExpectedDurationS = proto.Int64(durS)
			r.ExpectedUntil = proto.Int64(nowMs + durS*1000)
		}
		degraded = append(degraded, r)
	}

	// 2. Memory pressure (warn or critical).
	if mem.Level >= mempressure.LevelWarn {
		since := mem.ChangedAt.UTC().UnixMilli()
		if mem.ChangedAt.IsZero() || since <= 0 {
			since = nowMs
		}
		params := map[string]string{
			"what_to_do": WhatToDoMemoryPressure,
			"level":      mem.Level.String(),
		}
		if len(mem.Reasons) > 0 {
			params["reasons"] = strings.Join(mem.Reasons, ",")
		}
		r := &v1.DegradedReason{
			Kind:   v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE,
			Since:  since,
			Params: params,
		}
		// hubstatus.proto L57: median of the last 20 critical episodes; absent below 3 samples.
		if mem.CriticalEpisodeSamples >= 3 && mem.CriticalMedianSec > 0 {
			r.ExpectedDurationS = proto.Int64(mem.CriticalMedianSec)
		}
		degraded = append(degraded, r)
	}

	// 3. Disk low (>= 85% threshold = disk.LevelHoldBuilds / level >= 3, Master Plan 21.12).
	if dsk.Level >= disk.LevelHoldBuilds {
		since := dsk.ChangedAt.UTC().UnixMilli()
		if dsk.ChangedAt.IsZero() || since <= 0 {
			since = nowMs
		}
		degraded = append(degraded, &v1.DegradedReason{
			Kind:  v1.DegradedKind_DEGRADED_KIND_DISK_LOW,
			Since: since,
			Params: map[string]string{
				"what_to_do": WhatToDoDiskLow,
				"pct":        strconv.Itoa(dsk.UsedPercent),
				"level":      strconv.Itoa(int(dsk.Level)),
			},
		})
	}

	// 4. Queue paused.
	if q.Paused {
		since := q.PausedAt
		if since <= 0 {
			since = nowMs
		}
		params := map[string]string{
			"what_to_do": WhatToDoQueuePaused,
		}
		if q.PausedBy != "" {
			params["name"] = q.PausedBy
		}
		if q.PausedAt > 0 {
			params["time"] = time.UnixMilli(q.PausedAt).UTC().Format("15:04")
		}
		degraded = append(degraded, &v1.DegradedReason{
			Kind:   v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED,
			Since:  since,
			Params: params,
		})
	}

	// 5. Exclusive heavy-job window entering or active (never hardcodes start/end times, R13/R37).
	if win.Active || win.State == v1.WindowState_WINDOW_STATE_DRAINING || win.State == v1.WindowState_WINDOW_STATE_ACTIVE {
		since := win.Since
		if since <= 0 && win.ManualAt > 0 {
			since = win.ManualAt
		}
		if since <= 0 {
			since = nowMs
		}
		params := map[string]string{
			"what_to_do": WhatToDoWindowActive,
		}
		if win.Start != "" {
			params["start"] = win.Start
		}
		if win.End != "" {
			params["end"] = win.End
		}
		if win.Manual && win.ManualBy != "" {
			params["name"] = win.ManualBy
		}
		if win.Manual && win.ManualAt > 0 {
			params["time"] = time.UnixMilli(win.ManualAt).UTC().Format("15:04")
		}
		r := &v1.DegradedReason{
			Kind:   v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE,
			Since:  since,
			Params: params,
		}
		if win.NextEndAt > 0 {
			r.ExpectedUntil = proto.Int64(win.NextEndAt)
			if remS := (win.NextEndAt - nowMs) / 1000; remS > 0 {
				r.ExpectedDurationS = proto.Int64(remS)
			}
		}
		degraded = append(degraded, r)
	}

	st.Degraded = degraded
	normalizeDegradedInPlace(st)
	return st
}

func buildStatusStrip(prof ProfileSnapshot, status *v1.HubStatus) *v1.StatusStrip {
	chipKey := prof.DisplayKey
	if chipKey == "" && prof.Caps.Name() != "" {
		chipKey = prof.Caps.DisplayKey()
	}
	upsState := v1.UpsState_UPS_STATE_NONE
	if status.GetUps().GetState() != v1.UpsState_UPS_STATE_UNSPECIFIED {
		upsState = status.GetUps().GetState()
	}
	var onDuty *v1.OnDutyNow
	if status.GetOnDuty() != nil {
		onDuty = proto.Clone(status.GetOnDuty()).(*v1.OnDutyNow)
	}
	return &v1.StatusStrip{
		ProfileChipKey:  chipKey,
		MemoryPressure:  status.GetMemory().GetPressure(),
		DiskUsedPercent: status.GetDisk().GetUsedPercent(),
		UpsState:        upsState,
		ActiveAlerts:    status.GetAlerts().GetOpen(),
		OnDuty:          onDuty,
	}
}

func profileToProto(p ProfileSnapshot) *v1.HubProfile {
	displayName := p.DisplayName
	displayKey := p.DisplayKey
	if displayName == "" && p.Caps.Name() != "" {
		displayName = p.Caps.DisplayName()
	}
	if displayKey == "" && p.Caps.Name() != "" {
		displayKey = p.Caps.DisplayKey()
	}
	return &v1.HubProfile{
		Name:          profileNameToProto(p.Name),
		MemoryBytes:   int64(p.MemoryBytes), //nolint:gosec // physical RAM fits int64
		DiskClass:     string(p.DiskClass),
		Forced:        p.Forced,
		RestartNeeded: p.RestartNeeded,
		DisplayName:   displayName,
		DisplayKey:    displayKey,
		Detected:      profileNameToProto(p.AutoName),
	}
}

func profileNameToProto(n limits.Name) v1.ProfileName {
	switch n {
	case limits.Lean:
		return v1.ProfileName_PROFILE_NAME_LEAN
	case limits.Standard:
		return v1.ProfileName_PROFILE_NAME_STANDARD
	case limits.Plus:
		return v1.ProfileName_PROFILE_NAME_PLUS
	default:
		return v1.ProfileName_PROFILE_NAME_UNSPECIFIED
	}
}

func memoryToProto(m MemorySnapshot) *v1.MemoryStatus {
	p := v1.MemoryPressure_MEMORY_PRESSURE_NORMAL
	switch m.Level {
	case mempressure.LevelWarn:
		p = v1.MemoryPressure_MEMORY_PRESSURE_WARN
	case mempressure.LevelCritical:
		p = v1.MemoryPressure_MEMORY_PRESSURE_CRITICAL
	}
	return &v1.MemoryStatus{
		Pressure:             p,
		UsedBytes:            int64(m.UsedBytes),            //nolint:gosec // fits int64
		TotalBytes:           int64(m.TotalBytes),           //nolint:gosec // fits int64
		SwapBytes:            int64(m.SwapUsedBytes),        //nolint:gosec // fits int64
		CompressedBytes:      int64(m.CompressedBytes),      //nolint:gosec // fits int64
		SwapWritesTodayBytes: int64(m.SwapWritesTodayBytes), //nolint:gosec // fits int64
	}
}

func diskToProto(d DiskSnapshot) *v1.DiskStatus {
	return &v1.DiskStatus{
		UsedPercent: int32(d.UsedPercent), //nolint:gosec // 0..100
		Level:       int32(d.Level),       //nolint:gosec // 0..5
		FreeBytes:   int64(d.FreeBytes),   //nolint:gosec // fits int64
	}
}

func queueToProto(q QueueSnapshot) *v1.HubQueueStatus {
	out := &v1.HubQueueStatus{
		Paused:       q.Paused,
		PausedBy:     q.PausedBy,
		Length:       q.QueuedCount,
		RunningJobId: q.RunningJobID,
		RunningRoute: q.RunningRoute,
	}
	if q.PausedAt > 0 {
		out.PausedAt = proto.Int64(q.PausedAt)
	}
	return out
}

func windowToProto(w WindowSnapshot) *v1.WindowStatus {
	out := &v1.WindowStatus{
		Enabled:          w.Enabled,
		Effective:        w.Effective,
		Active:           w.Active,
		Manual:           w.Manual,
		ManualBy:         w.ManualBy,
		Start:            w.Start,
		End:              w.End,
		Days:             append([]string(nil), w.Days...),
		State:            w.State,
		HeavyJobsWaiting: w.HeavyJobsWaiting,
		ConfigVersion:    w.ConfigVersion,
	}
	if w.ManualAt > 0 {
		out.ManualAt = proto.Int64(w.ManualAt)
	}
	if w.NextStartAt > 0 {
		out.NextStartAt = proto.Int64(w.NextStartAt)
	}
	if w.NextEndAt > 0 {
		out.NextEndAt = proto.Int64(w.NextEndAt)
	}
	return out
}

func upsToProto(u UPSSnapshot) *v1.UpsStatus {
	state := u.State
	if state == v1.UpsState_UPS_STATE_UNSPECIFIED {
		switch {
		case !u.Present:
			state = v1.UpsState_UPS_STATE_NONE
		case u.OnBattery:
			state = v1.UpsState_UPS_STATE_ON_BATTERY
		default:
			state = v1.UpsState_UPS_STATE_NORMAL
		}
	}
	return &v1.UpsStatus{
		Present:     u.Present,
		OnBattery:   u.OnBattery,
		Percent:     u.Percent,
		MinutesLeft: u.MinutesLeft,
		State:       state,
	}
}

func onDutyToProto(od OnDutySnapshot) *v1.OnDutyNow {
	out := &v1.OnDutyNow{
		RosterConfigured: od.RosterConfigured,
	}
	if od.Primary != nil && (od.Primary.MemberID != "" || od.Primary.Name != "") {
		out.Primary = &v1.OnDutyPerson{
			MemberId: od.Primary.MemberID,
			Name:     od.Primary.Name,
			Until:    od.Primary.Until,
		}
	}
	if od.Backup != nil && (od.Backup.MemberID != "" || od.Backup.Name != "") {
		out.Backup = &v1.OnDutyPerson{
			MemberId: od.Backup.MemberID,
			Name:     od.Backup.Name,
			Until:    od.Backup.Until,
		}
	}
	return out
}

// UPSStateString returns the canonical lower_snake UPS state string used in /healthz and degraded params.
func UPSStateString(s v1.UpsState) string {
	return upsStateString(s)
}

func upsStateString(s v1.UpsState) string {
	switch s {
	case v1.UpsState_UPS_STATE_NORMAL:
		return "normal"
	case v1.UpsState_UPS_STATE_ON_BATTERY:
		return "on_battery"
	case v1.UpsState_UPS_STATE_DRAINING:
		return "draining"
	case v1.UpsState_UPS_STATE_FLUSHING:
		return "flushing"
	default:
		return "not_configured"
	}
}

func degradedPriority(k v1.DegradedKind) int {
	switch k {
	case v1.DegradedKind_DEGRADED_KIND_ON_BATTERY:
		return 1
	case v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE:
		return 2
	case v1.DegradedKind_DEGRADED_KIND_DISK_LOW:
		return 3
	case v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED:
		return 4
	case v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE:
		return 5
	default:
		return 99
	}
}

func sortDegradedKinds(kinds []v1.DegradedKind) {
	slices.SortFunc(kinds, func(a, b v1.DegradedKind) int {
		pa, pb := degradedPriority(a), degradedPriority(b)
		if pa != pb {
			return pa - pb
		}
		return int(a - b)
	})
}

func normalizeDegradedInPlace(st *v1.HubStatus) {
	if st == nil || len(st.Degraded) == 0 {
		return
	}
	byKind := make(map[v1.DegradedKind]*v1.DegradedReason, len(st.Degraded))
	for _, r := range st.Degraded {
		if r == nil {
			continue
		}
		k := r.GetKind()
		if k == v1.DegradedKind_DEGRADED_KIND_UNSPECIFIED || k == v1.DegradedKind_DEGRADED_KIND_HUB_UNREACHABLE {
			continue
		}
		prev, exists := byKind[k]
		if !exists || (r.GetSince() > 0 && (prev.GetSince() == 0 || r.GetSince() < prev.GetSince())) {
			byKind[k] = r
		}
	}
	degraded := make([]*v1.DegradedReason, 0, len(byKind))
	for _, r := range byKind {
		degraded = append(degraded, r)
	}
	slices.SortFunc(degraded, func(a, b *v1.DegradedReason) int {
		pa, pb := degradedPriority(a.GetKind()), degradedPriority(b.GetKind())
		if pa != pb {
			return pa - pb
		}
		return int(a.GetKind() - b.GetKind())
	})
	st.Degraded = degraded
}
