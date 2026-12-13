package stream

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

type subState uint8

const (
	subSyncing subState = iota // buffering live commits while snapshot or DB replay runs
	subLive                    // receiving live events directly
)

type topicSub struct {
	conn          *conn
	state         subState
	metadataOnly  bool
	resyncPending bool
	syncedSeq     int64        // highest seq already delivered via snapshot/replay/live
	pending       []*ringEntry // buffered live commits during subSyncing
	pendingBytes  int
	overflowed    bool
}

// topicHub manages one active stream topic: its in-memory replay ring, subscribers,
// 50 ms delta coalescer (for thread:* topics), and 60 s idle-drop timer.
type topicHub struct {
	hub           *Hub
	internalTopic string
	wireTopic     string
	kind          reducers.TopicKind

	mu            sync.Mutex
	ring          *topicRing
	lastSeq       int64
	subs          map[*conn]*topicSub
	pendingBatch  []*ringEntry
	pendingBytes  int
	coalesceTimer *time.Timer
	idleTimer     *time.Timer
	dropped       bool
}

func newTopicHub(hub *Hub, internalTopic, wireTopic string, kind reducers.TopicKind, ringCap int) *topicHub {
	return &topicHub{
		hub:           hub,
		internalTopic: internalTopic,
		wireTopic:     wireTopic,
		kind:          kind,
		ring:          newTopicRing(ringCap),
		subs:          make(map[*conn]*topicSub),
	}
}

func (th *topicHub) resizeRing(newCap int) {
	th.mu.Lock()
	th.ring.Resize(newCap)
	th.mu.Unlock()
}

// close stops any active timers when the Hub shuts down.
func (th *topicHub) close() {
	th.mu.Lock()
	th.dropped = true
	if th.coalesceTimer != nil {
		th.coalesceTimer.Stop()
		th.coalesceTimer = nil
	}
	if th.idleTimer != nil {
		th.idleTimer.Stop()
		th.idleTimer = nil
	}
	th.pendingBatch = nil
	th.pendingBytes = 0
	th.mu.Unlock()
}

// publish handles a newly committed event for this topic (called from Hub.OnCommit on the store
// writer goroutine or from in-memory Publish). Never blocks and never calls Store.Tx/Read.
func (th *topicHub) publish(ce store.CommittedEvent, committedAt time.Time) {
	ev := DecodeCommittedEvent(th.wireTopic, ce)
	wireBin, err := proto.Marshal(&v1.ServerFrame{
		Frame: &v1.ServerFrame_Event{Event: ev},
	})
	if err != nil {
		th.hub.cfg.Logger.Error("stream: marshal event frame failed", "topic", th.internalTopic, "seq", ce.Seq, "err", err)
		return
	}
	entry := &ringEntry{
		seq:         ce.Seq,
		at:          ce.At,
		eventType:   ce.Type,
		ev:          ev,
		wireBin:     wireBin,
		committedAt: committedAt,
	}

	th.mu.Lock()
	defer th.mu.Unlock()
	if th.dropped {
		return
	}

	// Gap and duplicate check (Master Plan C2: "seq == last+1").
	if th.lastSeq > 0 {
		if ce.Seq <= th.lastSeq {
			// Already seen (e.g., ring was warmed from SQLite right as this OnCommit ran).
			return
		}
		if ce.Seq != th.lastSeq+1 {
			// Server-side gap: bug or missing commit; notify all subscribers with Resync{server_gap}.
			th.hub.cfg.Logger.Error("stream: server sequence gap detected",
				"topic", th.internalTopic, "expected_seq", th.lastSeq+1, "got_seq", ce.Seq)
			if th.hub.cfg.Metrics != nil {
				th.hub.cfg.Metrics.IncGap()
			}
			th.stopCoalescerLocked()
			th.ring.Clear()
			th.ring.Push(entry)
			th.lastSeq = ce.Seq
			th.broadcastServerResyncLocked("server_gap")
			return
		}
	}

	th.ring.Push(entry)
	th.lastSeq = ce.Seq

	if len(th.subs) == 0 {
		return
	}

	// Syncing subscribers always buffer every committed entry in seq order until their replay/snapshot
	// completes (regardless of whether live subscribers receive coalesced Batches).
	hasLive := false
	for _, ts := range th.subs {
		if ts.state == subSyncing {
			th.bufferSyncingEntryLocked(ts, entry)
		} else {
			hasLive = true
		}
	}
	if !hasLive {
		return
	}

	// 50 ms coalescing for agent.text.delta and agent.terminal.output on thread:* topics.
	if isCoalescableEvent(th.kind, entry.eventType) {
		th.pendingBatch = append(th.pendingBatch, entry)
		th.pendingBytes += len(entry.wireBin)
		if len(th.pendingBatch) >= th.hub.cfg.CoalesceMaxEvents || th.pendingBytes >= th.hub.cfg.CoalesceMaxBytes {
			th.flushCoalescerLocked()
			return
		}
		if th.coalesceTimer == nil {
			th.coalesceTimer = time.AfterFunc(th.hub.cfg.CoalesceWindow, th.onCoalesceTimer)
		}
		return
	}

	// Non-coalescable event: flush any pending deltas FIRST so turn.ended never overtakes a delta.
	if len(th.pendingBatch) > 0 {
		th.flushCoalescerLocked()
	}
	th.fanoutEntryToLiveLocked(entry)
}

