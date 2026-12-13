package main

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// TestP1_6_WebSPADeepLinksMissingAssets404AndWallRoute verifies against a live guildd daemon:
//  1. Direct access & refresh of SPA deep links (/app/auth/callback?..., /app/threads/<id>,
//     arbitrary client routes) returns 200 OK index.html with Cache-Control: no-cache.
//  2. Real hashed static assets under /app/_app/immutable/... return 200 OK with immutable caching.
//  3. Missing static assets (_app/immutable/missing.js, missing.css, missing.png, *.map) and
//     path traversal attempts strictly return 404.
//  4. /wall/ serves the SPA directly (even when only <hubRoot>/web/app/ is deployed), preserves
//     /wall/pairing/* API routing, and still returns 404 for missing static assets under /wall/.
//  5. When the real SvelteKit build output exists in ../../../web/build, it is copied into
//     <hubRoot>/web/app and verified end-to-end with real asset links from its index.html.
func TestP1_6_WebSPADeepLinksMissingAssets404AndWallRoute(t *testing.T) {
	hubRoot := t.TempDir()
	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Copy real SvelteKit build if present in repo web/build; otherwise seed an identical SvelteKit
	// static SPA bundle layout (index.html + _app/immutable/entry/start.hash.js + style.css).
	webAppDir := filepath.Join(hubRoot, "web", "app")
	realBuildDir := filepath.Join("..", "..", "..", "web", "build")
	var assetRelPath string
	if info, statErr := os.Stat(filepath.Join(realBuildDir, "index.html")); statErr == nil && !info.IsDir() {
		if err := copyDirTree(realBuildDir, webAppDir); err != nil {
			t.Fatalf("copy real web/build: %v", err)
		}
		// Pick a real built immutable JS file from web/build/_app/immutable/.
		_ = filepath.WalkDir(filepath.Join(webAppDir, "_app", "immutable"), func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() || assetRelPath != "" {
				return nil
			}
			if strings.HasSuffix(d.Name(), ".js") {
				rel, rerr := filepath.Rel(webAppDir, p)
				if rerr == nil {
					assetRelPath = filepath.ToSlash(rel)
				}
			}
			return nil
		})
	} else {
		assetRelPath = "_app/immutable/entry/start.test123.js"
		if err := os.MkdirAll(filepath.Join(webAppDir, filepath.Dir(assetRelPath)), 0o755); err != nil {
			t.Fatal(err)
		}
		indexHTML := `<!doctype html><html><head><link href="/app/` + assetRelPath + `" rel="modulepreload"></head><body><script>(function(){var p=location.pathname;if((p==='/wall'||p==='/wall/')&&document.querySelector('link[href^="/app/_app/"]')){history.replaceState(null,'','/app/wall'+location.search+location.hash);}})();</script><div id="app">guildhall-spa</div></body></html>`
		if err := os.WriteFile(filepath.Join(webAppDir, "index.html"), []byte(indexHTML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(webAppDir, assetRelPath), []byte("export const start = () => {};\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if assetRelPath == "" {
		t.Fatal("failed to locate immutable JS asset in web bundle")
	}

	d := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
	d.keychain = secrets.NewMemoryKeychainProvider(newRandomMasterKey(t))
	d.feishuClient = &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-spa-tok",
			RefreshToken:     "u-spa-ref",
			ExpiresAt:        time.Now().Add(2 * time.Hour),
			RefreshExpiresAt: time.Now().Add(24 * time.Hour),
		},
	}
	d.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
	d.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 420e9, UsedBytes: 92e9}}

	addrCh := make(chan string, 1)
	d.onListen = func(a net.Addr) { addrCh <- a.String() }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon shutdown timeout")
		}
	}()

	var httpAddr string
	select {
	case httpAddr = <-addrCh:
	case err := <-done:
		t.Fatalf("daemon exited before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon listen timeout")
	}

	baseURL := "http://" + httpAddr
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	hc := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	get := func(path string) (int, http.Header, string) {
		t.Helper()
		resp, err := hc.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body %s: %v", path, err)
		}
		return resp.StatusCode, resp.Header, string(raw)
	}

	// 1. Canonical redirect /app -> /app/ preserving query string.
	code, hdr, _ := get("/app?thread=thr_1")
	if code != http.StatusPermanentRedirect || hdr.Get("Location") != "/app/?thread=thr_1" {
		t.Fatalf("GET /app?thread=thr_1 = %d Location=%q, want 308 /app/?thread=thr_1", code, hdr.Get("Location"))
	}

	// 2. SPA entry and deep-link routes (direct load & reload) all return 200 HTML with no-cache.
	deepLinks := []string{
		"/app/",
		"/app/auth/callback?code=fixture&state=s1",
		"/app/threads/thr_shared_quartz",
		"/app/threads/thr_shared_quartz?seq=42",
		"/app/projects/prj_dynamic_999/board",
		"/app/admin/hub?tab=walls",
		"/app/wall",
	}
	var appIndexBody string
	for _, p := range deepLinks {
		code, hdr, body := get(p)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, code)
		}
		if !strings.Contains(hdr.Get("Content-Type"), "text/html") {
			t.Fatalf("GET %s Content-Type = %q, want text/html", p, hdr.Get("Content-Type"))
		}
		if hdr.Get("Cache-Control") != "no-cache" {
			t.Fatalf("GET %s Cache-Control = %q, want no-cache", p, hdr.Get("Cache-Control"))
		}
		if !strings.Contains(strings.ToLower(body), "<!doctype html>") {
			t.Fatalf("GET %s missing <!doctype html>: %q", p, body[:min(len(body), 120)])
		}
		if appIndexBody == "" {
			appIndexBody = body
		} else if body != appIndexBody {
			t.Fatalf("GET %s returned different HTML from /app/", p)
		}
	}

	// 3. Real built static asset returns 200 with immutable cache header.
	code, hdr, assetBody := get("/app/" + assetRelPath)
	if code != http.StatusOK || len(assetBody) == 0 {
		t.Fatalf("GET /app/%s = %d len=%d, want 200 non-empty", assetRelPath, code, len(assetBody))
	}
	if !strings.Contains(hdr.Get("Cache-Control"), "immutable") {
		t.Fatalf("GET /app/%s Cache-Control = %q, want immutable", assetRelPath, hdr.Get("Cache-Control"))
	}

	// If index.html references /app/_app/... links, verify the first referenced stylesheet/script loads 200!
	reAsset := regexp.MustCompile(`href="(/app/_app/immutable/[^"]+)"`)
	if m := reAsset.FindStringSubmatch(appIndexBody); len(m) == 2 {
		c2, _, b2 := get(m[1])
		if c2 != http.StatusOK || len(b2) == 0 {
			t.Fatalf("referenced asset %s returned %d len=%d", m[1], c2, len(b2))
		}
	}

	// 4. Missing static assets, source maps, and encoded path traversal MUST return 404
	//    (never silently fall back to index.html or leak files!).
	must404 := []string{
		"/app/_app/immutable/entry/does-not-exist.js",
		"/app/_app/missing.css",
		"/app/static/missing.png",
		"/app/favicon-missing.ico",
		"/app/" + assetRelPath + ".map",
		"/app/%2e%2e/config/guildd.yaml",
		"/wall/_app/immutable/missing.js",
		"/wall/missing.png",
	}
	for _, p := range must404 {
		code, _, _ := get(p)
		if code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", p, code)
		}
	}
	// Raw dot-dot traversal: Go ServeMux cleans to /config/guildd.yaml (307) which itself is 404.
	if cDot, hDot, _ := get("/app/../config/guildd.yaml"); cDot == http.StatusTemporaryRedirect || cDot == http.StatusMovedPermanently {
		if c2, _, _ := get(hDot.Get("Location")); c2 != http.StatusNotFound {
			t.Fatalf("GET %s after redirect = %d, want 404", hDot.Get("Location"), c2)
		}
	} else if cDot != http.StatusNotFound {
		t.Fatalf("GET /app/../config/guildd.yaml = %d, want 404 or redirect-to-404", cDot)
	}

	// 5. /wall/ directly lands on the Wall SPA even when only <hubRoot>/web/app/ is deployed,
	//    and /wall/pairing/start API route stays intact.
	code, hdr, wallBody := get("/wall/")
	if code != http.StatusOK || !strings.Contains(hdr.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /wall/ = %d ct=%q, want 200 text/html", code, hdr.Get("Content-Type"))
	}
	if !strings.Contains(wallBody, "/app/wall") {
		t.Fatalf("GET /wall/ body missing /app/wall bootstrap for base=/app bundle")
	}

	// Verify /wall/pairing/start is NOT swallowed by /wall/ SPA handler (returns JSON 412 on 8 GB loopback).
	pairReq, _ := http.NewRequest(http.MethodPost, baseURL+"/wall/pairing/start", strings.NewReader(`{"kind":"web_wall"}`))
	pairReq.Header.Set("Content-Type", "application/json")
	pairResp, err := hc.Do(pairReq)
	if err != nil {
		t.Fatalf("POST /wall/pairing/start: %v", err)
	}
	_ = pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("POST /wall/pairing/start = %d, want 412 (wall_on_hub on 8 GB loopback)", pairResp.StatusCode)
	}
}

func copyDirTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}
