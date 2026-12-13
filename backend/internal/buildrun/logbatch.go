package buildrun

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

const (
	// DefaultLogBatchInterval matches Dev Plan §4.5 and Master Plan C13 (`buildd.log_batch_ms = 200`).
	DefaultLogBatchInterval = 200 * time.Millisecond
	maxBatchChunkBytes      = 32 * 1024
)

// LogSink receives 200 ms batched log chunks in strict gapless sequence order.
type LogSink func(ctx context.Context, chunk buildq.LogChunk) error

// LogBatcher buffers stdout and stderr writes and flushes them in 200 ms batches (or immediately
// on stream switch, chunk threshold, or Close) through a single sender goroutine so sequence
// numbers and byte offsets always arrive in strict monotonic order.
type LogBatcher struct {
	jobID    string
	interval time.Duration
	sink     LogSink

	mu       sync.Mutex
	scrubber *signer.LogScrubber
	stream   string
	buf      []byte
	pending  []buildq.LogChunk
	seq      int64
	offset   int64
	closed   bool
	flushCh  chan struct{}
	doneCh   chan struct{}
}

// NewLogBatcher starts a background flusher ticking every interval (default 200 ms).
func NewLogBatcher(ctx context.Context, jobID string, interval time.Duration, sink LogSink) *LogBatcher {
	if interval <= 0 {
		interval = DefaultLogBatchInterval
	}
	b := &LogBatcher{
		jobID:    jobID,
		interval: interval,
		sink:     sink,
		flushCh:  make(chan struct{}, 1),
		doneCh:   make(chan struct{}),
	}
	go b.loop(ctx)
	return b
}

// SetScrubber attaches an optional signer.LogScrubber for exact secret-fingerprint redaction
// in addition to Layer 3 pattern scrubbing (WP-120, Dev Plan §21.8).
func (b *LogBatcher) SetScrubber(scrubber *signer.LogScrubber) {
	b.mu.Lock()
	b.scrubber = scrubber
	b.mu.Unlock()
}

// Writer returns an io.Writer tagging writes with streamName ("stdout" or "stderr").
func (b *LogBatcher) Writer(streamName string) io.Writer {
	return &streamWriter{b: b, streamName: streamName}
}

type streamWriter struct {
	b          *LogBatcher
	streamName string
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.b.append(w.streamName, p)
	return len(p), nil
}

func (b *LogBatcher) append(streamName string, p []byte) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	needSignal := false
	if len(b.buf) > 0 && b.stream != streamName {
		b.enqueueCurrentLocked()
		needSignal = true
	}
	b.stream = streamName
	b.buf = append(b.buf, p...)
	if len(b.buf) >= maxBatchChunkBytes {
		b.enqueueCurrentLocked()
		needSignal = true
	}
	b.mu.Unlock()

	if needSignal {
		b.signalFlush()
	}
}

func (b *LogBatcher) enqueueCurrentLocked() {
	if len(b.buf) == 0 {
		return
	}
	b.seq++
	off := b.offset
	data := ScrubLogBytes(append([]byte(nil), b.buf...))
	if b.scrubber != nil {
		data = b.scrubber.Scrub(b.jobID, data)
	}
	b.offset += int64(len(data))
	b.buf = b.buf[:0]
	st := b.stream
	if st == "" {
		st = "stdout"
	}
	b.pending = append(b.pending, buildq.LogChunk{
		JobID:  b.jobID,
		Seq:    b.seq,
		Offset: off,
		Stream: st,
		Data:   data,
	})
}

func (b *LogBatcher) signalFlush() {
	select {
	case b.flushCh <- struct{}{}:
	default:
	}
}

func (b *LogBatcher) drain(ctx context.Context, includeCurrent bool) {
	b.mu.Lock()
	if includeCurrent {
		b.enqueueCurrentLocked()
	}
	batch := b.pending
	b.pending = nil
	b.mu.Unlock()

	if b.sink == nil {
		return
	}
	for _, chunk := range batch {
		_ = b.sink(ctx, chunk)
	}
}

func (b *LogBatcher) loop(ctx context.Context) {
	defer close(b.doneCh)
	ticker := time.NewTicker(b.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			b.drain(context.Background(), true)
			return
		case <-b.flushCh:
			b.mu.Lock()
			closed := b.closed
			b.mu.Unlock()
			b.drain(context.Background(), closed)
			if closed {
				return
			}
		case <-ticker.C:
			b.drain(context.Background(), true)
		}
	}
}

// Close flushes all buffered bytes in strict order and waits for the sender goroutine to exit.
func (b *LogBatcher) Close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
	}
	b.mu.Unlock()
	b.signalFlush()
	<-b.doneCh
}
