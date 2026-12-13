package webapp

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

const (
	// DefaultMountPrefix is the canonical HTTP mount path for the embedded H5 SPA (Dev Plan §11.8).
	DefaultMountPrefix = "/app"

	defaultImmutablePrefix = "_app/immutable/"
	defaultIndexFile       = "index.html"

	cacheControlImmutable = "public, max-age=31536000, immutable"
	cacheControlIndex     = "no-cache"
	cacheControlStatic    = "public, max-age=300"
)

// Options configures the static SPA HTTP handler created by NewHandler.
type Options struct {
	// MountPrefix is the URL prefix where the handler is mounted (default "/app").
	// Set StripMountPrefix=false via NewRootHandler when already mounted behind http.StripPrefix.
	MountPrefix string

	// ImmutablePrefix is the relative path prefix for content-hashed immutable assets
	// (default "_app/immutable/").
	ImmutablePrefix string

	// IndexFile is the SPA entry HTML filename (default "index.html").
	IndexFile string
}

// Handler returns an http.Handler serving the compile-time embedded H5 web assets at /app/
// with SPA index.html fallback, immutable caching for hashed assets, no-cache for index.html,
// source-map blocking, and strict path-traversal rejection.
func Handler() http.Handler {
	return NewHandler(EmbeddedFS(), Options{MountPrefix: DefaultMountPrefix})
}

// NewHandler returns an http.Handler serving assets from an arbitrary fs.FS (embedded or os.DirFS)
// mounted at opts.MountPrefix (defaulting to "/app").
func NewHandler(assets fs.FS, opts Options) http.Handler {
	prefix := normalizeMountPrefix(opts.MountPrefix)
	if prefix == "" {
		prefix = DefaultMountPrefix
	}
	return newHandler(assets, prefix, opts.ImmutablePrefix, opts.IndexFile)
}

// NewRootHandler returns an http.Handler serving assets from an fs.FS at root "/" (for use
// behind http.StripPrefix("/app", ...)).
func NewRootHandler(assets fs.FS) http.Handler {
	return newHandler(assets, "", defaultImmutablePrefix, defaultIndexFile)
}

func newHandler(assets fs.FS, mountPrefix, immutablePrefix, indexFile string) http.Handler {
	if immutablePrefix == "" {
		immutablePrefix = defaultImmutablePrefix
	}
	if !strings.HasSuffix(immutablePrefix, "/") {
		immutablePrefix += "/"
	}
	if indexFile == "" {
		indexFile = defaultIndexFile
	}
	return &spaHandler{
		assets:          assets,
		mountPrefix:     mountPrefix,
		immutablePrefix: immutablePrefix,
		indexFile:       indexFile,
	}
}

type spaHandler struct {
	assets          fs.FS
	mountPrefix     string
	immutablePrefix string
	indexFile       string
}

func (h *spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	// Reject any path-traversal sequence BEFORE stripping mount prefix or cleaning paths.
	if hasUnsafePath(r.URL.Path) || hasUnsafeRawPath(r.URL.RawPath) || hasUnsafeRawPath(r.URL.EscapedPath()) {
		http.NotFound(w, r)
		return
	}

	reqPath := r.URL.Path
	if h.mountPrefix != "" {
		if reqPath == h.mountPrefix {
			target := h.mountPrefix + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusPermanentRedirect)
			return
		}
		if !strings.HasPrefix(reqPath, h.mountPrefix+"/") {
			http.NotFound(w, r)
			return
		}
		reqPath = strings.TrimPrefix(reqPath, h.mountPrefix)
	}

	rel := strings.TrimPrefix(reqPath, "/")
	if rel == "" || rel == h.indexFile {
		h.serveIndex(w, r)
		return
	}

	// Never serve source maps to clients (Dev Plan §11.12).
	if strings.HasSuffix(strings.ToLower(rel), ".map") {
		http.NotFound(w, r)
		return
	}

	// Reject non-canonical fs.FS paths (including trailing-slash lookups that could be traversal).
	cleanRel := strings.TrimSuffix(rel, "/")
	if !fs.ValidPath(cleanRel) {
		http.NotFound(w, r)
		return
	}

	if served, err := h.tryServeFile(w, r, cleanRel); err == nil && served {
		return
	}

	// Missing static asset files (under _app/ or with a known static extension) MUST 404,
	// never silently return index.html.
	if isStaticAssetPath(cleanRel) {
		http.NotFound(w, r)
		return
	}

	// All other routes are SvelteKit client-side SPA routes (e.g. /app/threads/thr_1?seq=42,
	// /app/admin/hub, /app/setup) and fall back to index.html with no-cache.
	h.serveIndex(w, r)
}

