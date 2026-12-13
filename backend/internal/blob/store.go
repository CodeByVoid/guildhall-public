package blob

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	// DefaultMaxPutBytes is the 100 MiB upload cap for PUT /blob (Master Plan C1).
	DefaultMaxPutBytes int64 = 100 << 20

	// streamBufSize is the 256 KiB streaming copy buffer fixed by Master Plan C1 & C9.
	streamBufSize = 256 * 1024
)

// Retention classes stored in SQLite table `blob.class` (Master Plan 12.5 & C9).
const (
	ClassAttachment  = "attachment"
	ClassLog         = "log"
	ClassArtifact    = "artifact"
	ClassPreview     = "preview"
	ClassDiagnostics = "diagnostics"
	ClassPatch       = "patch"
	ClassSnapshot    = "snapshot"
)

// Sentinel errors returned by Store operations.
var (
	ErrNotFound     = errors.New("blob: not found")
	ErrInvalidHash  = errors.New("blob: invalid sha256")
	ErrTooLarge     = errors.New("blob: size exceeds limit")
	ErrHashMismatch = errors.New("blob: sha256 does not match expected digest")
	ErrInvalidClass = errors.New("blob: invalid retention class")
)

// ValidClass reports whether class is a recognized blob retention class.
func ValidClass(class string) bool {
	switch class {
	case ClassAttachment, ClassLog, ClassArtifact, ClassPreview,
		ClassDiagnostics, ClassPatch, ClassSnapshot:
		return true
	default:
		return false
	}
}

// ValidSHA256 reports whether s is a 64-character lowercase hexadecimal SHA-256 digest.
func ValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

// Meta describes one content-addressed blob row in SQLite table `blob`.
type Meta struct {
	SHA256    string
	Size      int64
	Class     string
	Refs      int64
	CreatedAt int64
	LastRefAt *int64
}

// Config configures a content-addressed blob Store.
type Config struct {
	Root        string           // directory root, typically $GH/blobs
	MaxPutBytes int64            // <= 0 uses DefaultMaxPutBytes (100 MiB)
	Now         func() time.Time // nil uses time.Now
}

// PutOptions customizes a single Put call.
type PutOptions struct {
	Class          string // default ClassAttachment
	ExpectedSHA256 string // optional lowercase 64-hex digest verified against streamed content
	MaxBytes       int64  // optional per-call cap; > 0 may only lower the store cap
}

// Store manages content-addressed files on disk and metadata rows in SQLite table `blob`.
type Store struct {
	db          *store.Store
	root        string
	tmpDir      string
	maxPutBytes int64
	now         func() time.Time
}

// Open initializes a blob Store rooted at cfg.Root and backed by SQLite store db.
func Open(db *store.Store, cfg Config) (*Store, error) {
	if db == nil {
		return nil, errors.New("blob: store is required")
	}
	if strings.TrimSpace(cfg.Root) == "" {
		return nil, errors.New("blob: root directory is required")
	}
	root := filepath.Clean(cfg.Root)
	tmpDir := filepath.Join(root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return nil, fmt.Errorf("blob: create directories under %s: %w", root, err)
	}
	maxBytes := cfg.MaxPutBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPutBytes
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Store{
		db:          db,
		root:        root,
		tmpDir:      tmpDir,
		maxPutBytes: maxBytes,
		now:         now,
	}, nil
}

// MaxPutBytes returns the configured upload size cap in bytes.
func (s *Store) MaxPutBytes() int64 { return s.maxPutBytes }

// Path returns the content-addressed filesystem path <root>/<aa>/<bb>/<sha256> after validating
// that digest is strictly 64 lowercase hex characters (preventing path traversal).
func (s *Store) Path(digest string) (string, error) {
	if !ValidSHA256(digest) {
		return "", ErrInvalidHash
	}
	return filepath.Join(s.root, digest[0:2], digest[2:4], digest), nil
}