func (th *topicHub) bufferSyncingEntryLocked(ts *topicSub, entry *ringEntry) {
	if ts.overflowed {
		return
	}
	maxBuf := int(th.hub.cfg.Caps.StreamSendBufferBytes()) //nolint:gosec // <= a few MiB
	if ts.pendingBytes+len(entry.wireBin) > maxBuf {
		ts.pending = nil
		ts.pendingBytes = 0
		ts.overflowed = true
		return
	}
	ts.pending = append(ts.pending, entry)
	ts.pendingBytes += len(entry.wireBin)
}

func (th *topicHub) onCoalesceTimer() {
	th.mu.Lock()
	defer th.mu.Unlock()
	if th.dropped || len(th.pendingBatch) == 0 {
		th.coalesceTimer = nil
		return
	}
	th.flushCoalescerLocked()
}

func (th *topicHub) stopCoalescerLocked() {
	if th.coalesceTimer != nil {
		th.coalesceTimer.Stop()
		th.coalesceTimer = nil
	}
	th.pendingBatch = nil
	th.pendingBytes = 0
}

// flushCoalescerLocked sends pendingBatch as a single Batch frame to every live subscriber.
func (th *topicHub) flushCoalescerLocked() {
	if th.coalesceTimer != nil {
		th.coalesceTimer.Stop()
		th.coalesceTimer = nil
	}
	batchEntries := th.pendingBatch
	th.pendingBatch = nil
	th.pendingBytes = 0
	if len(batchEntries) == 0 {
		return
	}

	events := make([]*v1.Event, len(batchEntries))
	earliestCommit := batchEntries[0].committedAt
	for i, e := range batchEntries {
		events[i] = e.ev
	}
	sharedFrame := &v1.ServerFrame{
		Frame: &v1.ServerFrame_Batch{
			Batch: &v1.Batch{Events: events},
		},
	}
	sharedBin, err := proto.Marshal(sharedFrame)
	if err != nil {
		th.hub.cfg.Logger.Error("stream: marshal batch frame failed", "topic", th.internalTopic, "err", err)
		return
	}
	lastBatchSeq := batchEntries[len(batchEntries)-1].seq

	for _, ts := range th.subs {
		if ts.state != subLive || ts.resyncPending {
			continue
		}
		if lastBatchSeq <= ts.syncedSeq {
			continue
		}
		th.deliverBatchToSubLocked(ts, batchEntries, sharedBin, earliestCommit)
	}
}

