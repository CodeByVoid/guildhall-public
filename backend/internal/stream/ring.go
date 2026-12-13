package stream

import (
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// ringEntry is one immutable committed event held in a topic's in-memory replay ring.
// Pre-marshaling wireBin once lets fan-out to N binary subscribers share the serialized frame.
type ringEntry struct {
	seq         int64
	at          int64 // ms UTC
	eventType   string
	ev          *v1.Event
	wireBin     []byte // pre-marshaled ServerFrame{Event: ev} for binary clients
	committedAt time.Time
}

// topicRing is a fixed-capacity circular buffer of committed events for one topic.
// Callers must hold the owning topicHub mutex.
type topicRing struct {
	buf   []*ringEntry
	head  int // index of oldest entry when count > 0
	count int
	cap   int
}

func newTopicRing(capacity int) *topicRing {
	if capacity < 1 {
		capacity = 1
	}
	return &topicRing{
		buf: make([]*ringEntry, capacity),
		cap: capacity,
	}
}

func (r *topicRing) Len() int { return r.count }

func (r *topicRing) Cap() int { return r.cap }

func (r *topicRing) Clear() {
	for i := range r.buf {
		r.buf[i] = nil
	}
	r.head = 0
	r.count = 0
}

func (r *topicRing) OldestSeq() int64 {
	if r.count == 0 {
		return 0
	}
	return r.buf[r.head].seq
}

func (r *topicRing) NewestSeq() int64 {
	if r.count == 0 {
		return 0
	}
	idx := (r.head + r.count - 1) % r.cap
	return r.buf[idx].seq
}

func (r *topicRing) Push(e *ringEntry) {
	if r.cap <= 0 {
		return
	}
	if r.count < r.cap {
		idx := (r.head + r.count) % r.cap
		r.buf[idx] = e
		r.count++
		return
	}
	r.buf[r.head] = e
	r.head = (r.head + 1) % r.cap
}

// Resize changes the ring capacity, retaining up to newCap of the newest entries in seq order.
// Used when the lean memory guard shrinks rings to 200 events on warn and restores them on normal.
func (r *topicRing) Resize(newCap int) {
	if newCap < 1 {
		newCap = 1
	}
	if newCap == r.cap {
		return
	}
	nbuf := make([]*ringEntry, newCap)
	keep := r.count
	if keep > newCap {
		keep = newCap
	}
	skip := r.count - keep
	for i := 0; i < keep; i++ {
		nbuf[i] = r.buf[(r.head+skip+i)%r.cap]
	}
	r.buf = nbuf
	r.head = 0
	r.count = keep
	r.cap = newCap
}

// ReadAfter returns all entries with seq > fromSeq if the ring holds a complete gapless range
// starting at fromSeq+1 through NewestSeq(). If fromSeq is older than OldestSeq()-1 or the ring
// is empty or non-contiguous, ok is false.
func (r *topicRing) ReadAfter(fromSeq int64) (entries []*ringEntry, ok bool) {
	if r.count == 0 {
		return nil, false
	}
	wantFirst := fromSeq + 1
	oldest := r.buf[r.head].seq
	newest := r.NewestSeq()
	if wantFirst > newest {
		return nil, true
	}
	if wantFirst < oldest {
		return nil, false
	}
	offset := int(wantFirst - oldest)
	if offset < 0 || offset >= r.count {
		return nil, false
	}
	first := r.buf[(r.head+offset)%r.cap]
	if first.seq != wantFirst {
		return nil, false
	}
	n := r.count - offset
	out := make([]*ringEntry, n)
	prev := fromSeq
	for i := 0; i < n; i++ {
		e := r.buf[(r.head+offset+i)%r.cap]
		if e.seq != prev+1 {
			return nil, false
		}
		out[i] = e
		prev = e.seq
	}
	return out, true
}