// Put streams r into a staging file with a 256 KiB buffer, computes SHA-256 on the fly, enforces
// the upload size limit, fsyncs and atomically renames into <root>/<aa>/<bb>/<sha256>, and
// records the metadata row in SQLite table `blob`.
func (s *Store) Put(ctx context.Context, r io.Reader, opts PutOptions) (Meta, error) {
	if r == nil {
		return Meta{}, errors.New("blob: reader is required")
	}
	class := opts.Class
	if class == "" {
		class = ClassAttachment
	}
	if !ValidClass(class) {
		return Meta{}, fmt.Errorf("%w: %q", ErrInvalidClass, class)
	}
	expected := strings.ToLower(strings.TrimSpace(opts.ExpectedSHA256))
	if expected != "" && !ValidSHA256(expected) {
		return Meta{}, fmt.Errorf("%w: expected digest", ErrInvalidHash)
	}
	limit := s.maxPutBytes
	if opts.MaxBytes > 0 && opts.MaxBytes < limit {
		limit = opts.MaxBytes
	}

	tmpPath := filepath.Join(s.tmpDir, ulid.Make().String())
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return Meta{}, fmt.Errorf("blob: create staging file: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	buf := make([]byte, streamBufSize)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return Meta{}, fmt.Errorf("blob: upload cancelled: %w", err)
		}
		// Read at most one byte past limit so we detect overflow without buffering unbounded data.
		remaining := (limit - total) + 1
		readSlice := buf
		if int64(len(readSlice)) > remaining {
			readSlice = buf[:remaining]
		}
		n, rerr := r.Read(readSlice)
		if n > 0 {
			total += int64(n)
			if total > limit {
				return Meta{}, ErrTooLarge
			}
			chunk := readSlice[:n]
			if _, werr := f.Write(chunk); werr != nil {
				return Meta{}, fmt.Errorf("blob: write staging file: %w", werr)
			}
			_, _ = hasher.Write(chunk)
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return Meta{}, fmt.Errorf("blob: read upload stream: %w", rerr)
		}
	}

	digest := hex.EncodeToString(hasher.Sum(nil))
	if expected != "" && digest != expected {
		return Meta{}, ErrHashMismatch
	}

	if err := f.Sync(); err != nil {
		return Meta{}, fmt.Errorf("blob: fsync staging file: %w", err)
	}
	if err := f.Close(); err != nil {
		f = nil
		return Meta{}, fmt.Errorf("blob: close staging file: %w", err)
	}
	f = nil

	dstPath, err := s.Path(digest)
	if err != nil {
		return Meta{}, err
	}
	dstDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return Meta{}, fmt.Errorf("blob: create shard dir: %w", err)
	}

	// Content-addressed files are immutable: if an identical file already exists, drop the staging copy.
	if info, serr := os.Stat(dstPath); serr == nil && info.Mode().IsRegular() && info.Size() == total {
		// cleanupTmp removes tmpPath on return.
	} else {
		if err := os.Rename(tmpPath, dstPath); err != nil {
			return Meta{}, fmt.Errorf("blob: promote staging file: %w", err)
		}
		cleanupTmp = false
		syncDir(dstDir)
	}

	nowMs := s.now().UTC().UnixMilli()
	var meta Meta
	err = s.db.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO blob (sha256, size, class, refs, created_at, last_ref_at)
			VALUES (?, ?, ?, 0, ?, ?)
			ON CONFLICT(sha256) DO UPDATE SET last_ref_at = excluded.last_ref_at`,
			digest, total, class, nowMs, nowMs); err != nil {
			return fmt.Errorf("blob: upsert metadata %s: %w", digest, err)
		}
		var lastRef sql.NullInt64
		if err := w.QueryRowContext(ctx, `
			SELECT sha256, size, class, refs, created_at, last_ref_at
			FROM blob WHERE sha256 = ?`, digest).
			Scan(&meta.SHA256, &meta.Size, &meta.Class, &meta.Refs, &meta.CreatedAt, &lastRef); err != nil {
			return fmt.Errorf("blob: read back metadata %s: %w", digest, err)
		}
		if lastRef.Valid {
			v := lastRef.Int64
			meta.LastRefAt = &v
		}
		return nil
	})
	if err != nil {
		return Meta{}, err
	}
	return meta, nil
}

// Stat returns the SQLite metadata for digest if both the metadata row and file on disk exist.
func (s *Store) Stat(ctx context.Context, digest string) (Meta, error) {
	dstPath, err := s.Path(digest)
	if err != nil {
		return Meta{}, err
	}
	if _, err := os.Stat(dstPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Meta{}, ErrNotFound
		}
		return Meta{}, fmt.Errorf("blob: stat file %s: %w", digest, err)
	}
	var meta Meta
	var found bool
	err = s.db.Read(ctx, func(rd *store.Reader) error {
		var lastRef sql.NullInt64
		qerr := rd.QueryRowContext(ctx, `
			SELECT sha256, size, class, refs, created_at, last_ref_at
			FROM blob WHERE sha256 = ?`, digest).
			Scan(&meta.SHA256, &meta.Size, &meta.Class, &meta.Refs, &meta.CreatedAt, &lastRef)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("blob: query metadata %s: %w", digest, qerr)
		}
		if lastRef.Valid {
			v := lastRef.Int64
			meta.LastRefAt = &v
		}
		found = true
		return nil
	})
	if err != nil {
		return Meta{}, err
	}
	if !found {
		return Meta{}, ErrNotFound
	}
	return meta, nil
}

// OpenFile opens the immutable blob file for reading alongside its SQLite metadata.
// Callers must close the returned *os.File.
func (s *Store) OpenFile(ctx context.Context, digest string) (*os.File, Meta, error) {
	meta, err := s.Stat(ctx, digest)
	if err != nil {
		return nil, Meta{}, err
	}
	dstPath, err := s.Path(digest)
	if err != nil {
		return nil, Meta{}, err
	}
	f, err := os.Open(dstPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, Meta{}, ErrNotFound
		}
		return nil, Meta{}, fmt.Errorf("blob: open file %s: %w", digest, err)
	}
	return f, meta, nil
}

// AddRef increments the reference count of digest inside an existing store write transaction.
func (s *Store) AddRef(ctx context.Context, w *store.Writer, digest string) error {
	if !ValidSHA256(digest) {
		return ErrInvalidHash
	}
	res, err := w.ExecContext(ctx, `
		UPDATE blob SET refs = refs + 1, last_ref_at = ? WHERE sha256 = ?`,
		s.now().UTC().UnixMilli(), digest)
	if err != nil {
		return fmt.Errorf("blob: add ref %s: %w", digest, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("blob: add ref rows %s: %w", digest, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ReleaseRef decrements the reference count of digest (clamped at 0) inside an existing store write
// transaction.
func (s *Store) ReleaseRef(ctx context.Context, w *store.Writer, digest string) error {
	if !ValidSHA256(digest) {
		return ErrInvalidHash
	}
	res, err := w.ExecContext(ctx, `
		UPDATE blob SET refs = CASE WHEN refs > 0 THEN refs - 1 ELSE 0 END WHERE sha256 = ?`,
		digest)
	if err != nil {
		return fmt.Errorf("blob: release ref %s: %w", digest, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("blob: release ref rows %s: %w", digest, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
