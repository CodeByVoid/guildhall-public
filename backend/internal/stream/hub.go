package stream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// Compile-time interface checks against peer package ports.
var (
	_ identity.Reauthorizer = (*Hub)(nil)
	_ identity.Publisher    = (*Hub)(nil)
	_ profile.Publisher     = (*Hub)(nil)
	_ mempressure.Publisher = (*Hub)(nil)
	_ http.Handler          = (*Hub)(nil)
)

// Stats reports point-in-time stream hub counters for observability and tests.
type Stats struct {
	Connections     int
	Subscriptions   int
	ActiveTopics    int
	RingCapPerTopic int
	SendBufferBytes uint64
}

// Hub is the Guild Hall WebSocket hub (Master Plan C2, Dev Plan §2.4 & §3.4).
type Hub struct {
	cfg Config

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed atomic.Bool

	snapSem  *dynamicSemaphore
	presence *presenceHub

	mu              sync.RWMutex
	topics          map[string]*topicHub          // internalTopic -> *topicHub
	conns           map[*conn]struct{}            // all authenticated active connections
	byDevice        map[string]*conn              // deviceKey ("dev:<id>" | "wall:<id>") -> *conn
	byMember        map[string]map[*conn]struct{} // memberID -> active member connections
	wallByID        map[string]*conn              // wallID -> active wall connection
	snapProviders   map[reducers.TopicKind]SnapshotProvider
	hubStatus       *v1.HubStatus
	hubStatusDirty  bool
	lastStatusSent  time.Time
	memPressureWarn bool
	ringCap         int
	inMemSeqs       map[string]int64 // used only when cfg.Store == nil

	subsCount     atomic.Int64
	maxSendQBytes atomic.Int64
	statusNotify  chan struct{}
	closeOnce     sync.Once
}

// New creates a new stream Hub, wires Store.OnCommit (unless DisableAutoOnCommit is set),
// and starts background housekeeping (presence/typing expiry and HubStatus keepalive).
func New(cfg Config) *Hub {
	cfg = cfg.withDefaults()
	if cfg.EventShaper == nil && cfg.Store != nil {
		cfg.EventShaper = NewPrivateBuildqShaper(cfg.Store)
	}
	ctx, cancel := context.WithCancel(context.Background())

	h := &Hub{
		cfg:           cfg,
		ctx:           ctx,
		cancel:        cancel,
		snapSem:       newDynamicSemaphore(cfg.SnapshotWorkers),
		topics:        make(map[string]*topicHub),
		conns:         make(map[*conn]struct{}),
		byDevice:      make(map[string]*conn),
		byMember:      make(map[string]map[*conn]struct{}),
		wallByID:      make(map[string]*conn),
		snapProviders: make(map[reducers.TopicKind]SnapshotProvider),
		ringCap:       cfg.Caps.StreamRingPerTopic(),
		inMemSeqs:     make(map[string]int64),
		statusNotify:  make(chan struct{}, 1),
	}
	h.presence = newPresenceHub(h)

	if cfg.InitialHubStatus != nil {
		h.hubStatus = normalizeHubStatus(cfg.InitialHubStatus, cfg.Now().UnixMilli())
		h.recordIndicatorMetrics(h.hubStatus)
	}

	if cfg.Store != nil && !cfg.DisableAutoOnCommit {
		cfg.Store.OnCommit(h.OnCommit)
	}

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		h.runHousekeeping()
	}()

	return h
}

// Handler returns the http.Handler serving `/stream`.
func (h *Hub) Handler() http.Handler { return h }

