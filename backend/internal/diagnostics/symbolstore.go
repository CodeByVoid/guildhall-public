package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
)

// MaxSymbolArtifactBytes caps individual local symbol map reads (16 MiB) so symbolication stays
// well within the 8 GB hub memory budget (Master Plan Part 21.4, R18).
const MaxSymbolArtifactBytes int64 = 16 << 20

type symbolKey struct {
	platform string
	build    string
}

// MemorySymbolStore is a thread-safe in-memory SymbolStore for local registration and testing.
type MemorySymbolStore struct {
	mu    sync.RWMutex
	items map[symbolKey][]SymbolArtifact
}

// NewMemorySymbolStore creates an empty in-memory SymbolStore.
func NewMemorySymbolStore() *MemorySymbolStore {
	return &MemorySymbolStore{
		items: make(map[symbolKey][]SymbolArtifact),
	}
}

// Add registers a symbol artifact for (art.Platform, art.Build).
func (m *MemorySymbolStore) Add(art SymbolArtifact) {
	key := symbolKey{
		platform: strings.ToLower(strings.TrimSpace(art.Platform)),
		build:    strings.TrimSpace(art.Build),
	}
	cp := art
	cp.Platform = key.platform
	cp.Build = key.build
	cp.Data = append([]byte(nil), art.Data...)

	m.mu.Lock()
	m.items[key] = append(m.items[key], cp)
	m.mu.Unlock()
}

// LoadSymbols implements SymbolStore.
func (m *MemorySymbolStore) LoadSymbols(_ context.Context, platform, build string) ([]SymbolArtifact, error) {
	key := symbolKey{
		platform: strings.ToLower(strings.TrimSpace(platform)),
		build:    strings.TrimSpace(build),
	}
	m.mu.RLock()
	list := m.items[key]
	out := make([]SymbolArtifact, len(list))
	for i, a := range list {
		cp := a
		cp.Data = append([]byte(nil), a.Data...)
		out[i] = cp
	}
	m.mu.RUnlock()
	return out, nil
}

// DirSymbolStore loads local symbol maps from a directory layout `<root>/<platform>/<build>/`.
// It rejects any path-traversal segments and caps each artifact at MaxSymbolArtifactBytes.
type DirSymbolStore struct {
	root     string
	maxBytes int64
}

// NewDirSymbolStore constructs a local directory-backed SymbolStore rooted at dir.
func NewDirSymbolStore(dir string) (*DirSymbolStore, error) {
	clean := strings.TrimSpace(dir)
	if clean == "" {
		return nil, errors.New("diagnostics: symbol directory root is required")
	}
	return &DirSymbolStore{
		root:     filepath.Clean(clean),
		maxBytes: MaxSymbolArtifactBytes,
	}, nil
}

// LoadSymbols implements SymbolStore by scanning `<root>/<platform>/<build>/`.
func (d *DirSymbolStore) LoadSymbols(ctx context.Context, platform, build string) ([]SymbolArtifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	plat := strings.ToLower(strings.TrimSpace(platform))
	bld := strings.TrimSpace(build)
	if !safePathSegment(plat) || !safePathSegment(bld) {
		return nil, nil
	}
	dir := filepath.Join(d.root, plat, bld)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("diagnostics: read symbol dir %s: %w", dir, err)
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var out []SymbolArtifact
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		format, ok := detectSymbolFormat(entry.Name(), plat)
		if !ok {
			continue
		}
		data, err := readFileCapped(filepath.Join(dir, entry.Name()), d.maxBytes)
		if err != nil {
			return nil, fmt.Errorf("diagnostics: read symbol file %s: %w", entry.Name(), err)
		}
		out = append(out, SymbolArtifact{
			Platform: plat,
			Build:    bld,
			Format:   format,
			Name:     entry.Name(),
			Data:     data,
		})
	}
	return out, nil
}

type blobSymbolRef struct {
	format SymbolFormat
	name   string
	sha256 string
}

// BlobSymbolStore resolves locally stored symbol artifacts from an internal/blob.Store
// registered by (platform, build) (e.g. uploaded by package/release build jobs).
type BlobSymbolStore struct {
	blobs    BlobStore
	maxBytes int64
	mu       sync.RWMutex
	index    map[symbolKey][]blobSymbolRef
}

// NewBlobSymbolStore constructs a BlobStore-backed local SymbolStore.
func NewBlobSymbolStore(blobs BlobStore) (*BlobSymbolStore, error) {
	if blobs == nil {
		return nil, errors.New("diagnostics: blob store is required")
	}
	return &BlobSymbolStore{
		blobs:    blobs,
		maxBytes: MaxSymbolArtifactBytes,
		index:    make(map[symbolKey][]blobSymbolRef),
	}, nil
}

