package wall

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// OnStoreCommit implements store.CommitListener without blocking the store writer goroutine.
// Commits on shared-work topics (`thread:*`, `project:*`, `buildq`, `hub`) mark the wall
// aggregator dirty so the throttled publisher emits a coalesced `wall.updated` at <= 4 updates/s.
func (s *Service) OnStoreCommit(events []store.CommittedEvent) {
	if len(events) == 0 {
		return
	}
	relevant := false
	for _, ev := range events {
		if isWallSourceTopic(ev.Topic) {
			relevant = true
			break
		}
	}
	if !relevant {
		return
	}
	s.sourceRev.Add(1)
	s.NotifyUpdate()
}

func isWallSourceTopic(topic string) bool {
	if topic == "" || topic == TopicWall ||
		strings.HasPrefix(topic, metaTopicPrefix) ||
		strings.HasPrefix(topic, pairTopicPrefix) ||
		strings.HasPrefix(topic, "wall:") {
		return false
	}
	return topic == "buildq" ||
		topic == "hub" ||
		strings.HasPrefix(topic, "thread:") ||
		strings.HasPrefix(topic, "project:")
}

// NotifyUpdate schedules a coalesced `wall.updated` publication respecting the <= 4 updates/second cap.
func (s *Service) NotifyUpdate() {
	s.pubMu.Lock()
	if s.pubClosed {
		s.pubMu.Unlock()
		return
	}
	s.pubDirty = true
	s.pubMu.Unlock()

	select {
	case s.pubNotifyCh <- struct{}{}:
	default:
	}
}

// PublishImmediate publishes a fresh `wall.updated` snapshot immediately (used on UpdateWallDevice
// mode/scope changes so live walls reflect the new mode in < 2 s) and records the timestamp in the
// rate-limiter window so subsequent burst events still respect <= 4 updates/s.
func (s *Service) PublishImmediate(ctx context.Context) error {
	nowWall := time.Now()
	s.pubMu.Lock()
	s.pubDirty = false
	s.pubRecent = pruneRecentTimestamps(s.pubRecent, nowWall, time.Second)
	s.pubRecent = append(s.pubRecent, nowWall)
	s.pubMu.Unlock()

	return s.publishWallUpdate(ctx)
}

// PublishCount returns the total number of `wall.updated` events emitted by this Service.
func (s *Service) PublishCount() int64 {
	return s.pubCount.Load()
}

func (s *Service) pushDeviceConfigChange(ctx context.Context, wallID string) {
	if s.streamHub == nil {
		return
	}
	// 1. Immediately clear any queued old-mode frames on this wall connection and emit
	//    Resync(wall, permission_changed) per Master Plan C2 and conformance scenario 13.
	if err := s.streamHub.ResyncWall(ctx, wallID); err != nil {
		s.logger.Warn("wall: ResyncWall failed", "wall_id", wallID, "err", err)
	}
	// 2. Immediately push a fresh `wall.updated` event (shaped to the new mode by StreamEventShaper)
	//    so live subscribers receive the updated mode in < 2 s.
	if err := s.PublishImmediate(ctx); err != nil {
		s.logger.Warn("wall: immediate mode-change publish failed", "wall_id", wallID, "err", err)
	}
}

func (s *Service) runPublisherLoop() {
	var (
		timer   *time.Timer
		timerCh <-chan time.Time
	)
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerCh = nil
		}
	}
	defer stopTimer()

	tryPublishOrArm := func() {
		s.pubMu.Lock()
		if s.pubClosed || !s.pubDirty {
			s.pubMu.Unlock()
			return
		}
		nowWall := time.Now()
		s.pubRecent = pruneRecentTimestamps(s.pubRecent, nowWall, time.Second)
		wait := s.nextPublishWaitLocked(nowWall)
		if wait <= 0 {
			s.pubDirty = false
			s.pubRecent = append(s.pubRecent, nowWall)
			s.pubMu.Unlock()
			stopTimer()
			if err := s.publishWallUpdate(s.pubCtx); err != nil && !errors.Is(err, context.Canceled) {
				s.logger.Warn("wall: throttled publish failed", "err", err)
			}
			return
		}
		s.pubMu.Unlock()

		if timer == nil {
			timer = time.NewTimer(wait)
			timerCh = timer.C
		}
	}

	for {
		select {
		case <-s.pubCtx.Done():
			return
		case <-s.pubNotifyCh:
			tryPublishOrArm()
		case <-timerCh:
			timer = nil
			timerCh = nil
			tryPublishOrArm()
		}
	}
}

func (s *Service) nextPublishWaitLocked(nowWall time.Time) time.Duration {
	const window = time.Second
	const jitterMargin = 5 * time.Millisecond

	var wait time.Duration
	if len(s.pubRecent) >= s.cfg.MaxUpdatesPerSec {
		// Rolling 1-second cap: guarantee strictly <= MaxUpdatesPerSec in any 1s window.
		oldest := s.pubRecent[0]
		rem := window - nowWall.Sub(oldest) + jitterMargin
		if rem > wait {
			wait = rem
		}
	}
	if len(s.pubRecent) > 0 {
		last := s.pubRecent[len(s.pubRecent)-1]
		sinceLast := nowWall.Sub(last)
		if sinceLast < s.cfg.PublishInterval {
			rem := s.cfg.PublishInterval - sinceLast
			if rem > wait {
				wait = rem
			}
		}
	}
	return wait
}

