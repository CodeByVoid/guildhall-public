package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// DownloadArtifact describes one published build artifact on the hub download page
// (V6 Q39 / R23 Android APK outside Play, V6 R45 Windows signing labels & SmartScreen notice).
type DownloadArtifact struct {
	ID                string `json:"id"`
	AppKey            string `json:"app_key"`
	Version           string `json:"version"`
	BuildNumber       int64  `json:"build_number,omitempty"`
	Platform          string `json:"platform"` // "android" | "windows" | "macos" | "ios" | "tvos"
	Arch              string `json:"arch,omitempty"`
	Channel           string `json:"channel"` // "apk" | "sideload" | "developer-id" | ...
	Filename          string `json:"filename"`
	SHA256            string `json:"sha256"`
	SizeBytes         int64  `json:"size_bytes"`
	BlobSHA256        string `json:"blob_sha256,omitempty"`
	FilePath          string `json:"-"` // never exposed in HTTP JSON
	JobID             string `json:"job_id,omitempty"`
	PublishedBy       string `json:"published_by,omitempty"`
	PublishedAt       int64  `json:"published_at"` // ms UTC
	SigningLabel      string `json:"signing_label,omitempty"`
	SigningLabelEN    string `json:"signing_label_en,omitempty"`
	SigningLabelZH    string `json:"signing_label_zh,omitempty"`
	WindowsProvider   string `json:"windows_provider,omitempty"`
	SmartScreenNoteEN string `json:"smartscreen_note_en,omitempty"`
	SmartScreenNoteZH string `json:"smartscreen_note_zh,omitempty"`
	DownloadURL       string `json:"download_url"`
	ChecksumURL       string `json:"checksum_url"`
}

// PublishDownloadInput supplies a signed APK, MSIX, or desktop artifact to publish to the hub
// download page (`/downloads/<app>/<version>/<filename>`).
type PublishDownloadInput struct {
	AppKey          string
	Version         string
	BuildNumber     int64
	Platform        string // "android" | "windows" | "macos" | "ios" | "tvos"
	Arch            string // optional; inferred from filename when empty (arm64, x64, universal)
	Channel         string // defaults to "apk" for android, "sideload" for windows
	Filename        string
	Data            []byte // optional direct artifact bytes (either Data or SourcePath)
	SourcePath      string // optional local artifact path to stream
	ExpectedSHA256  string // optional SHA-256 digest check
	JobID           string
	PublishedBy     string
	WindowsProvider string // for windows: "none" | "self_signed_test" | "local_pfx"
	SigningLabel    string // optional override
}

// DownloadCatalog stores and serves published hub download artifacts with SHA-256 checksums and
// V6 Windows provider / SmartScreen labels. Uses zero `os.RemoveAll` calls (forbidigo clean).
type DownloadCatalog struct {
	root    string
	baseURL string
	blobs   *blob.Store
	now     func() time.Time

	mu      sync.RWMutex
	entries map[string]DownloadArtifact // key: app/version/filename
}