// ServeHTTP upgrades HTTP requests on `/stream` to WebSockets negotiating subprotocol `guildhall.v1`.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.closed.Load() {
		http.Error(w, "hub shutting down", http.StatusServiceUnavailable)
		return
	}

	acceptOpts := &websocket.AcceptOptions{
		Subprotocols: []string{Subprotocol},
	}
	if len(h.cfg.OriginPatterns) > 0 {
		acceptOpts.OriginPatterns = h.cfg.OriginPatterns
	} else if h.cfg.AllowAnyOrigin {
		acceptOpts.InsecureSkipVerify = true
	}

	ws, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		h.cfg.Logger.Debug("stream: websocket accept failed", "err", err)
		return
	}
	ws.SetReadLimit(DefaultMaxReadBytes)

	// Enforce subprotocol `guildhall.v1` (Dev Plan §2.4, WP-016 step 1).
	if ws.Subprotocol() != Subprotocol {
		_ = ws.Close(CloseBadProtocol, "subprotocol guildhall.v1 required")
		return
	}

	c := newConn(h, ws)
	h.wg.Add(1)
	defer h.wg.Done()
	c.run()
}

// RegisterSnapshotProvider registers a SnapshotProvider for a specific topic kind.
func (h *Hub) RegisterSnapshotProvider(kind reducers.TopicKind, p SnapshotProvider) {
	h.mu.Lock()
	if p == nil {
		delete(h.snapProviders, kind)
	} else {
		h.snapProviders[kind] = p
	}
	h.mu.Unlock()
}

func (h *Hub) snapshotProviderFor(kind reducers.TopicKind) SnapshotProvider {
	h.mu.RLock()
	p := h.snapProviders[kind]
	h.mu.RUnlock()
	if p != nil {
		return p
	}
	return h.cfg.SnapshotProvider
}

// OnCommit receives committed events from store.Store in strict commit/seq order and fans them out
// without blocking the store writer goroutine (Master Plan C2, ADR 0022).
func (h *Hub) OnCommit(events []store.CommittedEvent) {
	if h.closed.Load() || len(events) == 0 {
		return
	}
	committedAt := time.Now()
	if h.cfg.Metrics != nil {
		h.cfg.Metrics.IncEventsPublished(len(events))
	}
	dm, hasDetailed := h.cfg.Metrics.(DetailedMetrics)

	for _, ce := range events {
		if hasDetailed && ce.Topic == "hub" {
			dm.IncAdminEvent(ce.Type)
		}

		// Route `wall:<id>` to that wall device on wire topic `wall`, or route active topics directly.
		th := h.getTopicForPublish(ce.Topic)
		if th == nil {
			continue
		}
		th.publish(ce, committedAt)
	}
}

func (h *Hub) getTopicForPublish(internalTopic string) *topicHub {
	h.mu.RLock()
	th := h.topics[internalTopic]
	h.mu.RUnlock()
	if th != nil {
		return th
	}
	// When no SQLite Store is wired (in-memory tests), create the topic hub eagerly so events
	// published before a subscriber arrives are still retained in the ring.
	if h.cfg.Store == nil {
		wire := wireTopicOf(internalTopic)
		kind, ok := reducers.TopicKindOf(wire)
		if !ok {
			return nil
		}
		return h.getOrCreateTopic(internalTopic, wire, kind)
	}
	return nil
}

// Publish implements profile.Publisher, identity.Publisher, and mempressure.Publisher.
// When Store is configured, Publish durably appends the event in a Store transaction (assigning a
// gapless seq in `topic_seq` and delivering via OnCommit). Without Store, it assigns an in-memory
// seq and fans out directly.
func (h *Hub) Publish(ctx context.Context, topic, eventType string, payload any) error {
	if h.closed.Load() {
		return errors.New("stream: hub is closed")
	}
	if topic == "" || eventType == "" {
		return errors.New("stream: topic and event type are required")
	}
	raw, err := marshalPayloadAny(eventType, payload)
	if err != nil {
		return err
	}
	_, err = h.appendOrFanout(ctx, topic, eventType, raw)
	return err
}

