package webapp_test

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/CodeByVoid/guildhall/backend/webapp"
)

func TestEmbeddedHandlerServesIndexAndSPAFallback(t *testing.T) {
	t.Parallel()

	h := webapp.Handler()

	// 1. Bare /app redirects permanently to /app/ preserving query string for P21 deep links.
	req := httptest.NewRequest(http.MethodGet, "/app?thread=thr_1&seq=42", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("GET /app: want %d, got %d", http.StatusPermanentRedirect, rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/app/?thread=thr_1&seq=42" {
		t.Fatalf("GET /app redirect location: want /app/?thread=thr_1&seq=42, got %q", loc)
	}

	// 2. /app/ serves embedded index.html with no-cache.
	req = httptest.NewRequest(http.MethodGet, "/app/", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app/: want 200, got %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("GET /app/ Cache-Control: want no-cache, got %q", cc)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET /app/ Content-Type: want text/html*, got %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "Guild Hall") {
		t.Fatalf("GET /app/ body missing Guild Hall title: %q", rec.Body.String())
	}

	// 3. SPA client routes fall back to index.html with no-cache.
	for _, route := range []string{
		"/app/threads/thr_1?seq=42",
		"/app/runs/run_7",
		"/app/builds/job_9",
		"/app/admin/hub?tab=health&alert=alrt_1",
		"/app/admin/people?tab=signing",
		"/app/admin/audit",
		"/app/setup",
	} {
		req = httptest.NewRequest(http.MethodGet, route, nil)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: want 200 SPA fallback, got %d", route, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("GET %s Cache-Control: want no-cache, got %q", route, cc)
		}
		if !strings.Contains(rec.Body.String(), "Guild Hall") {
			t.Fatalf("GET %s body did not serve index.html", route)
		}
	}
}

func TestSyntheticAssetsCachingSecurityAndTraversal(t *testing.T) {
	t.Parallel()

	mockFS := fstest.MapFS{
		"index.html": {
			Data: []byte("<!doctype html><title>Guild Hall SPA</title>"),
		},
		"_app/immutable/entry/start.abc123.js": {
			Data: []byte("console.log('guildhall');"),
		},
		"_app/immutable/assets/app.def456.css": {
			Data: []byte("body { margin: 0; }"),
		},
		"_app/immutable/entry/start.abc123.js.map": {
			Data: []byte(`{"version":3}`),
		},
		"favicon.svg": {
			Data: []byte("<svg></svg>"),
		},
	}

	h := webapp.NewHandler(mockFS, webapp.Options{})

	// 1. Hashed immutable JS asset gets immutable Cache-Control.
	req := httptest.NewRequest(http.MethodGet, "/app/_app/immutable/entry/start.abc123.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("immutable JS: want 200, got %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("immutable JS Cache-Control: want immutable, got %q", cc)
	}
	if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("X-Content-Type-Options: want nosniff, got %q", nosniff)
	}

	// 2. Hashed immutable CSS asset gets immutable Cache-Control and text/css.
	req = httptest.NewRequest(http.MethodGet, "/app/_app/immutable/assets/app.def456.css", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("immutable CSS: want 200, got %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("immutable CSS Cache-Control: want immutable, got %q", cc)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Fatalf("immutable CSS Content-Type: want text/css*, got %q", ct)
	}

	// 3. Source maps (.map) are NEVER served (Dev Plan §11.12).
	req = httptest.NewRequest(http.MethodGet, "/app/_app/immutable/entry/start.abc123.js.map", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("source map must return 404, got %d", rec.Code)
	}

	// 4. Missing static asset under _app/ returns 404, never SPA index.html.
	req = httptest.NewRequest(http.MethodGet, "/app/_app/immutable/missing.js", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing static JS must return 404, got %d", rec.Code)
	}

	// 5. Strict path-traversal rejection (always 404, never escapes FS or serves index.html).
	traversalPaths := []string{
		"/app/../go.mod",
		"/app/../../etc/passwd",
		"/app/%2e%2e/go.mod",
		"/app/threads/../../etc/passwd",
		"/app/..%2fgo.mod",
		"/app/_app/..%5cindex.html",
		"/app/a%00b",
		"/outside/index.html",
	}
	for _, bad := range traversalPaths {
		req = httptest.NewRequest(http.MethodGet, "http://hub.local"+bad, nil)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("traversal path %q: want 404, got %d (body=%q)", bad, rec.Code, rec.Body.String())
		}
	}

	// 6. HEAD succeeds on index.html and POST returns 405 Method Not Allowed.
	req = httptest.NewRequest(http.MethodHead, "/app/threads/thr_1?seq=42", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD SPA route: want 200, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/app/", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /app/: want 405, got %d", rec.Code)
	}

	// 7. NewRootHandler works cleanly when mounted behind http.StripPrefix("/app", ...).
	stripped := http.StripPrefix("/app", webapp.NewRootHandler(mockFS))
	req = httptest.NewRequest(http.MethodGet, "/app/admin/hub?tab=health", nil)
	rec = httptest.NewRecorder()
	stripped.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Guild Hall SPA") {
		t.Fatalf("StripPrefix NewRootHandler failed: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestDirFSAndRealWebBuildServing(t *testing.T) {
	t.Parallel()

	// Always exercise os.DirFS against a realistic on-disk SvelteKit layout (never skips on fresh Go-only CI).
	tmpDir := t.TempDir()
	entryDir := filepath.Join(tmpDir, "_app", "immutable", "entry")
	if err := os.MkdirAll(entryDir, 0o755); err != nil {
		t.Fatalf("mkdir temp bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "index.html"), []byte("<!doctype html><html><title>Guild Hall</title></html>"), 0o600); err != nil {
		t.Fatalf("write temp index.html: %v", err)
	}
	if err := os.WriteFile(filepath.Join(entryDir, "app.hash123.js"), []byte("export const ok = true;\n"), 0o600); err != nil {
		t.Fatalf("write temp immutable js: %v", err)
	}

	verifyDir := func(t *testing.T, label, dir string) {
		t.Helper()
		dirFS := os.DirFS(dir)
		h := webapp.NewHandler(dirFS, webapp.Options{})

		for _, p := range []string{"/app/", "/app/threads/thr_1?seq=42", "/app/admin/hub?tab=health&alert=a1"} {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s GET %s: want 200, got %d", label, p, rec.Code)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
				t.Fatalf("%s GET %s Cache-Control: want no-cache, got %q", label, p, cc)
			}
			if !strings.Contains(rec.Body.String(), "<html") {
				t.Fatalf("%s GET %s did not return HTML", label, p)
			}
		}

		var immutableJS string
		err := fs.WalkDir(dirFS, "_app/immutable", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !d.IsDir() && strings.HasSuffix(p, ".js") && immutableJS == "" {
				immutableJS = p
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s walk _app/immutable: %v", label, err)
		}
		if immutableJS == "" {
			t.Fatalf("%s expected at least one built JS file under _app/immutable", label)
		}

		req := httptest.NewRequest(http.MethodGet, "/app/"+immutableJS, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s immutable JS %q: want 200, got %d", label, immutableJS, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
			t.Fatalf("%s immutable JS Cache-Control: want immutable, got %q", label, cc)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("%s immutable JS body is empty", label)
		}
	}

	verifyDir(t, "os.DirFS(temp)", tmpDir)

	// When the real Vite/SvelteKit output exists in ../../web/build, verify it directly as well.
	realBuildDir := filepath.Join("..", "..", "web", "build")
	if _, err := os.Stat(filepath.Join(realBuildDir, "index.html")); err == nil {
		verifyDir(t, "real web/build", realBuildDir)
	}
}
