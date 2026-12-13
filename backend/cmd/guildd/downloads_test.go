package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/release"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// TestP0_4_UnifiedDownloadsLivePublishVerifyAndRestartPersistence verifies P0 #4 + Item #10:
//  1. Empty `/downloads/` renders a clean empty state (HTTP 200, zero fake download links) and
//     `/downloads/?format=json` returns empty `artifacts: []`.
//  2. `release.Service.Downloads()` is the EXACT same DownloadCatalog served over HTTP `/downloads/`.
//  3. Publishing macOS, Windows (`none` unsigned & `self_signed_test`), and Android APK test files
//     through `release.Service.Downloads().Publish(...)` makes them immediately visible on `/downloads/`,
//     `/downloads/?format=json`, direct download links, and `.sha256` endpoints WITHOUT restarting guildd.
//  4. Downloaded bytes match exact SHA-256 checksums, headers preserve real signing labels & Windows
//     provider headers, and HTML includes prominent Windows SmartScreen notices & zero external CDN URLs.
//  5. After restarting guildd against the same hubRoot, all published artifacts remain listable,
//     downloadable, and SHA-256 verified.
func TestP0_4_UnifiedDownloadsLivePublishVerifyAndRestartPersistence(t *testing.T) {
	hubRoot := t.TempDir()
	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	masterKey := newRandomMasterKey(t)

	boot := func() (*daemon, string, context.CancelFunc, <-chan error) {
		t.Helper()
		d := newDaemon(cfg, slog.New(slog.DiscardHandler))
		d.configPath = cfgPath
		d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
		d.keychain = secrets.NewMemoryKeychainProvider(masterKey)
		d.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
		d.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 420e9, UsedBytes: 92e9}}

		addrCh := make(chan string, 1)
		d.onListen = func(a net.Addr) { addrCh <- a.String() }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- d.Run(ctx) }()
		select {
		case addr := <-addrCh:
			return d, addr, cancel, done
		case derr := <-done:
			cancel()
			t.Fatalf("daemon exited early: %v", derr)
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("daemon listen timeout")
		}
		return nil, "", nil, nil
	}

	d1, addr1, cancel1, done1 := boot()
	base1 := "http://" + addr1
	hc := &http.Client{Timeout: 5 * time.Second}

	// Verify single unified catalog instance.
	if d1.services.releaseSvc.Downloads() != d1.services.downloadsCat {
		t.Fatal("release.Service.Downloads() and guildd HTTP downloadsCat are different instances")
	}

	// 1. Empty state HTML & JSON before publishing any artifact.
	emptyResp, err := hc.Get(base1 + "/downloads/")
	if err != nil {
		t.Fatalf("GET empty /downloads/: %v", err)
	}
	emptyHTMLBytes, _ := io.ReadAll(emptyResp.Body)
	_ = emptyResp.Body.Close()
	emptyHTML := string(emptyHTMLBytes)
	if emptyResp.StatusCode != http.StatusOK || !strings.Contains(emptyHTML, `data-testid="downloads-empty-state"`) {
		t.Fatalf("empty /downloads/ status=%d missing empty-state marker", emptyResp.StatusCode)
	}
	if strings.Contains(emptyHTML, "https://cdn.") || strings.Contains(emptyHTML, "fonts.googleapis.com") {
		t.Fatal("downloads HTML must not depend on external CDNs")
	}
	if strings.Contains(emptyHTML, `data-testid="hero-download-btn"`) {
		t.Fatal("empty downloads page must not render fake download buttons")
	}

	emptyJSONResp, err := hc.Get(base1 + "/downloads/?format=json")
	if err != nil {
		t.Fatal(err)
	}
	var emptyPayload struct {
		Artifacts []release.DownloadArtifact `json:"artifacts"`
	}
	_ = json.NewDecoder(emptyJSONResp.Body).Decode(&emptyPayload)
	_ = emptyJSONResp.Body.Close()
	if len(emptyPayload.Artifacts) != 0 {
		t.Fatalf("expected 0 artifacts initially, got %d", len(emptyPayload.Artifacts))
	}

	// 2. Publish 4 test artifacts across macOS, Windows (unsigned & test-signed), and Android without restarting!
	ctx := context.Background()
	cat := d1.services.releaseSvc.Downloads()
	fixtures := []struct {
		in            release.PublishDownloadInput
		wantLabel     string
		wantWinProv   string
		wantSmartNote bool
	}{
		{
			in: release.PublishDownloadInput{
				AppKey:      "guild-hall",
				Version:     "1.4.0",
				BuildNumber: 140,
				Platform:    "macos",
				Arch:        "arm64",
				Channel:     "developer-id",
				Filename:    "GuildHall-1.4.0-arm64.dmg",
				Data:        []byte("macos-dmg-fixture-bytes-arm64"),
			},
			wantLabel: "signed",
		},
		{
			in: release.PublishDownloadInput{
				AppKey:          "guild-hall",
				Version:         "1.4.0",
				BuildNumber:     140,
				Platform:        "windows",
				Arch:            "x64",
				Channel:         "sideload",
				Filename:        "GuildHall-1.4.0-x64.msix",
				Data:            []byte("windows-msix-unsigned-fixture"),
				WindowsProvider: signer.WindowsProviderNone,
			},
			wantLabel:     "unsigned",
			wantWinProv:   signer.WindowsProviderNone,
			wantSmartNote: true,
		},
		{
			in: release.PublishDownloadInput{
				AppKey:          "guild-hall",
				Version:         "1.4.0",
				BuildNumber:     141,
				Platform:        "windows",
				Arch:            "arm64",
				Channel:         "sideload",
				Filename:        "GuildHall-1.4.0-arm64-test.msix",
				Data:            []byte("windows-msix-testsigned-fixture"),
				WindowsProvider: signer.WindowsProviderSelfSignedTest,
			},
			wantLabel:     "test_signed",
			wantWinProv:   signer.WindowsProviderSelfSignedTest,
			wantSmartNote: true,
		},
		{
			in: release.PublishDownloadInput{
				AppKey:      "guild-hall",
				Version:     "1.4.0",
				BuildNumber: 140,
				Platform:    "android",
				Channel:     "apk",
				Filename:    "GuildHall-1.4.0-release.apk",
				Data:        []byte("android-apk-signed-fixture-bytes"),
			},
			wantLabel: "signed",
		},
	}

	published := make([]release.DownloadArtifact, 0, len(fixtures))
	for _, fx := range fixtures {
		art, err := cat.Publish(ctx, fx.in)
		if err != nil {
			t.Fatalf("Publish(%s): %v", fx.in.Filename, err)
		}
		published = append(published, art)
	}

	verifyAllServed := func(baseURL string, phase string) {
		t.Helper()
		// JSON list
		jResp, err := hc.Get(baseURL + "/downloads/?format=json")
		if err != nil {
			t.Fatalf("[%s] GET ?format=json: %v", phase, err)
		}
		var jOut struct {
			Artifacts []release.DownloadArtifact `json:"artifacts"`
		}
		if err := json.NewDecoder(jResp.Body).Decode(&jOut); err != nil {
			t.Fatalf("[%s] decode JSON: %v", phase, err)
		}
		_ = jResp.Body.Close()
		if len(jOut.Artifacts) != len(fixtures) {
			t.Fatalf("[%s] JSON count = %d, want %d", phase, len(jOut.Artifacts), len(fixtures))
		}

		// HTML index (en & zh-Hans)
		for _, acceptLang := range []string{"en-US,en;q=0.9", "zh-CN,zh;q=0.9"} {
			req, _ := http.NewRequest(http.MethodGet, baseURL+"/downloads/", nil)
			req.Header.Set("Accept-Language", acceptLang)
			hResp, err := hc.Do(req)
			if err != nil {
				t.Fatalf("[%s] GET /downloads/ (%s): %v", phase, acceptLang, err)
			}
			bodyBytes, _ := io.ReadAll(hResp.Body)
			_ = hResp.Body.Close()
			body := string(bodyBytes)
			if hResp.StatusCode != http.StatusOK {
				t.Fatalf("[%s] HTML status=%d", phase, hResp.StatusCode)
			}
			for _, p := range published {
				if !strings.Contains(body, p.Filename) || !strings.Contains(body, p.SHA256) || !strings.Contains(body, p.ChecksumURL) {
					t.Fatalf("[%s] HTML (%s) missing artifact %s / sha / checksum url", phase, acceptLang, p.Filename)
				}
			}
			if !strings.Contains(body, signer.WindowsSmartScreenNoteEN) {
				t.Fatalf("[%s] HTML (%s) missing Windows SmartScreen guidance", phase, acceptLang)
			}
		}

		// Direct binary download + .sha256 verification + headers
		for i, art := range published {
			fx := fixtures[i]
			sum := sha256.Sum256(fx.in.Data)
			wantSHA := hex.EncodeToString(sum[:])

			binResp, err := hc.Get(baseURL + art.DownloadURL)
			if err != nil {
				t.Fatalf("[%s] GET %s: %v", phase, art.DownloadURL, err)
			}
			gotBytes, _ := io.ReadAll(binResp.Body)
			_ = binResp.Body.Close()
			if binResp.StatusCode != http.StatusOK {
				t.Fatalf("[%s] GET %s = %d, want 200", phase, art.DownloadURL, binResp.StatusCode)
			}
			if !bytes.Equal(gotBytes, fx.in.Data) {
				t.Fatalf("[%s] downloaded bytes mismatch for %s", phase, art.Filename)
			}
			if got := binResp.Header.Get("X-Checksum-SHA256"); got != wantSHA {
				t.Fatalf("[%s] X-Checksum-SHA256 = %q, want %q", phase, got, wantSHA)
			}
			if got := binResp.Header.Get("X-GuildHall-Signing-Label"); got != fx.wantLabel {
				t.Fatalf("[%s] X-GuildHall-Signing-Label(%s) = %q, want %q", phase, art.Filename, got, fx.wantLabel)
			}
			if fx.wantWinProv != "" && binResp.Header.Get("X-GuildHall-Windows-Provider") != fx.wantWinProv {
				t.Fatalf("[%s] X-GuildHall-Windows-Provider(%s) = %q, want %q", phase, art.Filename, binResp.Header.Get("X-GuildHall-Windows-Provider"), fx.wantWinProv)
			}

			shaResp, err := hc.Get(baseURL + art.ChecksumURL)
			if err != nil {
				t.Fatalf("[%s] GET %s: %v", phase, art.ChecksumURL, err)
			}
			shaBody, _ := io.ReadAll(shaResp.Body)
			_ = shaResp.Body.Close()
			if shaResp.StatusCode != http.StatusOK || strings.TrimSpace(string(shaBody)) != wantSHA+"  "+art.Filename {
				t.Fatalf("[%s] GET %s = %d %q", phase, art.ChecksumURL, shaResp.StatusCode, string(shaBody))
			}
		}
	}

	// Verify live WITHOUT restart.
	verifyAllServed(base1, "live-no-restart")

	// Restart guildd cleanly against the same hubRoot and verify persistence!
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("daemon 1 shutdown: %v", err)
	}

	_, addr2, cancel2, done2 := boot()
	defer func() {
		cancel2()
		if err := <-done2; err != nil {
			t.Fatalf("daemon 2 shutdown: %v", err)
		}
	}()
	verifyAllServed("http://"+addr2, "after-restart")
}