// PublishEvent persists and broadcasts a typed *v1.Event on topic, returning its assigned seq.
func (h *Hub) PublishEvent(ctx context.Context, topic string, ev *v1.Event) (int64, error) {
	if h.closed.Load() {
		return 0, errors.New("stream: hub is closed")
	}
	if ev == nil || topic == "" || ev.GetType() == "" {
		return 0, errors.New("stream: PublishEvent requires topic and ev.Type")
	}
	raw, err := EncodeEvent(ev)
	if err != nil {
		return 0, err
	}
	return h.appendOrFanout(ctx, topic, ev.GetType(), raw)
}

func (h *Hub) appendOrFanout(ctx context.Context, topic, eventType string, raw []byte) (int64, error) {
	if h.cfg.Store != nil {
		var seq int64
		err := h.cfg.Store.Tx(ctx, func(w *store.Writer) error {
			var err error
			seq, err = w.AppendEvent(ctx, topic, eventType, raw)
			return err
		})
		if err != nil {
			return 0, fmt.Errorf("stream: append event %s/%s: %w", topic, eventType, err)
		}
		return seq, nil
	}

	h.mu.Lock()
	seq := h.inMemSeqs[topic] + 1
	h.inMemSeqs[topic] = seq
	h.mu.Unlock()

	h.OnCommit([]store.CommittedEvent{{
		Topic:   topic,
		Seq:     seq,
		Type:    eventType,
		Payload: raw,
		At:      h.cfg.Now().UnixMilli(),
	}})
	return seq, nil
}

// PublishEphemeral broadcasts an ephemeral frame (PresenceUpdate or TypingUpdate) to subscribers
// of topic without storing it in SQLite or assigning a seq (Master Plan C2).
func (h *Hub) PublishEphemeral(topic string, frame *v1.ServerFrame) {
	if h.closed.Load() || frame == nil || topic == "" {
		return
	}
	h.publishEphemeral(topic, frame, nil)
}

func (h *Hub) publishEphemeral(internalTopic string, frame *v1.ServerFrame, exclude *conn) {
	h.mu.RLock()
	th := h.topics[internalTopic]
	h.mu.RUnlock()
	if th == nil {
		return
	}
	th.broadcastEphemeral(frame, exclude)
}

// UpdateHubStatus stores the latest HubStatus, updates indicator metrics, and schedules a
// coalesced broadcast to all member connections (at most once per HubStatusMinInterval).
func (h *Hub) UpdateHubStatus(status *v1.HubStatus) {
	if h.closed.Load() {
		return
	}
	norm := normalizeHubStatus(status, h.cfg.Now().UnixMilli())
	h.recordIndicatorMetrics(norm)

	h.mu.Lock()
	h.hubStatus = norm
	h.hubStatusDirty = true
	h.mu.Unlock()

	select {
	case h.statusNotify <- struct{}{}:
	default:
	}
}

func (h *Hub) recordIndicatorMetrics(st *v1.HubStatus) {
	dm, ok := h.cfg.Metrics.(DetailedMetrics)
	if !ok {
		return
	}
	active := make(map[string]bool, 5)
	if st != nil {
		for _, r := range st.GetDegraded() {
			if code := degradedCodeName(r.GetKind()); code != "" {
				active[code] = true
			}
		}
	}
	for _, code := range []string{"on_battery", "memory_pressure", "disk_low", "queue_paused", "exclusive_window"} {
		dm.SetIndicatorReason(code, active[code])
	}
}

// SetMemoryPressure toggles lean memory-guard degradation (Master Plan C2):
// on lean profile, warn shrinks every topic ring to 200 events and snapshot workers to 1;
// clearing warn restores the configured caps (never raising above limits.Caps).
func (h *Hub) SetMemoryPressure(warn bool) {
	if h.cfg.Caps.Name() != limits.Lean {
		return
	}
	targetRing := h.cfg.Caps.StreamRingPerTopic()
	targetWorkers := h.cfg.SnapshotWorkers
	if warn {
		if targetRing > LeanWarnRingEvents {
			targetRing = LeanWarnRingEvents
		}
		targetWorkers = 1
	}

	h.mu.Lock()
	h.memPressureWarn = warn
	h.ringCap = targetRing
	topics := make([]*topicHub, 0, len(h.topics))
	for _, th := range h.topics {
		topics = append(topics, th)
	}
	h.mu.Unlock()

	h.snapSem.SetLimit(targetWorkers)
	for _, th := range topics {
		th.resizeRing(targetRing)
	}
}