// Register binds a content-addressed blob digest to (platform, build) with format.
func (b *BlobSymbolStore) Register(platform, build string, format SymbolFormat, name, sha256Digest string) error {
	plat, err := NormalizePlatform(platform)
	if err != nil {
		return err
	}
	bld := strings.TrimSpace(build)
	if bld == "" {
		return newInvalidFieldError("build is required", FieldError{Field: "build", Reason: "required", Message: "build is required"})
	}
	digest := strings.ToLower(strings.TrimSpace(sha256Digest))
	if !blob.ValidSHA256(digest) {
		return newInvalidFieldError("invalid symbol blob sha256", FieldError{Field: "blob", Reason: "invalid_sha256", Message: "expected 64-char lowercase hex sha256"})
	}
	key := symbolKey{platform: plat, build: bld}
	b.mu.Lock()
	b.index[key] = append(b.index[key], blobSymbolRef{
		format: format,
		name:   name,
		sha256: digest,
	})
	b.mu.Unlock()
	return nil
}

// LoadSymbols implements SymbolStore by reading registered symbol blobs locally.
func (b *BlobSymbolStore) LoadSymbols(ctx context.Context, platform, build string) ([]SymbolArtifact, error) {
	key := symbolKey{
		platform: strings.ToLower(strings.TrimSpace(platform)),
		build:    strings.TrimSpace(build),
	}
	b.mu.RLock()
	refs := append([]blobSymbolRef(nil), b.index[key]...)
	b.mu.RUnlock()
	if len(refs) == 0 {
		return nil, nil
	}
	out := make([]SymbolArtifact, 0, len(refs))
	for _, ref := range refs {
		f, meta, err := b.blobs.OpenFile(ctx, ref.sha256)
		if err != nil {
			if errors.Is(err, blob.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("diagnostics: open symbol blob %s: %w", ref.sha256, err)
		}
		if meta.Size > b.maxBytes {
			_ = f.Close()
			return nil, fmt.Errorf("diagnostics: symbol blob %s exceeds %d byte cap", ref.sha256, b.maxBytes)
		}
		data, rerr := readLimited(f, b.maxBytes)
		_ = f.Close()
		if rerr != nil {
			return nil, fmt.Errorf("diagnostics: read symbol blob %s: %w", ref.sha256, rerr)
		}
		out = append(out, SymbolArtifact{
			Platform: key.platform,
			Build:    key.build,
			Format:   ref.format,
			Name:     ref.name,
			Data:     data,
		})
	}
	return out, nil
}

// MultiSymbolStore chains multiple local SymbolStore implementations in order.
type MultiSymbolStore struct {
	stores []SymbolStore
}

// NewMultiSymbolStore creates a SymbolStore that aggregates symbols across all non-nil stores.
func NewMultiSymbolStore(stores ...SymbolStore) *MultiSymbolStore {
	nonNil := make([]SymbolStore, 0, len(stores))
	for _, st := range stores {
		if st != nil {
			nonNil = append(nonNil, st)
		}
	}
	return &MultiSymbolStore{stores: nonNil}
}

// LoadSymbols implements SymbolStore.
func (m *MultiSymbolStore) LoadSymbols(ctx context.Context, platform, build string) ([]SymbolArtifact, error) {
	var out []SymbolArtifact
	for _, st := range m.stores {
		arts, err := st.LoadSymbols(ctx, platform, build)
		if err != nil {
			return nil, err
		}
		out = append(out, arts...)
	}
	return out, nil
}

func safePathSegment(s string) bool {
	if s == "" || len(s) > 128 || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, "/\\\x00") || strings.Contains(s, "..") {
		return false
	}
	return true
}

func detectSymbolFormat(filename, platform string) (SymbolFormat, bool) {
	low := strings.ToLower(filename)
	switch {
	case low == "mapping.txt" || strings.HasSuffix(low, ".mapping") || strings.HasSuffix(low, ".proguard.txt") || strings.HasSuffix(low, ".r8.txt"):
		return SymbolFormatProGuard, true
	case strings.HasSuffix(low, ".dsym.json") || strings.HasSuffix(low, ".dsym.txt") || strings.HasSuffix(low, ".dsym.map") || strings.HasSuffix(low, ".dsym"):
		return SymbolFormatDSYM, true
	case strings.HasSuffix(low, ".pdb.json") || strings.HasSuffix(low, ".pdb.txt") || strings.HasSuffix(low, ".pdb.map"):
		return SymbolFormatPDB, true
	case strings.HasSuffix(low, ".js.map") || strings.HasSuffix(low, ".sourcemap.json"):
		return SymbolFormatSourceMap, true
	case strings.HasSuffix(low, ".map"):
		switch platform {
		case PlatformH5:
			return SymbolFormatSourceMap, true
		case PlatformWindows:
			return SymbolFormatPDB, true
		case PlatformAndroid:
			return SymbolFormatProGuard, true
		case PlatformMacOS, PlatformIOS, PlatformIPadOS, PlatformTVOS:
			return SymbolFormatDSYM, true
		}
	}
	return "", false
}

func readFileCapped(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // path is constructed from validated root/platform/build segments
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readLimited(f, maxBytes)
}

func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("artifact exceeds %d byte cap", maxBytes)
	}
	return data, nil
}