// NewDownloadCatalog opens or initializes a DownloadCatalog under root (and optional blob.Store).
func NewDownloadCatalog(root, baseURL string, blobs *blob.Store, now func() time.Time) (*DownloadCatalog, error) {
	if now == nil {
		now = time.Now
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "/downloads"
	}
	c := &DownloadCatalog{
		root:    strings.TrimSpace(root),
		baseURL: baseURL,
		blobs:   blobs,
		now:     now,
		entries: make(map[string]DownloadArtifact),
	}
	if c.root != "" {
		if err := os.MkdirAll(filepath.Join(c.root, "files"), 0o750); err != nil {
			return nil, fmt.Errorf("release: create downloads dir %s: %w", c.root, err)
		}
		if err := c.loadLocked(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Publish stores an artifact in the hub download catalog, computing and verifying its SHA-256
// checksum, recording V6 Windows labels & SmartScreen notices when applicable, and persisting
// the catalog atomically.
func (c *DownloadCatalog) Publish(ctx context.Context, in PublishDownloadInput) (DownloadArtifact, error) {
	appKey := strings.TrimSpace(in.AppKey)
	version := strings.TrimSpace(in.Version)
	filename := strings.TrimSpace(in.Filename)
	if err := validateDownloadSegment("app_key", appKey); err != nil {
		return DownloadArtifact{}, err
	}
	if err := validateDownloadSegment("version", version); err != nil {
		return DownloadArtifact{}, err
	}
	if err := validateDownloadSegment("filename", filename); err != nil {
		return DownloadArtifact{}, err
	}

	raw := in.Data
	if len(raw) == 0 && strings.TrimSpace(in.SourcePath) != "" {
		var err error
		raw, err = os.ReadFile(in.SourcePath)
		if err != nil {
			return DownloadArtifact{}, fmt.Errorf("release: read artifact %s: %w", in.SourcePath, err)
		}
	}
	if len(raw) == 0 {
		return DownloadArtifact{}, wrapWireError(ErrInvalidArgument, "artifact bytes or source_path is required", nil)
	}

	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if want := strings.ToLower(strings.TrimSpace(in.ExpectedSHA256)); want != "" && want != digest {
		return DownloadArtifact{}, wrapWireError(ErrInvalidArgument, fmt.Sprintf("artifact sha256 mismatch: got %s, want %s", digest, want), nil)
	}

	var blobDigest, diskPath string
	if c.blobs != nil {
		meta, err := c.blobs.Put(ctx, bytes.NewReader(raw), blob.PutOptions{
			Class:          blob.ClassArtifact,
			ExpectedSHA256: digest,
		})
		if err != nil {
			return DownloadArtifact{}, fmt.Errorf("release: store download blob: %w", err)
		}
		blobDigest = meta.SHA256
	} else if c.root != "" {
		dest := filepath.Join(c.root, "files", digest)
		if err := writeFileAtomic(dest, raw, 0o640); err != nil {
			return DownloadArtifact{}, fmt.Errorf("release: write download file: %w", err)
		}
		diskPath = dest
	}

	platform := strings.ToLower(strings.TrimSpace(in.Platform))
	if platform == "" {
		platform = inferPlatformFromFilename(filename)
	}
	arch := strings.ToLower(strings.TrimSpace(in.Arch))
	if arch == "" {
		arch = inferArchFromFilename(filename, platform)
	}
	channel := strings.TrimSpace(in.Channel)
	if channel == "" {
		switch platform {
		case "android":
			channel = "apk"
		case "windows":
			channel = "sideload"
		default:
			channel = "direct"
		}
	}

	art := DownloadArtifact{
		ID:          "dla_" + ulid.Make().String(),
		AppKey:      appKey,
		Version:     version,
		BuildNumber: in.BuildNumber,
		Platform:    platform,
		Arch:        arch,
		Channel:     channel,
		Filename:    filename,
		SHA256:      digest,
		SizeBytes:   int64(len(raw)),
		BlobSHA256:  blobDigest,
		FilePath:    diskPath,
		JobID:       strings.TrimSpace(in.JobID),
		PublishedBy: strings.TrimSpace(in.PublishedBy),
		PublishedAt: c.now().UTC().UnixMilli(),
		DownloadURL: fmt.Sprintf("%s/%s/%s/%s", c.baseURL, appKey, version, filename),
		ChecksumURL: fmt.Sprintf("%s/%s/%s/%s.sha256", c.baseURL, appKey, version, filename),
	}

	// Apply canonical V6 signing labels & Windows SmartScreen notice (R23, R45).
	switch platform {
	case "windows":
		wp := signer.NormalizeWindowsProvider(in.WindowsProvider)
		if wp == "" {
			wp = signer.WindowsProviderNone
		}
		art.WindowsProvider = wp
		art.SigningLabel = signer.WindowsProviderLabel(wp)
		art.SigningLabelEN, art.SigningLabelZH = signer.WindowsProviderDisplayLabels(wp)
		if wp == signer.WindowsProviderNone || wp == signer.WindowsProviderSelfSignedTest {
			art.SmartScreenNoteEN = signer.WindowsSmartScreenNoteEN
			art.SmartScreenNoteZH = signer.WindowsSmartScreenNoteZH
		}
	case "android":
		art.SigningLabel = "signed"
		art.SigningLabelEN = "Signed APK"
		art.SigningLabelZH = "已签名 APK"
	default:
		if strings.TrimSpace(in.SigningLabel) != "" {
			art.SigningLabel = strings.TrimSpace(in.SigningLabel)
		} else {
			art.SigningLabel = "signed"
			art.SigningLabelEN = "Signed"
			art.SigningLabelZH = "已签名"
		}
	}
	if strings.TrimSpace(in.SigningLabel) != "" && platform != "windows" {
		art.SigningLabel = strings.TrimSpace(in.SigningLabel)
	}

	key := downloadKey(appKey, version, filename)
	c.mu.Lock()
	c.entries[key] = art
	err := c.saveLocked()
	c.mu.Unlock()
	if err != nil {
		return DownloadArtifact{}, err
	}
	return art, nil
}

// List returns all published artifacts, optionally filtered by appKey and version, sorted newest first.
func (c *DownloadCatalog) List(appKey, version string) []DownloadArtifact {
	c.mu.RLock()
	defer c.mu.RUnlock()

	appKey = strings.TrimSpace(appKey)
	version = strings.TrimSpace(version)
	out := make([]DownloadArtifact, 0, len(c.entries))
	for _, a := range c.entries {
		if appKey != "" && a.AppKey != appKey {
			continue
		}
		if version != "" && a.Version != version {
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PublishedAt != out[j].PublishedAt {
			return out[i].PublishedAt > out[j].PublishedAt
		}
		return out[i].DownloadURL < out[j].DownloadURL
	})
	return out
}

// Get retrieves one published artifact entry by (appKey, version, filename).
func (c *DownloadCatalog) Get(appKey, version, filename string) (DownloadArtifact, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	art, ok := c.entries[downloadKey(appKey, version, filename)]
	return art, ok
}

// OpenArtifact opens a read-only stream for the artifact bytes.
func (c *DownloadCatalog) OpenArtifact(ctx context.Context, art DownloadArtifact) (io.ReadCloser, error) {
	if art.BlobSHA256 != "" && c.blobs != nil {
		rc, _, err := c.blobs.OpenFile(ctx, art.BlobSHA256)
		return rc, err
	}
	if art.FilePath != "" {
		return os.Open(art.FilePath)
	}
	if c.root != "" && blob.ValidSHA256(art.SHA256) {
		return os.Open(filepath.Join(c.root, "files", art.SHA256))
	}
	return nil, ErrNotFound
}

// Handler returns an http.Handler serving the hub download page under `/downloads/...`:
//   - GET /downloads/ -> HTML index (or JSON when Accept: application/json or ?format=json)
//   - GET /downloads/<app>/<version>/ -> version listing with SHA-256 & SmartScreen notice
//   - GET /downloads/<app>/<version>/<file> -> artifact binary with X-Checksum-SHA256
//   - GET /downloads/<app>/<version>/<file>.sha256 -> `<sha256>  <file>\n`
func (c *DownloadCatalog) Handler() http.Handler {
	return http.HandlerFunc(c.serveHTTP)
}

func (c *DownloadCatalog) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rel := strings.TrimPrefix(r.URL.Path, c.baseURL)
	rel = strings.Trim(rel, "/")
	if rel == "" {
		c.serveIndex(w, r, "", "")
		return
	}
	parts := strings.Split(rel, "/")
	for _, seg := range parts {
		if err := validateDownloadSegment("path", seg); err != nil {
			http.Error(w, "invalid download path", http.StatusBadRequest)
			return
		}
	}

	switch len(parts) {
	case 1:
		c.serveIndex(w, r, parts[0], "")
	case 2:
		c.serveIndex(w, r, parts[0], parts[1])
	case 3:
		appKey, version, file := parts[0], parts[1], parts[2]
		if strings.HasSuffix(file, ".sha256") {
			orig := strings.TrimSuffix(file, ".sha256")
			art, ok := c.Get(appKey, version, orig)
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("X-Checksum-SHA256", art.SHA256)
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprintf(w, "%s  %s\n", art.SHA256, art.Filename)
			}
			return
		}
		art, ok := c.Get(appKey, version, file)
		if !ok {
			http.NotFound(w, r)
			return
		}
		rc, err := c.OpenArtifact(r.Context(), art)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer func() { _ = rc.Close() }()

		w.Header().Set("Content-Type", contentTypeForArtifact(art.Filename))
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", art.Filename))
		w.Header().Set("X-Checksum-SHA256", art.SHA256)
		if art.SigningLabel != "" {
			w.Header().Set("X-GuildHall-Signing-Label", art.SigningLabel)
		}
		if art.WindowsProvider != "" {
			w.Header().Set("X-GuildHall-Windows-Provider", art.WindowsProvider)
		}
		if r.Method == http.MethodGet {
			_, _ = io.Copy(w, rc)
		}
	default:
		http.NotFound(w, r)
	}
}

func (c *DownloadCatalog) serveIndex(w http.ResponseWriter, r *http.Request, appKey, version string) {
	items := c.List(appKey, version)
	wantJSON := strings.EqualFold(r.URL.Query().Get("format"), "json") ||
		strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json")
	if wantJSON {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"app_key":   appKey,
			"version":   version,
			"artifacts": items,
		})
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, renderDownloadsPage(c.baseURL, appKey, version, items, r.Header.Get("Accept-Language")))
	}
}