// RevokeDevice implements identity.Reauthorizer: closes any live WebSocket for deviceID with
// close code 4003 immediately (Dev Plan §2.2, Master Plan C2).
func (h *Hub) RevokeDevice(_ context.Context, deviceID string) error {
	if deviceID == "" {
		return nil
	}
	h.mu.RLock()
	cDev := h.byDevice["dev:"+deviceID]
	cWall := h.byDevice["wall:"+deviceID]
	h.mu.RUnlock()

	if cDev != nil {
		go cDev.closeWithCode(CloseDeviceRevoked, "device revoked")
	}
	if cWall != nil {
		go cWall.closeWithCode(CloseDeviceRevoked, "wall revoked")
	}
	return nil
}

// Disconnect closes every active WebSocket of memberID with close code 4003 (Master Plan C2
// deactivation path).
func (h *Hub) Disconnect(ctx context.Context, memberID string) error {
	return h.DisconnectMember(ctx, memberID, CloseDeviceRevoked, "member deactivated")
}

// DisconnectMember closes every active WebSocket of memberID immediately with code and reason.
func (h *Hub) DisconnectMember(_ context.Context, memberID string, code websocket.StatusCode, reason string) error {
	if memberID == "" {
		return nil
	}
	h.mu.RLock()
	set := h.byMember[memberID]
	conns := make([]*conn, 0, len(set))
	for c := range set {
		conns = append(conns, c)
	}
	h.mu.RUnlock()

	for _, c := range conns {
		go c.closeWithCode(code, reason)
	}
	return nil
}

// ReauthorizeMember implements identity.Reauthorizer: refreshes cached roles_version/admin status
// and re-checks every active subscription of memberID's connections, unsubscribing any revoked
// topic and sending Resync{reason: "permission_changed"} (Master Plan C2).
func (h *Hub) ReauthorizeMember(ctx context.Context, memberID string, rolesVersion int64) error {
	if memberID == "" {
		return nil
	}
	h.mu.RLock()
	set := h.byMember[memberID]
	conns := make([]*conn, 0, len(set))
	for c := range set {
		conns = append(conns, c)
	}
	h.mu.RUnlock()

	for _, c := range conns {
		c.sub.RolesVersion = rolesVersion
		if h.cfg.Authorizer == nil {
			continue
		}
		if admin, err := h.cfg.Authorizer.IsAdmin(ctx, c.sub); err == nil {
			c.isAdmin.Store(admin)
		}
		topics := c.snapshotTopics()
		for internalTopic, th := range topics {
			dec, err := h.cfg.Authorizer.CanSubscribe(ctx, c.sub, th.wireTopic)
			if err != nil {
				h.cfg.Logger.Warn("stream: reauthorize check failed",
					"member_id", memberID, "topic", th.wireTopic, "err", err)
				continue
			}
			if !dec.Allowed {
				c.handleUnsubscribe(th.wireTopic)
				if h.cfg.Metrics != nil {
					h.cfg.Metrics.IncResync("permission_changed")
				}
				c.enqueueControl(&v1.ServerFrame{
					Frame: &v1.ServerFrame_Resync{
						Resync: &v1.Resync{
							Topic:  th.wireTopic,
							Reason: "permission_changed",
						},
					},
				})
				continue
			}
			// If metadata_only status changed (e.g. removed from project while still admin),
			// request a fresh snapshot via permission_changed resync.
			th.mu.Lock()
			ts := th.subs[c]
			metaChanged := ts != nil && ts.metadataOnly != dec.MetadataOnly
			if ts != nil {
				ts.metadataOnly = dec.MetadataOnly
			}
			th.mu.Unlock()
			if metaChanged {
				c.sendq.DropTopic(internalTopic)
				if h.cfg.Metrics != nil {
					h.cfg.Metrics.IncResync("permission_changed")
				}
				c.enqueueControl(&v1.ServerFrame{
					Frame: &v1.ServerFrame_Resync{
						Resync: &v1.Resync{
							Topic:  th.wireTopic,
							Reason: "permission_changed",
						},
					},
				})
			}
		}
	}
	return nil
}