func (th *topicHub) deliverBatchToSubLocked(ts *topicSub, batchEntries []*ringEntry, sharedBin []byte, committedAt time.Time) {
	c := ts.conn
	firstUnseen := 0
	for firstUnseen < len(batchEntries) && batchEntries[firstUnseen].seq <= ts.syncedSeq {
		firstUnseen++
	}
	if firstUnseen >= len(batchEntries) {
		return
	}

	// Fast path: binary client, full batch unseen, and no per-subscriber event shaper.
	if firstUnseen == 0 && !c.useJSON && !th.hub.needsShaping(th.kind) {
		th.enqueueTopicDataLocked(ts, outboundFrame{
			class:       frameData,
			topic:       th.internalTopic,
			frameType:   "batch",
			data:        sharedBin,
			isText:      false,
			committedAt: committedAt,
		}, batchEntries[len(batchEntries)-1].seq)
		return
	}

	// Tail slice, JSON client, or shaped events.
	sliceEntries := batchEntries[firstUnseen:]
	evs := make([]*v1.Event, 0, len(sliceEntries))
	for _, e := range sliceEntries {
		ev, keep := th.hub.shapeEvent(c.ctx, c.sub, th.kind, e.ev)
		if !keep {
			continue
		}
		evs = append(evs, ev)
	}
	if len(evs) == 0 {
		ts.syncedSeq = sliceEntries[len(sliceEntries)-1].seq
		return
	}
	frame := &v1.ServerFrame{
		Frame: &v1.ServerFrame_Batch{
			Batch: &v1.Batch{Events: evs},
		},
	}
	raw, err := marshalServerFrame(frame, c.useJSON)
	if err != nil {
		return
	}
	th.enqueueTopicDataLocked(ts, outboundFrame{
		class:       frameData,
		topic:       th.internalTopic,
		frameType:   "batch",
		data:        raw,
		isText:      c.useJSON,
		committedAt: committedAt,
	}, sliceEntries[len(sliceEntries)-1].seq)
}

func (th *topicHub) fanoutEntryToLiveLocked(entry *ringEntry) {
	for _, ts := range th.subs {
		if ts.state != subLive || ts.resyncPending {
			continue
		}
		if entry.seq <= ts.syncedSeq {
			continue
		}
		th.deliverEntryToSubLocked(ts, entry)
	}
}

func (th *topicHub) deliverEntryToSubLocked(ts *topicSub, entry *ringEntry) bool {
	c := ts.conn
	if !c.useJSON && !th.hub.needsShaping(th.kind) {
		return th.enqueueTopicDataLocked(ts, outboundFrame{
			class:       frameData,
			topic:       th.internalTopic,
			frameType:   "event",
			data:        entry.wireBin,
			isText:      false,
			committedAt: entry.committedAt,
		}, entry.seq)
	}
	ev, keep := th.hub.shapeEvent(c.ctx, c.sub, th.kind, entry.ev)
	if !keep {
		ts.syncedSeq = entry.seq
		return true
	}
	frame := &v1.ServerFrame{
		Frame: &v1.ServerFrame_Event{Event: ev},
	}
	raw, err := marshalServerFrame(frame, c.useJSON)
	if err != nil {
		return false
	}
	return th.enqueueTopicDataLocked(ts, outboundFrame{
		class:       frameData,
		topic:       th.internalTopic,
		frameType:   "event",
		data:        raw,
		isText:      c.useJSON,
		committedAt: entry.committedAt,
	}, entry.seq)
}

func (th *topicHub) enqueueTopicDataLocked(ts *topicSub, f outboundFrame, seq int64) bool {
	c := ts.conn
	outcome, depth := c.sendq.Enqueue(f)
	th.hub.observeSendQueueDepth(depth)
	switch outcome {
	case enqueueOK:
		ts.syncedSeq = seq
		return true
	case enqueueTopicOverflow:
		th.triggerSlowConsumerResyncLocked(ts)
		return false
	case enqueueClosed:
		return false
	default:
		return false
	}
}