func (c *DownloadCatalog) catalogPath() string {
	return filepath.Join(c.root, "catalog.json")
}

func (c *DownloadCatalog) loadLocked() error {
	raw, err := os.ReadFile(c.catalogPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("release: read downloads catalog: %w", err)
	}
	var list []DownloadArtifact
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("release: parse downloads catalog: %w", err)
	}
	for _, art := range list {
		if art.BlobSHA256 == "" && c.root != "" && blob.ValidSHA256(art.SHA256) {
			art.FilePath = filepath.Join(c.root, "files", art.SHA256)
		}
		c.entries[downloadKey(art.AppKey, art.Version, art.Filename)] = art
	}
	return nil
}

func (c *DownloadCatalog) saveLocked() error {
	if c.root == "" {
		return nil
	}
	list := make([]DownloadArtifact, 0, len(c.entries))
	for _, art := range c.entries {
		list = append(list, art)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].DownloadURL < list[j].DownloadURL })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return fmt.Errorf("release: marshal downloads catalog: %w", err)
	}
	return writeFileAtomic(c.catalogPath(), raw, 0o640)
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func validateDownloadSegment(field, seg string) error {
	if seg == "" || seg == "." || seg == ".." {
		return wrapWireError(ErrInvalidArgument, fmt.Sprintf("invalid %s %q", field, seg), nil)
	}
	if strings.ContainsAny(seg, `/\:`+"\x00") || strings.Contains(seg, "..") {
		return wrapWireError(ErrInvalidArgument, fmt.Sprintf("unsafe %s %q", field, seg), nil)
	}
	return nil
}