// ResyncWall notifies a paired wall connection to reload its snapshot after a mode/scope change
// in P18 > Walls (Master Plan C2).
func (h *Hub) ResyncWall(_ context.Context, wallID string) error {
	if wallID == "" {
		return nil
	}
	h.mu.RLock()
	c := h.wallByID[wallID]
	h.mu.RUnlock()
	if c == nil {
		return nil
	}
	c.sendq.DropTopic("wall")
	if h.cfg.Metrics != nil {
		h.cfg.Metrics.IncResync("permission_changed")
	}
	c.enqueueControl(&v1.ServerFrame{
		Frame: &v1.ServerFrame_Resync{
			Resync: &v1.Resync{
				Topic:  "wall",
				Reason: "permission_changed",
			},
		},
	})
	return nil
}

// Stats returns a snapshot of current hub counts and active cap settings.
func (h *Hub) Stats() Stats {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return Stats{
		Connections:     len(h.conns),
		Subscriptions:   int(h.subsCount.Load()),
		ActiveTopics:    len(h.topics),
		RingCapPerTopic: h.ringCap,
		SendBufferBytes: h.cfg.Caps.StreamSendBufferBytes(),
	}
}

// Close shuts down the hub, closes every active socket with CloseShuttingDown (4010),
// stops all timers, and waits for goroutines to exit.
func (h *Hub) Close() error {
	h.closeOnce.Do(func() {
		h.closed.Store(true)
		h.cancel()
		h.snapSem.Close()

		h.mu.Lock()
		conns := make([]*conn, 0, len(h.conns))
		for c := range h.conns {
			conns = append(conns, c)
		}
		topics := make([]*topicHub, 0, len(h.topics))
		for _, th := range h.topics {
			topics = append(topics, th)
		}
		h.mu.Unlock()

		for _, th := range topics {
			th.close()
		}
		var closeWG sync.WaitGroup
		for _, c := range conns {
			closeWG.Add(1)
			go func(cn *conn) {
				defer closeWG.Done()
				cn.closeWithCode(CloseShuttingDown, "hub shutting down")
			}(c)
		}
		closeWG.Wait()
		h.wg.Wait()
	})
	return nil
}

func (h *Hub) registerConn(c *conn) bool {
	h.mu.Lock()
	var replaced *conn
	if old, ok := h.byDevice[c.deviceKey]; ok && old != c {
		replaced = old
		delete(h.conns, old)
		if !old.sub.IsWall && old.sub.MemberID != "" {
			if set := h.byMember[old.sub.MemberID]; set != nil {
				delete(set, old)
				if len(set) == 0 {
					delete(h.byMember, old.sub.MemberID)
				}
			}
		}
		if old.sub.IsWall && old.sub.DeviceID != "" && h.wallByID[old.sub.DeviceID] == old {
			delete(h.wallByID, old.sub.DeviceID)
		}
	}

	if replaced == nil && len(h.conns) >= h.cfg.MaxConnections {
		h.mu.Unlock()
		return false
	}

	h.conns[c] = struct{}{}
	h.byDevice[c.deviceKey] = c
	if c.sub.IsWall {
		h.wallByID[c.sub.DeviceID] = c
	} else if c.sub.MemberID != "" {
		set := h.byMember[c.sub.MemberID]
		if set == nil {
			set = make(map[*conn]struct{})
			h.byMember[c.sub.MemberID] = set
		}
		set[c] = struct{}{}
	}
	connCount := len(h.conns)
	wallCounts := h.countWallsLocked()
	h.mu.Unlock()

	if h.cfg.Metrics != nil {
		h.cfg.Metrics.SetConnections(connCount)
		h.recordWallMetrics(wallCounts)
	}
	if replaced != nil {
		go replaced.closeWithCode(CloseReplaced, "replaced by newer connection for same device")
	}
	return true
}

