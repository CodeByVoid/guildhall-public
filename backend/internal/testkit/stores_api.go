package testkit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
)

// ASCCertificate represents one Apple App Store Connect certificate resource (R44).
type ASCCertificate struct {
	ID              string
	Name            string
	CertificateType string // e.g. "IOS_DISTRIBUTION", "DEVELOPER_ID_APPLICATION"
	ExpirationDate  string // RFC3339
	SerialNumber    string
}

// ASCBundleID represents one Apple App Store Connect bundleId resource (R44).
type ASCBundleID struct {
	ID         string
	Identifier string
	Name       string
	Platform   string // "IOS", "MAC_OS", "UNIVERSAL"
}

// ASCProfile represents one Apple provisioning profile resource.
type ASCProfile struct {
	ID             string
	Name           string
	ProfileState   string // "ACTIVE", "INVALID"
	ExpirationDate string
}

// FakeAppStoreConnect simulates the read-only App Store Connect v1 API endpoints used by V6
// developer account "Check access" and expiry verification (R44, DP §21.18):
//   - GET /v1/certificates
//   - GET /v1/bundleIds
//   - GET /v1/profiles
type FakeAppStoreConnect struct {
	srv *httptest.Server

	mu           sync.Mutex
	requireAuth  bool
	failStatus   int
	failDetail   string
	certificates []ASCCertificate
	bundleIDs    []ASCBundleID
	profiles     []ASCProfile
	requests     []string
}

// NewFakeAppStoreConnect starts a loopback FakeAppStoreConnect server pre-seeded with realistic
// Guild Hall certificates and bundle IDs. Call Close() when done.
func NewFakeAppStoreConnect() *FakeAppStoreConnect {
	f := &FakeAppStoreConnect{
		requireAuth: true,
		certificates: []ASCCertificate{
			{
				ID:              "CERT001",
				Name:            "Apple Distribution: Guild Hall Team (TEAMFAKE01)",
				CertificateType: "IOS_DISTRIBUTION",
				ExpirationDate:  "2027-09-15T00:00:00Z",
				SerialNumber:    "1A2B3C4D5E6F",
			},
			{
				ID:              "CERT002",
				Name:            "Developer ID Application: Guild Hall Team (TEAMFAKE01)",
				CertificateType: "DEVELOPER_ID_APPLICATION",
				ExpirationDate:  "2028-03-01T00:00:00Z",
				SerialNumber:    "9F8E7D6C5B4A",
			},
		},
		bundleIDs: []ASCBundleID{
			{ID: "BID001", Identifier: "com.guildhall.app", Name: "Guild Hall", Platform: "UNIVERSAL"},
			{ID: "BID002", Identifier: "com.guildhall.app.mac", Name: "Guild Hall macOS", Platform: "MAC_OS"},
			{ID: "BID003", Identifier: "com.guildhall.app.tv", Name: "Guild Hall TV Wall", Platform: "IOS"},
		},
		profiles: []ASCProfile{
			{ID: "PRF001", Name: "match AppStore com.guildhall.app", ProfileState: "ACTIVE", ExpirationDate: "2027-09-15T00:00:00Z"},
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	return f
}

// URL returns the loopback base URL (e.g. "http://127.0.0.1:<port>").
func (f *FakeAppStoreConnect) URL() string { return f.srv.URL }

// Close shuts down the underlying httptest.Server.
func (f *FakeAppStoreConnect) Close() { f.srv.Close() }

// SetRequireAuth controls whether a Bearer token header is required (default true).
func (f *FakeAppStoreConnect) SetRequireAuth(req bool) {
	f.mu.Lock()
	f.requireAuth = req
	f.mu.Unlock()
}

// SetFailure makes every ASC endpoint fail with status (e.g. 401, 403, 503). Pass 0 to clear.
func (f *FakeAppStoreConnect) SetFailure(status int, detail string) {
	f.mu.Lock()
	f.failStatus = status
	f.failDetail = detail
	f.mu.Unlock()
}

// SetCertificates replaces the certificates returned by GET /v1/certificates.
func (f *FakeAppStoreConnect) SetCertificates(certs []ASCCertificate) {
	f.mu.Lock()
	f.certificates = append([]ASCCertificate(nil), certs...)
	f.mu.Unlock()
}

// SetBundleIDs replaces the bundle IDs returned by GET /v1/bundleIds.
func (f *FakeAppStoreConnect) SetBundleIDs(bids []ASCBundleID) {
	f.mu.Lock()
	f.bundleIDs = append([]ASCBundleID(nil), bids...)
	f.mu.Unlock()
}

// RecordedRequests returns the ordered list of "METHOD /path" calls received.
func (f *FakeAppStoreConnect) RecordedRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *FakeAppStoreConnect) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	reqAuth := f.requireAuth
	failSt := f.failStatus
	failDet := f.failDetail
	certs := append([]ASCCertificate(nil), f.certificates...)
	bids := append([]ASCBundleID(nil), f.bundleIDs...)
	profs := append([]ASCProfile(nil), f.profiles...)
	f.mu.Unlock()

	if failSt != 0 {
		writeJSONStatus(w, failSt, map[string]any{
			"errors": []map[string]any{
				{"status": fmt.Sprintf("%d", failSt), "code": "SIMULATED_ERROR", "detail": failDet},
			},
		})
		return
	}
	if reqAuth && parseBearer(r.Header.Get("Authorization")) == "" {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{
			"errors": []map[string]any{
				{"status": "401", "code": "NOT_AUTHORIZED", "detail": "missing Bearer JWT"},
			},
		})
		return
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/certificates":
		data := make([]map[string]any, 0, len(certs))
		for _, c := range certs {
			data = append(data, map[string]any{
				"type": "certificates",
				"id":   c.ID,
				"attributes": map[string]any{
					"name":            c.Name,
					"certificateType": c.CertificateType,
					"expirationDate":  c.ExpirationDate,
					"serialNumber":    c.SerialNumber,
				},
			})
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"data": data})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/bundleIds":
		data := make([]map[string]any, 0, len(bids))
		for _, b := range bids {
			data = append(data, map[string]any{
				"type": "bundleIds",
				"id":   b.ID,
				"attributes": map[string]any{
					"identifier": b.Identifier,
					"name":       b.Name,
					"platform":   b.Platform,
				},
			})
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"data": data})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/profiles":
		data := make([]map[string]any, 0, len(profs))
		for _, p := range profs {
			data = append(data, map[string]any{
				"type": "profiles",
				"id":   p.ID,
				"attributes": map[string]any{
					"name":           p.Name,
					"profileState":   p.ProfileState,
					"expirationDate": p.ExpirationDate,
				},
			})
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"data": data})

	default:
		http.NotFound(w, r)
	}
}