func downloadKey(appKey, version, filename string) string {
	return strings.TrimSpace(appKey) + "/" + strings.TrimSpace(version) + "/" + strings.TrimSpace(filename)
}

func inferPlatformFromFilename(name string) string {
	low := strings.ToLower(name)
	switch {
	case strings.HasSuffix(low, ".apk"), strings.HasSuffix(low, ".aab"):
		return "android"
	case strings.HasSuffix(low, ".msix"), strings.HasSuffix(low, ".msixbundle"), strings.HasSuffix(low, ".exe"), strings.HasSuffix(low, ".msi"):
		return "windows"
	case strings.HasSuffix(low, ".dmg"), strings.HasSuffix(low, ".pkg"):
		return "macos"
	case strings.HasSuffix(low, ".ipa"):
		return "ios"
	default:
		return "generic"
	}
}

func inferArchFromFilename(name, platform string) string {
	low := strings.ToLower(name)
	switch {
	case strings.Contains(low, "universal"):
		return "universal"
	case strings.Contains(low, "arm64"), strings.Contains(low, "aarch64"):
		return "arm64"
	case strings.Contains(low, "x86_64"), strings.Contains(low, "amd64"), strings.Contains(low, "x64"):
		return "x64"
	case platform == "ios" || platform == "tvos":
		return "arm64"
	default:
		return ""
	}
}

func contentTypeForArtifact(name string) string {
	low := strings.ToLower(name)
	switch {
	case strings.HasSuffix(low, ".apk"):
		return "application/vnd.android.package-archive"
	case strings.HasSuffix(low, ".msix"), strings.HasSuffix(low, ".msixbundle"):
		return "application/msix"
	case strings.HasSuffix(low, ".dmg"):
		return "application/x-apple-diskimage"
	case strings.HasSuffix(low, ".pkg"):
		return "application/octet-stream"
	case strings.HasSuffix(low, ".zip"):
		return "application/zip"
	default:
		return "application/octet-stream"
	}
}