func (h *Hub) unregisterConn(c *conn) {
	h.mu.Lock()
	_, existed := h.conns[c]
	delete(h.conns, c)
	if h.byDevice[c.deviceKey] == c {
		delete(h.byDevice, c.deviceKey)
	}
	if !c.sub.IsWall && c.sub.MemberID != "" {
		if set := h.byMember[c.sub.MemberID]; set != nil {
			delete(set, c)
			if len(set) == 0 {
				delete(h.byMember, c.sub.MemberID)
			}
		}
	}
	if c.sub.IsWall && c.sub.DeviceID != "" && h.wallByID[c.sub.DeviceID] == c {
		delete(h.wallByID, c.sub.DeviceID)
	}
	connCount := len(h.conns)
	wallCounts := h.countWallsLocked()
	h.mu.Unlock()

	if existed && h.cfg.Metrics != nil {
		h.cfg.Metrics.SetConnections(connCount)
		h.recordWallMetrics(wallCounts)
	}
}

func (h *Hub) countWallsLocked() map[string]int {
	counts := map[string]int{"full": 0, "summary": 0, "ambient": 0}
	for _, c := range h.wallByID {
		counts[wallModeLabel(c.sub.Wall)]++
	}
	return counts
}

func (h *Hub) recordWallMetrics(counts map[string]int) {
	dm, ok := h.cfg.Metrics.(DetailedMetrics)
	if !ok {
		return
	}
	for mode, n := range counts {
		dm.SetWallConnections(mode, n)
	}
}