func pruneRecentTimestamps(ts []time.Time, now time.Time, window time.Duration) []time.Time {
	cut := 0
	for cut < len(ts) && now.Sub(ts[cut]) >= window {
		cut++
	}
	if cut == 0 {
		return ts
	}
	n := copy(ts, ts[cut:])
	return ts[:n]
}

func (s *Service) publishWallUpdate(ctx context.Context) error {
	if s.streamHub == nil {
		return nil
	}
	snap, err := s.buildBaseFullSnapshot(ctx)
	if err != nil {
		return err
	}
	ev := &v1.Event{
		Topic: TopicWall,
		At:    s.now().UTC().UnixMilli(),
		Type:  EventWallUpdated,
		Payload: &v1.Event_WallUpdated{
			WallUpdated: snap,
		},
	}
	if _, err := s.streamHub.PublishEvent(ctx, TopicWall, ev); err != nil {
		return err
	}
	s.pubCount.Add(1)
	return nil
}

// ---------- stream.Hub & api.Server adapters ----------

// RegisterWithStream registers this Service's wall SnapshotProvider on hub for TopicWall.
func (s *Service) RegisterWithStream(hub *stream.Hub) {
	if hub == nil {
		return
	}
	hub.RegisterSnapshotProvider(reducers.TopicWall, s.StreamSnapshotProvider())
}

// APIWallVerifier adapts *Service onto api.WallTokenVerifier (used by api.Server for WallService).
type APIWallVerifier struct {
	svc *Service
}

// APIWallVerifier returns an api.WallTokenVerifier backed by s.
func (s *Service) APIWallVerifier() *APIWallVerifier {
	return &APIWallVerifier{svc: s}
}

// VerifyWallToken verifies a WallService Bearer token and returns an api.WallSession.
func (v *APIWallVerifier) VerifyWallToken(ctx context.Context, rawToken string) (api.WallSession, error) {
	dev, err := v.svc.VerifyToken(ctx, rawToken)
	if err != nil {
		return api.WallSession{}, err
	}
	return api.WallSession{
		WallID: dev.ID,
		Name:   dev.Name,
		Scope:  dev.Scope,
		Mode:   string(dev.Mode),
	}, nil
}

// StreamWallVerifier adapts *Service onto stream.WallVerifier (used by stream.Hub Hello handshake).
type StreamWallVerifier struct {
	svc *Service
}

// StreamWallVerifier returns a stream.WallVerifier backed by s.
func (s *Service) StreamWallVerifier() *StreamWallVerifier {
	return &StreamWallVerifier{svc: s}
}

// VerifyWallToken verifies a wall token sent in stream Hello and returns a stream.WallSession.
func (v *StreamWallVerifier) VerifyWallToken(ctx context.Context, rawToken string) (stream.WallSession, error) {
	dev, err := v.svc.VerifyToken(ctx, rawToken)
	if err != nil {
		return stream.WallSession{}, err
	}
	return stream.WallSession{
		WallID:   dev.ID,
		Device:   dev.ToProto(),
		Language: dev.Language,
	}, nil
}

// StreamAuditHook intercepts `auth.wall_connected` events from stream.Hub to persist
// wall_device.app_version and last_seen on every connect (WP-320 step 1), then forwards to next.
type StreamAuditHook struct {
	svc  *Service
	next stream.AuditSink
}

// StreamAuditHook returns a stream.AuditSink wrapping next.
func (s *Service) StreamAuditHook(next stream.AuditSink) *StreamAuditHook {
	return &StreamAuditHook{svc: s, next: next}
}

// Record records wall connect metadata and forwards to next.
func (h *StreamAuditHook) Record(ctx context.Context, ev stream.AuditEvent) error {
	if ev.Action == "auth.wall_connected" && ev.Target != "" {
		appVer, _ := ev.Detail["app_version"].(string)
		_ = h.svc.RecordWallConnect(ctx, ev.Target, appVer)
	}
	if h.next != nil {
		return h.next.Record(ctx, ev)
	}
	return nil
}

// StreamSnapshotProvider builds per-device mode/scope-shaped wall snapshots on stream subscribe/resync.
type StreamSnapshotProvider struct {
	svc *Service
}

// StreamSnapshotProvider returns a stream.SnapshotProvider for reducers.TopicWall.
func (s *Service) StreamSnapshotProvider() *StreamSnapshotProvider {
	return &StreamSnapshotProvider{svc: s}
}

// BuildSnapshot implements stream.SnapshotProvider. It always reads the device's live mode and
// scope from SQLite/cache rather than trusting handshake-time subscriber fields.
func (p *StreamSnapshotProvider) BuildSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	dev, ok := p.svc.resolveSubscriberDevice(ctx, req.Subscriber)
	if !ok {
		return nil, ErrDeviceRevoked
	}
	if dev.Status == StatusRevoked {
		return nil, ErrDeviceRevoked
	}
	detail, err := p.svc.BuildSnapshotForDevice(ctx, dev)
	if err != nil {
		return nil, err
	}
	headSeq := p.svc.topicHeadSeq(ctx, req.InternalTopic)
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Wall{
			Wall: detail.Snapshot,
		},
	}, nil
}

