package observability

import "sync"

// RingBuffer is a thread-safe fixed-capacity circular buffer of Sample points.
type RingBuffer struct {
	mu    sync.RWMutex
	buf   []Sample
	head  int // index of next write
	count int
}

// NewRingBuffer allocates a circular buffer of cap slots (defaults to DefaultRingCapacity).
func NewRingBuffer(capacity int) *RingBuffer {
	if capacity <= 0 {
		capacity = DefaultRingCapacity
	}
	return &RingBuffer{
		buf: make([]Sample, capacity),
	}
}

// Push appends s to the ring buffer, overwriting the oldest sample when full.
func (r *RingBuffer) Push(s Sample) {
	cp := cloneSample(s)
	r.mu.Lock()
	r.buf[r.head] = cp
	r.head = (r.head + 1) % len(r.buf)
	if r.count < len(r.buf) {
		r.count++
	}
	r.mu.Unlock()
}

// Len returns the number of samples currently stored.
func (r *RingBuffer) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.count
}

// Query returns copies of all samples with TimestampMs in [fromMs, toMs], oldest first.
func (r *RingBuffer) Query(fromMs, toMs int64) []Sample {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.count == 0 {
		return nil
	}
	start := (r.head - r.count + len(r.buf)) % len(r.buf)
	out := make([]Sample, 0, r.count)
	for i := 0; i < r.count; i++ {
		s := r.buf[(start+i)%len(r.buf)]
		if s.TimestampMs >= fromMs && s.TimestampMs <= toMs {
			out = append(out, cloneSample(s))
		}
	}
	return out
}

func cloneSample(s Sample) Sample {
	cp := s
	if len(s.DiskByFolderBytes) > 0 {
		cp.DiskByFolderBytes = make(map[string]int64, len(s.DiskByFolderBytes))
		for k, v := range s.DiskByFolderBytes {
			cp.DiskByFolderBytes[k] = v
		}
	}
	if len(s.NodeStates) > 0 {
		cp.NodeStates = append([]NodeSnapshot(nil), s.NodeStates...)
	}
	return cp
}