func (h *Hub) getOrCreateTopic(internalTopic, wireTopic string, kind reducers.TopicKind) *topicHub {
	h.mu.RLock()
	th := h.topics[internalTopic]
	h.mu.RUnlock()
	if th != nil {
		return th
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if th = h.topics[internalTopic]; th != nil {
		return th
	}
	th = newTopicHub(h, internalTopic, wireTopic, kind, h.ringCap)
	h.topics[internalTopic] = th
	return th
}

func (h *Hub) dropTopicIfIdle(th *topicHub) {
	// Strict lock order: Hub.mu -> topicHub.mu.
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.topics[th.internalTopic] != th {
		return
	}
	th.mu.Lock()
	defer th.mu.Unlock()
	if len(th.subs) > 0 || th.dropped {
		return
	}
	th.dropped = true
	if th.coalesceTimer != nil {
		th.coalesceTimer.Stop()
		th.coalesceTimer = nil
	}
	th.idleTimer = nil
	delete(h.topics, th.internalTopic)
}

func (h *Hub) addSubscriptions(delta int) {
	n := h.subsCount.Add(int64(delta))
	if n < 0 {
		h.subsCount.Store(0)
		n = 0
	}
	if h.cfg.Metrics != nil {
		h.cfg.Metrics.SetSubscriptions(int(n))
	}
}

func (h *Hub) observeSendQueueDepth(depth int) {
	for {
		cur := h.maxSendQBytes.Load()
		if int64(depth) <= cur {
			return
		}
		if h.maxSendQBytes.CompareAndSwap(cur, int64(depth)) {
			if dm, ok := h.cfg.Metrics.(DetailedMetrics); ok {
				dm.SetSendQueueMaxBytes(depth)
			}
			return
		}
	}
}

func (h *Hub) needsShaping(kind reducers.TopicKind) bool {
	if h.cfg.EventShaper == nil {
		return false
	}
	return kind == reducers.TopicBuildq || kind == reducers.TopicWall || kind == reducers.TopicProject
}

func (h *Hub) shapeEvent(ctx context.Context, sub Subscriber, _ reducers.TopicKind, ev *v1.Event) (*v1.Event, bool) {
	if h.cfg.EventShaper == nil {
		return ev, true
	}
	return h.cfg.EventShaper.ShapeEvent(ctx, sub, ev)
}

func (h *Hub) hubStatusForConn(ctx context.Context, c *conn) *v1.HubStatus {
	h.mu.RLock()
	base := h.hubStatus
	h.mu.RUnlock()
	if base == nil {
		return nil
	}
	var affectsMe []v1.DegradedKind
	if !c.sub.IsWall && h.cfg.AffectsMe != nil {
		affectsMe = h.cfg.AffectsMe.AffectsMe(ctx, c.sub.MemberID, base)
	}
	return filterHubStatusForSubscriber(base, c.isAdmin.Load(), affectsMe, h.cfg.Now().UnixMilli())
}

func (h *Hub) broadcastHubStatus() {
	h.mu.Lock()
	base := h.hubStatus
	h.hubStatusDirty = false
	h.lastStatusSent = h.cfg.Now()
	if base == nil || len(h.conns) == 0 {
		h.mu.Unlock()
		return
	}
	conns := make([]*conn, 0, len(h.conns))
	for c := range h.conns {
		if !c.sub.IsWall {
			conns = append(conns, c)
		}
	}
	h.mu.Unlock()

	nowMs := h.cfg.Now().UnixMilli()
	for _, c := range conns {
		var affectsMe []v1.DegradedKind
		if h.cfg.AffectsMe != nil {
			affectsMe = h.cfg.AffectsMe.AffectsMe(c.ctx, c.sub.MemberID, base)
		}
		st := filterHubStatusForSubscriber(base, c.isAdmin.Load(), affectsMe, nowMs)
		c.enqueueControl(&v1.ServerFrame{
			Frame: &v1.ServerFrame_HubStatus{HubStatus: st},
		})
	}
}

func (h *Hub) runHousekeeping() {
	sweepInterval := min(time.Second, min(h.cfg.PresenceTTL, h.cfg.TypingTTL)/2)
	if sweepInterval < 20*time.Millisecond {
		sweepInterval = 20 * time.Millisecond
	}
	sweepTicker := time.NewTicker(sweepInterval)
	defer sweepTicker.Stop()

	keepaliveTicker := time.NewTicker(h.cfg.HubStatusKeepalive)
	defer keepaliveTicker.Stop()

	var (
		throttleTimer *time.Timer
		throttleCh    <-chan time.Time
	)
	stopThrottle := func() {
		if throttleTimer != nil {
			throttleTimer.Stop()
			throttleTimer = nil
			throttleCh = nil
		}
	}
	defer stopThrottle()

	for {
		select {
		case <-h.ctx.Done():
			return

		case <-sweepTicker.C:
			h.presence.Sweep()

		case <-keepaliveTicker.C:
			h.broadcastHubStatus()

		case <-h.statusNotify:
			h.mu.RLock()
			dirty := h.hubStatusDirty
			since := h.cfg.Now().Sub(h.lastStatusSent)
			hasSent := !h.lastStatusSent.IsZero()
			h.mu.RUnlock()
			if !dirty {
				continue
			}
			if !hasSent || since >= h.cfg.HubStatusMinInterval {
				stopThrottle()
				h.broadcastHubStatus()
			} else if throttleTimer == nil {
				wait := h.cfg.HubStatusMinInterval - since
				if wait < time.Millisecond {
					wait = time.Millisecond
				}
				throttleTimer = time.NewTimer(wait)
				throttleCh = throttleTimer.C
			}

		case <-throttleCh:
			throttleTimer = nil
			throttleCh = nil
			h.mu.RLock()
			dirty := h.hubStatusDirty
			h.mu.RUnlock()
			if dirty {
				h.broadcastHubStatus()
			}
		}
	}
}