func (h *spaHandler) tryServeFile(w http.ResponseWriter, r *http.Request, rel string) (bool, error) {
	f, err := h.assets.Open(rel)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return false, errors.New("not a regular file")
	}

	h.writeCommonHeaders(w, rel)
	if strings.HasPrefix(rel, h.immutablePrefix) {
		w.Header().Set("Cache-Control", cacheControlImmutable)
	} else if rel == h.indexFile {
		w.Header().Set("Cache-Control", cacheControlIndex)
	} else {
		w.Header().Set("Cache-Control", cacheControlStatic)
	}

	serveFSFile(w, r, rel, info.ModTime(), f)
	return true, nil
}

func (h *spaHandler) serveIndex(w http.ResponseWriter, r *http.Request) {
	f, err := h.assets.Open(h.indexFile)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	h.writeCommonHeaders(w, h.indexFile)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", cacheControlIndex)
	serveFSFile(w, r, h.indexFile, info.ModTime(), f)
}

func (h *spaHandler) writeCommonHeaders(w http.ResponseWriter, rel string) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	if ct := mime.TypeByExtension(path.Ext(rel)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
}

func serveFSFile(w http.ResponseWriter, r *http.Request, name string, modTime time.Time, f fs.File) {
	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, name, modTime, rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	http.ServeContent(w, r, name, modTime, bytes.NewReader(data))
}

func normalizeMountPrefix(prefix string) string {
	p := strings.TrimSpace(prefix)
	if p == "" || p == "/" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimRight(p, "/")
}

func hasUnsafePath(p string) bool {
	if strings.ContainsRune(p, '\x00') || strings.ContainsRune(p, '\\') {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return true
		}
	}
	return false
}

func hasUnsafeRawPath(raw string) bool {
	if raw == "" {
		return false
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%00") ||
		strings.Contains(lower, "%5c") ||
		strings.Contains(lower, "\\") ||
		strings.Contains(lower, "%2e%2e") ||
		strings.Contains(lower, "..%2f") ||
		strings.Contains(lower, "%2f..") ||
		strings.Contains(lower, ".%2e") ||
		strings.Contains(lower, "%2e.") {
		return true
	}
	for _, seg := range strings.Split(lower, "/") {
		if seg == ".." || seg == "." || seg == "%2e" {
			return true
		}
	}
	return false
}

var staticAssetExts = map[string]bool{
	".js":    true,
	".mjs":   true,
	".cjs":   true,
	".css":   true,
	".map":   true,
	".png":   true,
	".jpg":   true,
	".jpeg":  true,
	".gif":   true,
	".svg":   true,
	".ico":   true,
	".webp":  true,
	".woff":  true,
	".woff2": true,
	".ttf":   true,
	".otf":   true,
	".wasm":  true,
	".json":  true,
	".txt":   true,
	".xml":   true,
}

func isStaticAssetPath(rel string) bool {
	if strings.HasPrefix(rel, "_app/") || rel == "_app" {
		return true
	}
	ext := strings.ToLower(path.Ext(rel))
	return staticAssetExts[ext]
}
