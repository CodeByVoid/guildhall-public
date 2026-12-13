package stream

import (
	"sync"
	"time"
)

type frameClass uint8

const (
	frameData      frameClass = iota // Event, Batch (counts against StreamSendBufferBytes; overflow triggers topic Resync)
	frameSnapshot                    // Snapshot (counts against StreamSendBufferBytes; allowed when queue is empty)
	frameEphemeral                   // PresenceUpdate, TypingUpdate (best-effort; dropped silently on overflow)
	frameControl                     // Welcome, Resync, HubStatus, StreamError, Pong (uses separate 16 KiB control allowance)
)

type outboundFrame struct {
	class       frameClass
	topic       string // internal topic for per-topic drop on overflow (empty for connection-wide control frames)
	frameType   string // metric label for guildhall_stream_frames_total{type}
	data        []byte // serialized protobuf or protojson bytes
	isText      bool   // true for protojson text frames, false for binary protobuf
	committedAt time.Time
}

// sendQueue is a per-connection byte-bounded outbound queue implementing Master Plan C2 & 5.5
// back-pressure:
//   - Data/snapshot/ephemeral frames share dataCap (= limits.Caps.StreamSendBufferBytes()).
//   - Control frames use a separate ctrlCap (default 16 KiB) so Resync/Pong/Error bypass data full.
//   - When a data frame for topic T does not fit, every queued data frame for topic T is dropped,
//     a Resync{topic, reason: "slow_consumer"} is enqueued on the control allowance, and if more
//     than slowResyncLimit (3) resyncs occur within slowResyncWindow (60 s), overflow signals
//     close code 4008 (CloseSlowConsumer).
type sendQueue struct {
	mu               sync.Mutex
	items            []outboundFrame
	dataBytes        int
	ctrlBytes        int
	dataCap          int
	ctrlCap          int
	maxDataObserved  int
	closed           bool
	slowResyncLimit  int
	slowResyncWindow time.Duration
	resyncTimes      []time.Time

	notify chan struct{}
	done   chan struct{}
}

func newSendQueue(dataCap, ctrlCap, slowResyncLimit int, slowResyncWindow time.Duration) *sendQueue {
	if dataCap < 1024 {
		dataCap = 1024
	}
	if ctrlCap < 1024 {
		ctrlCap = DefaultControlBufferBytes
	}
	return &sendQueue{
		dataCap:          dataCap,
		ctrlCap:          ctrlCap,
		slowResyncLimit:  slowResyncLimit,
		slowResyncWindow: slowResyncWindow,
		notify:           make(chan struct{}, 1),
		done:             make(chan struct{}),
	}
}

type enqueueOutcome uint8

const (
	enqueueOK enqueueOutcome = iota
	enqueueClosed
	enqueueDroppedEphemeral
	enqueueTopicOverflow // caller should mark topic resyncPending and enqueue slow_consumer Resync
	enqueueCtrlOverflow  // control allowance exhausted (connection dead/stalled -> close 4008)
)

// Enqueue appends f without blocking.
func (q *sendQueue) Enqueue(f outboundFrame) (outcome enqueueOutcome, depthBytes int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return enqueueClosed, q.dataBytes + q.ctrlBytes
	}
	size := len(f.data)
	switch f.class {
	case frameControl:
		if q.ctrlBytes+size > q.ctrlCap && q.ctrlBytes > 0 {
			return enqueueCtrlOverflow, q.dataBytes + q.ctrlBytes
		}
		q.items = append(q.items, f)
		q.ctrlBytes += size
		q.signalLocked()
		return enqueueOK, q.dataBytes + q.ctrlBytes

	case frameEphemeral:
		if q.dataBytes+size > q.dataCap {
			return enqueueDroppedEphemeral, q.dataBytes + q.ctrlBytes
		}
		q.items = append(q.items, f)
		q.dataBytes += size
		if q.dataBytes > q.maxDataObserved {
			q.maxDataObserved = q.dataBytes
		}
		q.signalLocked()
		return enqueueOK, q.dataBytes + q.ctrlBytes

	case frameSnapshot:
		// Allow a single large snapshot if queue is empty so a big topic never loops forever.
		if q.dataBytes > 0 && q.dataBytes+size > q.dataCap {
			q.dropTopicLocked(f.topic)
			return enqueueTopicOverflow, q.dataBytes + q.ctrlBytes
		}
		q.items = append(q.items, f)
		q.dataBytes += size
		if q.dataBytes > q.maxDataObserved {
			q.maxDataObserved = q.dataBytes
		}
		q.signalLocked()
		return enqueueOK, q.dataBytes + q.ctrlBytes

	default: // frameData
		if q.dataBytes+size > q.dataCap {
			q.dropTopicLocked(f.topic)
			return enqueueTopicOverflow, q.dataBytes + q.ctrlBytes
		}
		q.items = append(q.items, f)
		q.dataBytes += size
		if q.dataBytes > q.maxDataObserved {
			q.maxDataObserved = q.dataBytes
		}
		q.signalLocked()
		return enqueueOK, q.dataBytes + q.ctrlBytes
	}
}

// DropTopic removes all queued non-control frames belonging to internalTopic.
func (q *sendQueue) DropTopic(internalTopic string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropTopicLocked(internalTopic)
}

func (q *sendQueue) dropTopicLocked(internalTopic string) int {
	if internalTopic == "" || len(q.items) == 0 {
		return 0
	}
	dropped := 0
	kept := q.items[:0]
	for _, it := range q.items {
		if it.class != frameControl && it.topic == internalTopic {
			q.dataBytes -= len(it.data)
			dropped++
			continue
		}
		kept = append(kept, it)
	}
	// Clear trailing references for GC.
	for i := len(kept); i < len(q.items); i++ {
		q.items[i] = outboundFrame{}
	}
	q.items = kept
	if q.dataBytes < 0 {
		q.dataBytes = 0
	}
	return dropped
}

// RecordSlowResync records a slow-consumer resync at now and reports whether the connection has
// exceeded slowResyncLimit (default 3) resyncs within slowResyncWindow (default 60 s).
func (q *sendQueue) RecordSlowResync(now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	cutoff := now.Add(-q.slowResyncWindow)
	kept := q.resyncTimes[:0]
	for _, ts := range q.resyncTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	q.resyncTimes = kept
	return len(q.resyncTimes) > q.slowResyncLimit
}

// Pop removes and returns the next queued frame, or (zero, false) if empty.
func (q *sendQueue) Pop() (outboundFrame, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return outboundFrame{}, false
	}
	f := q.items[0]
	q.items[0] = outboundFrame{}
	q.items = q.items[1:]
	if len(q.items) == 0 {
		q.items = q.items[:0]
	}
	if f.class == frameControl {
		q.ctrlBytes -= len(f.data)
		if q.ctrlBytes < 0 {
			q.ctrlBytes = 0
		}
	} else {
		q.dataBytes -= len(f.data)
		if q.dataBytes < 0 {
			q.dataBytes = 0
		}
	}
	return f, true
}

func (q *sendQueue) DepthBytes() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dataBytes + q.ctrlBytes
}

func (q *sendQueue) MaxDataObserved() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.maxDataObserved
}

func (q *sendQueue) signalLocked() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// Close closes the queue, unblocking any waiting writer.
func (q *sendQueue) Close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.done)
	}
	q.mu.Unlock()
}