// StreamEventShaper shapes `wall.updated` events per connected wall device's live mode, scope,
// ambient_start, and language while forwarding non-wall topics to an optional inner shaper
// (such as stream.NewPrivateBuildqShaper).
type StreamEventShaper struct {
	svc   *Service
	inner stream.EventShaper
}

// StreamEventShaper returns a stream.EventShaper combining wall shaping with inner (default
// stream.NewPrivateBuildqShaper(s.store) when inner is nil).
func (s *Service) StreamEventShaper(inner stream.EventShaper) *StreamEventShaper {
	if inner == nil {
		inner = stream.NewPrivateBuildqShaper(s.store)
	}
	return &StreamEventShaper{svc: s, inner: inner}
}

// ShapeEvent implements stream.EventShaper.
func (sh *StreamEventShaper) ShapeEvent(ctx context.Context, sub stream.Subscriber, ev *v1.Event) (*v1.Event, bool) {
	if ev == nil {
		return nil, false
	}
	if ev.GetTopic() != TopicWall {
		if sh.inner != nil {
			return sh.inner.ShapeEvent(ctx, sub, ev)
		}
		return ev, true
	}
	if !sub.IsWall {
		return nil, false
	}
	dev, ok := sh.svc.resolveSubscriberDevice(ctx, sub)
	if !ok || dev.Status == StatusRevoked {
		return nil, false
	}
	wu, ok := ev.GetPayload().(*v1.Event_WallUpdated)
	if !ok || wu.WallUpdated == nil {
		return ev, true
	}

	// Defense-in-depth D2 check: strip any private thread even if an external caller published directly.
	cleanBase := sh.svc.stripPrivateThreadsFromSnapshot(ctx, wu.WallUpdated)
	projected := sh.svc.ProjectSnapshotForDevice(cleanBase, dev, sh.svc.now().UTC())

	cloned := proto.Clone(ev).(*v1.Event)
	cloned.Payload = &v1.Event_WallUpdated{WallUpdated: projected}
	return cloned, true
}

func (s *Service) resolveSubscriberDevice(ctx context.Context, sub stream.Subscriber) (WallDevice, bool) {
	wallID := sub.DeviceID
	if wallID == "" && sub.Wall != nil {
		wallID = sub.Wall.GetId()
	}
	if wallID != "" {
		if dev, ok := s.lookupLiveDevice(ctx, wallID); ok {
			return dev, true
		}
	}
	if sub.Wall != nil {
		mode, err := ModeFromProto(sub.Wall.GetMode())
		if err != nil {
			mode = ModeFull
		}
		scope, ids, err := NormalizeScope(sub.Wall.GetScope(), nil)
		if err != nil {
			scope = DefaultWallScope
			ids = nil
		}
		var amb *string
		if sub.Wall.AmbientStart != nil && *sub.Wall.AmbientStart != "" {
			v := *sub.Wall.AmbientStart
			amb = &v
		}
		lang := NormalizeLanguage(sub.Language)
		return WallDevice{
			ID:              wallID,
			Name:            sub.Wall.GetName(),
			Scope:           scope,
			ScopeProjectIDs: ids,
			Mode:            mode,
			AmbientStart:    amb,
			Language:        lang,
			AppVersion:      sub.AppVersion,
			Status:          StatusOnline,
			Version:         sub.Wall.GetVersion(),
		}, true
	}
	return WallDevice{}, false
}

func (s *Service) stripPrivateThreadsFromSnapshot(ctx context.Context, snap *v1.WallSnapshot) *v1.WallSnapshot {
	if snap == nil || len(snap.GetThreads()) == 0 {
		return snap
	}
	ids := make([]string, 0, len(snap.GetThreads()))
	for _, t := range snap.GetThreads() {
		if t.GetThreadId() != "" {
			ids = append(ids, t.GetThreadId())
		}
	}
	if len(ids) == 0 {
		return snap
	}
	priv := make(map[string]bool)
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id FROM thread WHERE visibility = 'private' AND id IN (` + sqlPlaceholders(len(ids)) + `)`
		args := make([]any, 0, len(ids))
		for _, id := range ids {
			args = append(args, id)
		}
		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err == nil {
				priv[id] = true
			}
		}
		return rows.Err()
	})
	if len(priv) == 0 {
		return snap
	}
	cp := proto.Clone(snap).(*v1.WallSnapshot)
	kept := make([]*v1.WallThread, 0, len(cp.Threads))
	for _, t := range cp.Threads {
		if priv[t.GetThreadId()] {
			continue
		}
		kept = append(kept, t)
	}
	cp.Threads = kept
	return cp
}

func (s *Service) topicHeadSeq(ctx context.Context, topic string) int64 {
	var head int64
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, topic).Scan(&head)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return head
}
