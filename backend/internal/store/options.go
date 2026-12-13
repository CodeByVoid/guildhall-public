package store

import (
	"errors"
	"fmt"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"log/slog"
	"time"
)

const mib = 1 << 20

// Defaults from Master Plan C9 and Dev Plan §3.4 `store`.
const (
	DefaultReaders        = 8
	DefaultWriteQueue     = 256
	DefaultBatchWindow    = 10 * time.Millisecond
	DefaultBatchMaxEvents = 64
	DefaultBusyAfter      = 2 * time.Second
)

// Metrics receives store write-path observations (Master Plan C9, WP-018).
// Implementations must be safe for concurrent use and return quickly.
type Metrics interface {
	SetQueueLength(n int)
	ObserveTx(duration time.Duration, events int, err error)
	IncBusy()
}

// Options configures Open. Path is required; zero values of the other fields take the defaults above.
type Options struct {
	Path string // database file, e.g. $GH/db/guild.db

	// CacheSizeBytes is the page-cache budget of the whole store: the writer connection gets half,
	// the reader pool shares the other half (ADR 0022). MmapSizeBytes applies to every connection
	// (mapped pages are shared through the OS file cache).
	CacheSizeBytes  int64
	MmapSizeBytes   int64
	TempStoreMemory bool // temp_store=MEMORY, else FILE

	Readers        int
	WriteQueue     int
	BatchWindow    time.Duration
	BatchMaxEvents int
	BusyAfter      time.Duration // a write queued longer than this fails with ErrBusy

	// BackupDir receives a VACUUM INTO copy before migrations run on a non-empty database.
	// Empty disables the copy (tests only; guildd always sets it).
	BackupDir string

	Logger  *slog.Logger
	Metrics Metrics          // optional; nil disables store metrics
	Now     func() time.Time // event timestamps; defaults to time.Now
}

// ProfileSizes are the SQLite sizes of one hub profile.
type ProfileSizes struct {
	CacheSizeBytes  int64
	MmapSizeBytes   int64
	TempStoreMemory bool
}

// SizesForProfile returns the SQLite sizes of a resolved profile (lean, standard or plus). The values
// come from limits (R18), the one caps table; temp_store is memory except on lean (Master Plan C9).
func SizesForProfile(profile string) (ProfileSizes, error) {
	name := limits.Name(profile)
	switch name {
	case limits.Lean, limits.Standard, limits.Plus:
	default:
		return ProfileSizes{}, fmt.Errorf("store: unknown hub profile %q (want lean, standard or plus)", profile)
	}
	c := limits.For(name, limits.DiskNormal)
	return ProfileSizes{
		CacheSizeBytes:  int64(c.SQLiteCacheBytes()), //nolint:gosec // a few hundred MiB
		MmapSizeBytes:   int64(c.SQLiteMmapBytes()),  //nolint:gosec // a few hundred MiB
		TempStoreMemory: name != limits.Lean,
	}, nil
}

// WithSizes returns o with the cache, mmap and temp_store values of s.
func (o Options) WithSizes(s ProfileSizes) Options {
	o.CacheSizeBytes = s.CacheSizeBytes
	o.MmapSizeBytes = s.MmapSizeBytes
	o.TempStoreMemory = s.TempStoreMemory
	return o
}

func (o Options) withDefaults() (Options, error) {
	if o.Path == "" {
		return o, errors.New("store: Options.Path is required")
	}
	if o.CacheSizeBytes <= 0 || o.MmapSizeBytes < 0 {
		return o, errors.New("store: CacheSizeBytes must be > 0 and MmapSizeBytes >= 0 (use WithSizes)")
	}
	if o.Readers <= 0 {
		o.Readers = DefaultReaders
	}
	if o.WriteQueue <= 0 {
		o.WriteQueue = DefaultWriteQueue
	}
	if o.BatchWindow <= 0 {
		o.BatchWindow = DefaultBatchWindow
	}
	if o.BatchMaxEvents <= 0 {
		o.BatchMaxEvents = DefaultBatchMaxEvents
	}
	if o.BusyAfter <= 0 {
		o.BusyAfter = DefaultBusyAfter
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o, nil
}

// writerCacheKiB and readerCacheKiB split the cache budget (PRAGMA cache_size takes -KiB).
func (o Options) writerCacheKiB() int64 { return o.CacheSizeBytes / 2 / 1024 }

func (o Options) readerCacheKiB() int64 {
	kib := o.CacheSizeBytes / 2 / int64(o.Readers) / 1024
	return max(kib, 1024) // never below 1 MiB per reader
}
