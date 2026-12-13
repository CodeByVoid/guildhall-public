package identity_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

type fakeFeishuUser struct {
	OpenID       string
	UnionID      string
	Name         string
	Email        string
	DepartmentID string
	Locale       string
	IsResigned   bool
	IsExited     bool
}

type issuedFeishuCode struct {
	user          fakeFeishuUser
	codeChallenge string
	redirectURI   string
}

// fakeFeishuServer is an in-repo HTTP fake of Feishu Open Platform OAuth v2 (with PKCE S256
// verification) and Contacts v3 APIs.
type fakeFeishuServer struct {
	srv       *httptest.Server
	appID     string
	appSecret string

	mu            sync.Mutex
	nextUser      fakeFeishuUser
	orgUsers      []fakeFeishuUser
	orgPageSize   int
	codes         map[string]issuedFeishuCode
	userTokens    map[string]fakeFeishuUser
	tenantTokens  map[string]bool
	failExchange  bool
	failOrgSync   bool
	lastAuthQuery url.Values
	seq           int
}

func newFakeFeishuServer(t *testing.T, appID, appSecret string) *fakeFeishuServer {
	t.Helper()
	f := &fakeFeishuServer{
		appID:        appID,
		appSecret:    appSecret,
		orgPageSize:  2,
		codes:        make(map[string]issuedFeishuCode),
		userTokens:   make(map[string]fakeFeishuUser),
		tenantTokens: make(map[string]bool),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/authen/v1/authorize", f.handleAuthorize)
	mux.HandleFunc("/open-apis/authen/v2/oauth/token", f.handleToken)
	mux.HandleFunc("/open-apis/authen/v1/user_info", f.handleUserInfo)
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", f.handleTenantToken)
	mux.HandleFunc("/open-apis/contact/v3/users", f.handleListUsers)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeFeishuServer) URL() string { return f.srv.URL }

func (f *fakeFeishuServer) setNextUser(u fakeFeishuUser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextUser = u
}

func (f *fakeFeishuServer) setOrgUsers(users []fakeFeishuUser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.orgUsers = append([]fakeFeishuUser(nil), users...)
}

func (f *fakeFeishuServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != f.appID {
		http.Error(w, "invalid client_id", http.StatusBadRequest)
		return
	}
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "missing PKCE S256 parameters", http.StatusBadRequest)
		return
	}
	redir := q.Get("redirect_uri")
	state := q.Get("state")
	if redir == "" || state == "" {
		http.Error(w, "missing redirect_uri or state", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.seq++
	code := "fcode_" + strconv.Itoa(f.seq)
	f.lastAuthQuery = q
	f.codes[code] = issuedFeishuCode{
		user:          f.nextUser,
		codeChallenge: q.Get("code_challenge"),
		redirectURI:   redir,
	}
	f.mu.Unlock()

	u, err := url.Parse(redir)
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	rq := u.Query()
	rq.Set("code", code)
	rq.Set("state", state)
	u.RawQuery = rq.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (f *fakeFeishuServer) handleToken(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	fail := f.failExchange
	f.mu.Unlock()
	if fail {
		http.Error(w, "feishu unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		GrantType    string `json:"grant_type"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Code         string `json:"code"`
		RedirectURI  string `json:"redirect_uri"`
		CodeVerifier string `json:"code_verifier"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.GrantType != "authorization_code" || req.ClientID != f.appID || req.ClientSecret != f.appSecret {
		http.Error(w, "invalid client credentials", http.StatusUnauthorized)
		return
	}

	f.mu.Lock()
	issued, ok := f.codes[req.Code]
	if ok {
		delete(f.codes, req.Code)
	}
	f.seq++
	seq := f.seq
	f.mu.Unlock()

	if !ok || issued.redirectURI != req.RedirectURI {
		http.Error(w, "invalid code", http.StatusBadRequest)
		return
	}
	if !identity.VerifyS256(req.CodeVerifier, issued.codeChallenge) {
		http.Error(w, "PKCE verification failed", http.StatusBadRequest)
		return
	}

	accessTok := "u_access_secret_" + strconv.Itoa(seq)
	refreshTok := "u_refresh_secret_" + strconv.Itoa(seq)
	f.mu.Lock()
	f.userTokens[accessTok] = issued.user
	f.mu.Unlock()

	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":                     0,
		"access_token":             accessTok,
		"expires_in":               7200,
		"refresh_token":            refreshTok,
		"refresh_token_expires_in": 2592000,
		"scope":                    "contact:user.base:readonly",
	})
}

func (f *fakeFeishuServer) handleUserInfo(w http.ResponseWriter, r *http.Request) {
	tok, ok := identity.ExtractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		http.Error(w, "missing bearer", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	u, exists := f.userTokens[tok]
	f.mu.Unlock()
	if !exists {
		http.Error(w, "unknown token", http.StatusUnauthorized)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{
			"open_id":            u.OpenID,
			"union_id":           u.UnionID,
			"name":               u.Name,
			"enterprise_email":   u.Email,
			"open_department_id": u.DepartmentID,
			"locale":             u.Locale,
		},
	})
}

func (f *fakeFeishuServer) handleTenantToken(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	fail := f.failOrgSync
	f.mu.Unlock()
	if fail {
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		AppID     string `json:"app_id"`
		AppSecret string `json:"app_secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.AppID != f.appID || req.AppSecret != f.appSecret {
		http.Error(w, "invalid app credentials", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	f.seq++
	tok := "t_tenant_secret_" + strconv.Itoa(f.seq)
	f.tenantTokens[tok] = true
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":                0,
		"tenant_access_token": tok,
		"expire":              7200,
	})
}

func (f *fakeFeishuServer) handleListUsers(w http.ResponseWriter, r *http.Request) {
	tok, ok := identity.ExtractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		http.Error(w, "missing bearer", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	valid := f.tenantTokens[tok]
	users := append([]fakeFeishuUser(nil), f.orgUsers...)
	pageSize := f.orgPageSize
	fail := f.failOrgSync
	f.mu.Unlock()
	if fail {
		http.Error(w, "org sync error", http.StatusServiceUnavailable)
		return
	}
	if !valid {
		http.Error(w, "invalid tenant token", http.StatusUnauthorized)
		return
	}
	start := 0
	if pt := r.URL.Query().Get("page_token"); pt != "" {
		if n, err := strconv.Atoi(pt); err == nil && n >= 0 {
			start = n
		}
	}
	if pageSize <= 0 {
		pageSize = 50
	}
	end := min(start+pageSize, len(users))
	hasMore := end < len(users)
	nextToken := ""
	if hasMore {
		nextToken = strconv.Itoa(end)
	}
	items := make([]map[string]any, 0, end-start)
	for _, u := range users[start:end] {
		depts := []string{}
		if u.DepartmentID != "" {
			depts = append(depts, u.DepartmentID)
		}
		items = append(items, map[string]any{
			"open_id":          u.OpenID,
			"union_id":         u.UnionID,
			"name":             u.Name,
			"enterprise_email": u.Email,
			"department_ids":   depts,
			"status": map[string]any{
				"is_resigned": u.IsResigned,
				"is_exited":   u.IsExited,
			},
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": 0,
		"data": map[string]any{
			"has_more":   hasMore,
			"page_token": nextToken,
			"items":      items,
		},
	})
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t.UTC()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type recordingAudit struct {
	mu     sync.Mutex
	events []identity.AuditEvent
}

func (r *recordingAudit) Record(_ context.Context, ev identity.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

func (r *recordingAudit) hasAction(action string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.events {
		if e.Action == action {
			return true
		}
	}
	return false
}

func (r *recordingAudit) all() []identity.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]identity.AuditEvent(nil), r.events...)
}

type recordingAlerts struct {
	mu     sync.Mutex
	alerts []identity.Alert
}

func (r *recordingAlerts) Raise(_ context.Context, a identity.Alert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts = append(r.alerts, a)
	return nil
}

func (r *recordingAlerts) hasKind(kind string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.alerts {
		if a.Kind == kind {
			return true
		}
	}
	return false
}

type recordingReauth struct {
	mu             sync.Mutex
	revokedDevices []string
	reauthMembers  map[string]int64
}

func newRecordingReauth() *recordingReauth {
	return &recordingReauth{reauthMembers: make(map[string]int64)}
}

func (r *recordingReauth) RevokeDevice(_ context.Context, deviceID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revokedDevices = append(r.revokedDevices, deviceID)
	return nil
}

func (r *recordingReauth) ReauthorizeMember(_ context.Context, memberID string, rolesVersion int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reauthMembers[memberID] = rolesVersion
	return nil
}

func (r *recordingReauth) wasDeviceRevoked(deviceID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range r.revokedDevices {
		if d == deviceID {
			return true
		}
	}
	return false
}

type recordingTokenBroker struct {
	mu      sync.Mutex
	stored  map[string]identity.FeishuUserToken
	deleted []string
}

func newRecordingTokenBroker() *recordingTokenBroker {
	return &recordingTokenBroker{stored: make(map[string]identity.FeishuUserToken)}
}

func (b *recordingTokenBroker) StoreFeishuUserToken(_ context.Context, memberID string, tok identity.FeishuUserToken) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stored[memberID] = tok
	return nil
}

func (b *recordingTokenBroker) DeleteFeishuUserToken(_ context.Context, memberID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.stored, memberID)
	b.deleted = append(b.deleted, memberID)
	return nil
}

func (b *recordingTokenBroker) hasToken(memberID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	tok, ok := b.stored[memberID]
	return ok && strings.HasPrefix(tok.AccessToken, "u_access_secret_")
}