func (th *topicHub) triggerSlowConsumerResyncLocked(ts *topicSub) {
	if ts.resyncPending {
		return
	}
	ts.resyncPending = true
	c := ts.conn
	if th.hub.cfg.Metrics != nil {
		th.hub.cfg.Metrics.IncResync("slow_consumer")
	}
	frame := &v1.ServerFrame{
		Frame: &v1.ServerFrame_Resync{
			Resync: &v1.Resync{
				Topic:  th.wireTopic,
				Reason: "slow_consumer",
			},
		},
	}
	raw, err := marshalServerFrame(frame, c.useJSON)
	if err == nil {
		outcome, _ := c.sendq.Enqueue(outboundFrame{
			class:     frameControl,
			topic:     th.internalTopic,
			frameType: "resync",
			data:      raw,
			isText:    c.useJSON,
		})
		if outcome == enqueueCtrlOverflow {
			go c.closeWithCode(CloseSlowConsumer, "control queue overflow")
			return
		}
	}
	if c.sendq.RecordSlowResync(th.hub.cfg.Now()) {
		go c.closeWithCode(CloseSlowConsumer, "too many slow-consumer resyncs")
	}
}

func (th *topicHub) broadcastServerResyncLocked(reason string) {
	for _, ts := range th.subs {
		if ts.resyncPending {
			continue
		}
		ts.resyncPending = true
		ts.pending = nil
		ts.pendingBytes = 0
		c := ts.conn
		c.sendq.DropTopic(th.internalTopic)
		if th.hub.cfg.Metrics != nil {
			th.hub.cfg.Metrics.IncResync(reason)
		}
		frame := &v1.ServerFrame{
			Frame: &v1.ServerFrame_Resync{
				Resync: &v1.Resync{
					Topic:  th.wireTopic,
					Reason: reason,
				},
			},
		}
		if raw, err := marshalServerFrame(frame, c.useJSON); err == nil {
			outcome, _ := c.sendq.Enqueue(outboundFrame{
				class:     frameControl,
				topic:     th.internalTopic,
				frameType: "resync",
				data:      raw,
				isText:    c.useJSON,
			})
			if outcome == enqueueCtrlOverflow {
				go c.closeWithCode(CloseSlowConsumer, "control queue overflow")
			}
		}
	}
}

// broadcastEphemeral sends a best-effort frame (PresenceUpdate or TypingUpdate) to every subscriber.
func (th *topicHub) broadcastEphemeral(frame *v1.ServerFrame, excludeConn *conn) {
	frameType := serverFrameTypeName(frame)
	binRaw, err := proto.Marshal(frame)
	if err != nil {
		return
	}
	var jsonRaw []byte

	th.mu.Lock()
	defer th.mu.Unlock()
	if th.dropped || len(th.subs) == 0 {
		return
	}
	for c := range th.subs {
		if excludeConn != nil && c == excludeConn {
			continue
		}
		raw := binRaw
		if c.useJSON {
			if jsonRaw == nil {
				jsonRaw, err = protoJSONMarshal.Marshal(frame)
				if err != nil {
					continue
				}
			}
			raw = jsonRaw
		}
		_, depth := c.sendq.Enqueue(outboundFrame{
			class:     frameEphemeral,
			topic:     th.internalTopic,
			frameType: frameType,
			data:      raw,
			isText:    c.useJSON,
		})
		th.hub.observeSendQueueDepth(depth)
	}
}

// unsubscribe removes conn from this topic and arms the idle-drop timer when the last subscriber leaves.
func (th *topicHub) unsubscribe(c *conn) (removed bool) {
	th.mu.Lock()
	defer th.mu.Unlock()
	if _, ok := th.subs[c]; !ok {
		return false
	}
	delete(th.subs, c)
	c.sendq.DropTopic(th.internalTopic)
	if len(th.subs) == 0 {
		th.stopCoalescerLocked()
		// Keep in-memory topics alive when no Store is configured (unit tests without SQLite).
		if th.hub.cfg.Store != nil && !th.dropped {
			if th.idleTimer != nil {
				th.idleTimer.Stop()
			}
			th.idleTimer = time.AfterFunc(th.hub.cfg.TopicIdleDrop, func() {
				th.hub.dropTopicIfIdle(th)
			})
		}
	}
	return true
}

