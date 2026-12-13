package buildq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
)

// logStore manages live build job logs (appendable, deduplicated by seq, bounded 64 KiB tail in
// memory, optional disk backing under LogDir) and flushes completed logs into *blob.Store.
type logStore struct {
	logDir      string
	maxMemBytes int

	mu   sync.Mutex
	jobs map[string]*jobLog
}

type jobLog struct {
	mu       sync.Mutex
	jobID    string
	filePath string
	file     *os.File
	mem      []byte // full buffer when file == nil (capped at maxMemBytes)
	tail     []byte // bounded 64 KiB tail (Master Plan C13)
	total    int64
	lastSeq  int64
	sealed   bool
}

func newLogStore(logDir string, maxMemBytes int) (*logStore, error) {
	if logDir != "" {
		if err := os.MkdirAll(logDir, 0o750); err != nil {
			return nil, fmt.Errorf("buildq: create log dir %q: %w", logDir, err)
		}
	}
	if maxMemBytes <= 0 {
		maxMemBytes = 4 << 20
	}
	return &logStore{
		logDir:      logDir,
		maxMemBytes: maxMemBytes,
		jobs:        make(map[string]*jobLog),
	}, nil
}

func (ls *logStore) getOrCreate(jobID string) (*jobLog, error) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if jl, ok := ls.jobs[jobID]; ok {
		return jl, nil
	}
	jl := &jobLog{
		jobID:   jobID,
		lastSeq: -1,
	}
	if ls.logDir != "" {
		p := filepath.Join(ls.logDir, jobID+".log")
		f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o640)
		if err != nil {
			return nil, fmt.Errorf("buildq: open live log %q: %w", p, err)
		}
		jl.filePath = p
		jl.file = f
	}
	ls.jobs[jobID] = jl
	return jl, nil
}

// Append writes chunk to jobID's log. Duplicate sequence numbers (seq <= lastSeq when seq > 0)
// are dropped idempotently per Master Plan C13 ("guildd drops duplicates by (job, seq)").
// Returns (writtenOffset, accepted, err).
func (ls *logStore) Append(jobID string, seq int64, data []byte) (int64, bool, error) {
	jl, err := ls.getOrCreate(jobID)
	if err != nil {
		return 0, false, err
	}
	jl.mu.Lock()
	defer jl.mu.Unlock()

	if seq > 0 && seq <= jl.lastSeq {
		return jl.total, false, nil
	}
	if seq > 0 {
		jl.lastSeq = seq
	}
	if len(data) == 0 {
		return jl.total, true, nil
	}

	offset := jl.total
	if jl.file != nil {
		if _, err := jl.file.Write(data); err != nil {
			return 0, false, fmt.Errorf("buildq: write log %s: %w", jobID, err)
		}
	} else {
		remaining := ls.maxMemBytes - len(jl.mem)
		if remaining > 0 {
			if len(data) <= remaining {
				jl.mem = append(jl.mem, data...)
			} else {
				jl.mem = append(jl.mem, data[:remaining]...)
			}
		}
	}
	jl.total += int64(len(data))

	// Maintain bounded 64 KiB tail in memory (Master Plan C13).
	if len(data) >= DefaultLogTailBytes {
		jl.tail = append(jl.tail[:0], data[len(data)-DefaultLogTailBytes:]...)
	} else {
		jl.tail = append(jl.tail, data...)
		if len(jl.tail) > DefaultLogTailBytes {
			drop := len(jl.tail) - DefaultLogTailBytes
			copy(jl.tail, jl.tail[drop:])
			jl.tail = jl.tail[:DefaultLogTailBytes]
		}
	}

	return offset, true, nil
}

// Tail returns up to the last 64 KiB of log bytes and the byte offset at which the tail starts.
func (ls *logStore) Tail(jobID string) (tail []byte, offset int64, total int64) {
	ls.mu.Lock()
	jl, ok := ls.jobs[jobID]
	ls.mu.Unlock()
	if !ok {
		return nil, 0, 0
	}
	jl.mu.Lock()
	defer jl.mu.Unlock()
	out := append([]byte(nil), jl.tail...)
	startOff := jl.total - int64(len(out))
	if startOff < 0 {
		startOff = 0
	}
	return out, startOff, jl.total
}

// ReadRange reads up to length bytes starting at offset from the live log.
func (ls *logStore) ReadRange(jobID string, offset, length int64) (data []byte, total int64, found bool, err error) {
	ls.mu.Lock()
	jl, ok := ls.jobs[jobID]
	ls.mu.Unlock()
	if !ok {
		return nil, 0, false, nil
	}
	jl.mu.Lock()
	defer jl.mu.Unlock()

	total = jl.total
	if offset < 0 {
		offset = 0
	}
	if offset >= total || length <= 0 {
		return []byte{}, total, true, nil
	}
	want := length
	if offset+want > total {
		want = total - offset
	}
	if jl.file != nil {
		buf := make([]byte, want)
		n, rerr := jl.file.ReadAt(buf, offset)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, total, true, fmt.Errorf("buildq: read live log %s: %w", jobID, rerr)
		}
		return buf[:n], total, true, nil
	}
	if offset >= int64(len(jl.mem)) {
		return []byte{}, total, true, nil
	}
	end := offset + want
	if end > int64(len(jl.mem)) {
		end = int64(len(jl.mem))
	}
	return append([]byte(nil), jl.mem[offset:end]...), total, true, nil
}

// PersistToBlob streams the job's complete log into blobs (ClassLog), closes and removes the
// temporary live log file (via os.Remove on the single file, never os.RemoveAll), and returns
// the stored SHA-256 digest. Returns ("", nil) if no log bytes were written or blobs is nil.
func (ls *logStore) PersistToBlob(ctx context.Context, jobID string, blobs *blob.Store) (string, error) {
	ls.mu.Lock()
	jl, ok := ls.jobs[jobID]
	ls.mu.Unlock()
	if !ok {
		return "", nil
	}

	jl.mu.Lock()
	defer jl.mu.Unlock()
	jl.sealed = true

	if blobs == nil || jl.total == 0 {
		return "", nil
	}

	var reader io.Reader
	var readFile *os.File
	if jl.file != nil {
		if err := jl.file.Sync(); err != nil {
			return "", fmt.Errorf("buildq: sync live log %s: %w", jobID, err)
		}
		var err error
		readFile, err = os.Open(jl.filePath)
		if err != nil {
			return "", fmt.Errorf("buildq: reopen live log %s: %w", jobID, err)
		}
		defer func() { _ = readFile.Close() }()
		reader = readFile
	} else {
		reader = bytes.NewReader(jl.mem)
	}

	meta, err := blobs.Put(ctx, reader, blob.PutOptions{Class: blob.ClassLog})
	if err != nil {
		return "", fmt.Errorf("buildq: persist log blob for %s: %w", jobID, err)
	}

	// Clean up the single temp log file once safely persisted to content-addressed blob storage.
	if jl.file != nil {
		_ = jl.file.Close()
		jl.file = nil
		_ = os.Remove(jl.filePath)
		jl.filePath = ""
	}
	jl.mem = nil
	return meta.SHA256, nil
}

// Close closes any open live log file handles.
func (ls *logStore) Close() error {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	var errs []error
	for _, jl := range ls.jobs {
		jl.mu.Lock()
		if jl.file != nil {
			errs = append(errs, jl.file.Close())
			jl.file = nil
		}
		jl.mu.Unlock()
	}
	return errors.Join(errs...)
}