// PlayApp represents a Google Play application configured in FakeAndroidPublisher (R44).
type PlayApp struct {
	PackageName string
	Title       string
	Tracks      []string // e.g. "internal", "alpha", "production"
	VersionCode int64
}

// FakeAndroidPublisher simulates the read-only Google Play Android Publisher v3 API used by V6
// developer account checks (R23, R44):
//   - GET /androidpublisher/v3/applications
//   - POST /androidpublisher/v3/applications/{packageName}/edits
//   - GET /androidpublisher/v3/applications/{packageName}/edits/{editId}/tracks
//   - GET /androidpublisher/v3/applications/{packageName}/edits/{editId}/bundles
//   - DELETE /androidpublisher/v3/applications/{packageName}/edits/{editId}
type FakeAndroidPublisher struct {
	srv *httptest.Server

	mu          sync.Mutex
	requireAuth bool
	failStatus  int
	failMessage string
	apps        map[string]*PlayApp
	edits       map[string]string // editID -> packageName
	requests    []string
	editSeq     atomic.Int64
}

// NewFakeAndroidPublisher starts a loopback FakeAndroidPublisher server pre-seeded with a Guild Hall
// Android package. Call Close() when done.
func NewFakeAndroidPublisher() *FakeAndroidPublisher {
	f := &FakeAndroidPublisher{
		requireAuth: true,
		apps: map[string]*PlayApp{
			"com.guildhall.android": {
				PackageName: "com.guildhall.android",
				Title:       "Guild Hall Android",
				Tracks:      []string{"internal", "production"},
				VersionCode: 104,
			},
		},
		edits: make(map[string]string),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	return f
}

// URL returns the loopback base URL.
func (f *FakeAndroidPublisher) URL() string { return f.srv.URL }

// Close shuts down the underlying httptest.Server.
func (f *FakeAndroidPublisher) Close() { f.srv.Close() }

// AddApp registers an Android package in FakeAndroidPublisher.
func (f *FakeAndroidPublisher) AddApp(app PlayApp) {
	f.mu.Lock()
	cp := app
	if len(cp.Tracks) == 0 {
		cp.Tracks = []string{"internal"}
	}
	f.apps[cp.PackageName] = &cp
	f.mu.Unlock()
}

// SetRequireAuth toggles Bearer token verification (default true).
func (f *FakeAndroidPublisher) SetRequireAuth(req bool) {
	f.mu.Lock()
	f.requireAuth = req
	f.mu.Unlock()
}

// SetFailure configures an error response across all Play endpoints. Pass 0 to clear.
func (f *FakeAndroidPublisher) SetFailure(status int, msg string) {
	f.mu.Lock()
	f.failStatus = status
	f.failMessage = msg
	f.mu.Unlock()
}

// RecordedRequests returns all "METHOD /path" calls received.
func (f *FakeAndroidPublisher) RecordedRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *FakeAndroidPublisher) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	reqAuth := f.requireAuth
	failSt := f.failStatus
	failMsg := f.failMessage
	f.mu.Unlock()

	if failSt != 0 {
		writeJSONStatus(w, failSt, map[string]any{
			"error": map[string]any{"code": failSt, "message": failMsg},
		})
		return
	}
	if reqAuth && parseBearer(r.Header.Get("Authorization")) == "" {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"code": 401, "message": "missing OAuth bearer token"},
		})
		return
	}

	const prefix = "/androidpublisher/v3/applications"
	if r.Method == http.MethodGet && r.URL.Path == prefix {
		f.mu.Lock()
		items := make([]map[string]any, 0, len(f.apps))
		for _, a := range f.apps {
			items = append(items, map[string]any{
				"packageName": a.PackageName,
				"title":       a.Title,
			})
		}
		f.mu.Unlock()
		writeJSONStatus(w, http.StatusOK, map[string]any{"applications": items})
		return
	}

	if !strings.HasPrefix(r.URL.Path, prefix+"/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, prefix+"/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	pkg := parts[0]

	f.mu.Lock()
	app, appExists := f.apps[pkg]
	f.mu.Unlock()
	if !appExists {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{
			"error": map[string]any{"code": 404, "message": "Package not found: " + pkg},
		})
		return
	}

	// POST /androidpublisher/v3/applications/{pkg}/edits
	if len(parts) == 2 && parts[1] == "edits" && r.Method == http.MethodPost {
		editID := fmt.Sprintf("edit_fake_%d", f.editSeq.Add(1))
		f.mu.Lock()
		f.edits[editID] = pkg
		f.mu.Unlock()
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"id":                editID,
			"expiryTimeSeconds": "3600",
		})
		return
	}

	// DELETE /androidpublisher/v3/applications/{pkg}/edits/{editId}
	if len(parts) == 3 && parts[1] == "edits" && r.Method == http.MethodDelete {
		f.mu.Lock()
		delete(f.edits, parts[2])
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// GET /androidpublisher/v3/applications/{pkg}/edits/{editId}/tracks
	if len(parts) == 4 && parts[1] == "edits" && parts[3] == "tracks" && r.Method == http.MethodGet {
		tracks := make([]map[string]any, 0, len(app.Tracks))
		for _, tr := range app.Tracks {
			tracks = append(tracks, map[string]any{
				"track": tr,
				"releases": []map[string]any{
					{"status": "completed", "versionCodes": []string{fmt.Sprintf("%d", app.VersionCode)}},
				},
			})
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"tracks": tracks})
		return
	}

	// GET /androidpublisher/v3/applications/{pkg}/edits/{editId}/bundles
	if len(parts) == 4 && parts[1] == "edits" && parts[3] == "bundles" && r.Method == http.MethodGet {
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"bundles": []map[string]any{
				{"versionCode": app.VersionCode, "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			},
		})
		return
	}

	http.NotFound(w, r)
}