// subscribe registers conn on th and delivers either in-memory ring replay, SQLite replay,
// or a typed Snapshot followed by gapless live events.
func (th *topicHub) subscribe(ctx context.Context, c *conn, fromSeq int64, metadataOnly bool) error {
	nowMs := th.hub.cfg.Now().UnixMilli()
	maxAgeMs := th.hub.cfg.MaxReplayAge.Milliseconds()

	ts := &topicSub{
		conn:         c,
		state:        subSyncing,
		metadataOnly: metadataOnly,
	}

	th.mu.Lock()
	if th.dropped {
		th.mu.Unlock()
		return errors.New("stream: topic hub dropped during subscribe")
	}
	if th.idleTimer != nil {
		th.idleTimer.Stop()
		th.idleTimer = nil
	}
	_, alreadySub := th.subs[c]
	th.subs[c] = ts
	// Clear any older frames for this topic queued prior to re-subscribe.
	c.sendq.DropTopic(th.internalTopic)

	// Fast path: caught up or in-memory ring covers (fromSeq+1 .. lastSeq).
	if fromSeq > 0 && th.lastSeq > 0 {
		if fromSeq == th.lastSeq {
			ts.syncedSeq = fromSeq
			ts.state = subLive
			th.mu.Unlock()
			if !alreadySub {
				th.hub.addSubscriptions(1)
			}
			return nil
		}
		if fromSeq < th.lastSeq && th.lastSeq-fromSeq <= th.hub.cfg.MaxReplayEvents {
			if entries, ok := th.ring.ReadAfter(fromSeq); ok && len(entries) > 0 {
				if nowMs-entries[0].at <= maxAgeMs {
					for _, e := range entries {
						if !th.deliverEntryToSubLocked(ts, e) {
							break
						}
					}
					if !ts.resyncPending {
						ts.syncedSeq = entries[len(entries)-1].seq
					}
					ts.state = subLive
					th.mu.Unlock()
					if !alreadySub {
						th.hub.addSubscriptions(1)
					}
					return nil
				}
			}
		}
	}
	ringLastSeq := th.lastSeq
	th.mu.Unlock()

	if !alreadySub {
		th.hub.addSubscriptions(1)
	}

	// Slow path (outside th.mu): decide between SQLite replay vs Snapshot.
	var (
		replayEntries []*ringEntry
		snapshot      *v1.Snapshot
		syncSeq       int64
		needSnapshot  bool
		snapReason    string
		headSeq       = ringLastSeq
	)

	if fromSeq == 0 {
		needSnapshot = true
		snapReason = ""
		if th.hub.cfg.Store != nil {
			var err error
			headSeq, err = th.readHeadSeqFromDB(ctx)
			if err != nil {
				th.abortSubscribe(c, ts)
				return err
			}
		}
	} else if th.hub.cfg.Store == nil {
		// In-memory only mode: fromSeq was not in the ring (either > lastSeq, > MaxReplayEvents,
		// older than ring, or older than MaxReplayAge).
		needSnapshot = true
		snapReason = "too_old"
	} else {
		var err error
		replayEntries, headSeq, needSnapshot, snapReason, err = th.loadReplayFromDB(ctx, fromSeq, nowMs, maxAgeMs)
		if err != nil {
			th.abortSubscribe(c, ts)
			return err
		}
		if !needSnapshot {
			syncSeq = headSeq
		}
	}

	if needSnapshot {
		var err error
		snapshot, err = th.buildSnapshot(ctx, c.sub, metadataOnly, snapReason, headSeq)
		if err != nil {
			th.abortSubscribe(c, ts)
			return err
		}
		syncSeq = snapshot.GetSeq()
	}

	// Finalize: send Snapshot or DB replay, then drain live events buffered during subSyncing.
	th.mu.Lock()
	defer th.mu.Unlock()

	// Ensure this subscribe attempt is still the active one for c.
	if th.dropped || th.subs[c] != ts {
		return nil
	}

	// Warm the ring if the topic hub started cold (e.g. after hub restart).
	if th.lastSeq == 0 && syncSeq > 0 {
		th.lastSeq = syncSeq
		if len(replayEntries) > 0 {
			start := 0
			if len(replayEntries) > th.ring.Cap() {
				start = len(replayEntries) - th.ring.Cap()
			}
			for _, e := range replayEntries[start:] {
				th.ring.Push(e)
			}
		}
	}

	if ts.overflowed {
		ts.state = subLive
		th.triggerSlowConsumerResyncLocked(ts)
		return nil
	}

	if snapshot != nil {
		frame := &v1.ServerFrame{
			Frame: &v1.ServerFrame_Snapshot{Snapshot: snapshot},
		}
		raw, err := marshalServerFrame(frame, c.useJSON)
		if err != nil {
			delete(th.subs, c)
			th.hub.addSubscriptions(-1)
			return fmt.Errorf("stream: marshal snapshot: %w", err)
		}
		if !th.enqueueTopicDataLocked(ts, outboundFrame{
			class:     frameSnapshot,
			topic:     th.internalTopic,
			frameType: "snapshot",
			data:      raw,
			isText:    c.useJSON,
		}, syncSeq) {
			ts.pending = nil
			ts.pendingBytes = 0
			ts.state = subLive
			return nil
		}
	} else if len(replayEntries) > 0 {
		for _, e := range replayEntries {
			if !th.deliverEntryToSubLocked(ts, e) {
				ts.pending = nil
				ts.pendingBytes = 0
				ts.state = subLive
				return nil
			}
		}
		syncSeq = replayEntries[len(replayEntries)-1].seq
	}

	// Drain any live events buffered while snapshot/DB replay ran, preserving strict gapless order.
	pending := ts.pending
	ts.pending = nil
	ts.pendingBytes = 0
	ts.syncedSeq = syncSeq

	for _, e := range pending {
		if e.seq <= ts.syncedSeq {
			continue
		}
		if e.seq > ts.syncedSeq+1 {
			// Bridge a tiny gap between custom snapshot seq and pending live buffer via the ring.
			bridge, ok := th.ring.ReadAfter(ts.syncedSeq)
			if !ok {
				th.triggerSlowConsumerResyncLocked(ts)
				ts.state = subLive
				return nil
			}
			for _, be := range bridge {
				if be.seq >= e.seq {
					break
				}
				if !th.deliverEntryToSubLocked(ts, be) {
					ts.state = subLive
					return nil
				}
			}
		}
		if !th.deliverEntryToSubLocked(ts, e) {
			break
		}
	}

	// Ensure any events committed before subSyncing (including deltas still in pendingBatch)
	// that are newer than ts.syncedSeq are bridged before entering subLive.
	if !ts.resyncPending && th.lastSeq > ts.syncedSeq {
		bridge, ok := th.ring.ReadAfter(ts.syncedSeq)
		if !ok {
			th.triggerSlowConsumerResyncLocked(ts)
			ts.state = subLive
			return nil
		}
		for _, be := range bridge {
			if !th.deliverEntryToSubLocked(ts, be) {
				break
			}
		}
	}
	ts.state = subLive
	return nil
}

func (th *topicHub) abortSubscribe(c *conn, ts *topicSub) {
	th.mu.Lock()
	removed := false
	if th.subs[c] == ts {
		delete(th.subs, c)
		removed = true
	}
	th.mu.Unlock()
	if removed {
		th.hub.addSubscriptions(-1)
	}
}

func (th *topicHub) readHeadSeqFromDB(ctx context.Context) (int64, error) {
	var headSeq int64
	err := th.hub.cfg.Store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, th.internalTopic).Scan(&headSeq)
		if errors.Is(err, sql.ErrNoRows) {
			headSeq = 0
			return nil
		}
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("stream: read topic_seq for %s: %w", th.internalTopic, err)
	}
	return headSeq, nil
}

func (th *topicHub) loadReplayFromDB(ctx context.Context, fromSeq, nowMs, maxAgeMs int64) (
	entries []*ringEntry, headSeq int64, needSnapshot bool, reason string, err error,
) {
	err = th.hub.cfg.Store.Read(ctx, func(r *store.Reader) error {
		qErr := r.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, th.internalTopic).Scan(&headSeq)
		if errors.Is(qErr, sql.ErrNoRows) {
			headSeq = 0
			needSnapshot = true
			reason = "too_old"
			return nil
		}
		if qErr != nil {
			return qErr
		}
		if fromSeq == headSeq {
			return nil
		}
		if fromSeq > headSeq {
			needSnapshot = true
			reason = "too_old"
			return nil
		}
		if headSeq-fromSeq > th.hub.cfg.MaxReplayEvents {
			needSnapshot = true
			reason = "too_old"
			return nil
		}

		rows, qErr := r.QueryContext(ctx,
			`SELECT seq, type, payload, at FROM event WHERE topic = ? AND seq > ? AND seq <= ? ORDER BY seq ASC`,
			th.internalTopic, fromSeq, headSeq)
		if qErr != nil {
			return qErr
		}
		defer func() { _ = rows.Close() }()

		expectedSeq := fromSeq + 1
		entries = make([]*ringEntry, 0, min(headSeq-fromSeq, 1024))
		for rows.Next() {
			var (
				seq     int64
				typ     string
				payload []byte
				at      int64
			)
			if sErr := rows.Scan(&seq, &typ, &payload, &at); sErr != nil {
				return sErr
			}
			// Compaction / deleted range detection (Master Plan C2).
			if seq != expectedSeq {
				entries = nil
				needSnapshot = true
				reason = "compacted"
				return nil
			}
			// Age limit check on the oldest missed event (Dev Plan §2.4: 24 hours).
			if seq == fromSeq+1 && nowMs-at > maxAgeMs {
				entries = nil
				needSnapshot = true
				reason = "too_old"
				return nil
			}
			ev := DecodeCommittedEvent(th.wireTopic, store.CommittedEvent{
				Topic:   th.internalTopic,
				Seq:     seq,
				Type:    typ,
				Payload: payload,
				At:      at,
			})
			wireBin, mErr := proto.Marshal(&v1.ServerFrame{
				Frame: &v1.ServerFrame_Event{Event: ev},
			})
			if mErr != nil {
				return mErr
			}
			entries = append(entries, &ringEntry{
				seq:       seq,
				at:        at,
				eventType: typ,
				ev:        ev,
				wireBin:   wireBin,
			})
			expectedSeq++
		}
		if rErr := rows.Err(); rErr != nil {
			return rErr
		}
		if expectedSeq != headSeq+1 {
			// Tail rows were deleted/compacted before headSeq.
			entries = nil
			needSnapshot = true
			reason = "compacted"
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, 0, false, "", fmt.Errorf("stream: replay query %s from %d: %w", th.internalTopic, fromSeq, err)
	}
	return entries, headSeq, needSnapshot, reason, nil
}

func (th *topicHub) buildSnapshot(ctx context.Context, sub Subscriber, metadataOnly bool, reason string, headSeq int64) (*v1.Snapshot, error) {
	if err := th.hub.snapSem.Acquire(ctx); err != nil {
		return nil, err
	}
	defer th.hub.snapSem.Release()

	start := time.Now()
	provider := th.hub.snapshotProviderFor(th.kind)
	var (
		snap *v1.Snapshot
		err  error
	)
	if provider != nil {
		snap, err = provider.BuildSnapshot(ctx, SnapshotRequest{
			Topic:         th.wireTopic,
			InternalTopic: th.internalTopic,
			Kind:          th.kind,
			Subscriber:    sub,
			MetadataOnly:  metadataOnly,
			Reason:        reason,
		})
		if err != nil {
			return nil, fmt.Errorf("stream: build snapshot %s: %w", th.wireTopic, err)
		}
	}
	if dm, ok := th.hub.cfg.Metrics.(DetailedMetrics); ok {
		dm.ObserveSnapshot(time.Since(start))
	}
	if snap == nil {
		snap = defaultEmptySnapshot(th.wireTopic, th.kind, headSeq, reason)
	} else {
		snap = proto.Clone(snap).(*v1.Snapshot)
		if snap.Topic == "" {
			snap.Topic = th.wireTopic
		}
		if snap.Reason == "" && reason != "" {
			snap.Reason = reason
		}
		if snap.State == nil {
			fallback := defaultEmptySnapshot(th.wireTopic, th.kind, snap.Seq, snap.Reason)
			snap.State = fallback.State
		}
	}
	if metadataOnly && th.kind == reducers.TopicProject {
		if ps := snap.GetProject(); ps != nil {
			ps.MetadataOnly = true
		}
	}
	return snap, nil
}
