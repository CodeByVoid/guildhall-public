package testkit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// FeishuUser represents a user in FakeFeishu's tenant directory and OAuth identity store.
type FeishuUser struct {
	OpenID         string
	UnionID        string
	Name           string
	EnName         string
	Email          string
	DepartmentID   string
	DepartmentName string
	Locale         string
	IsFrozen       bool
	IsResigned     bool
	IsExited       bool
}

// FeishuChat represents a group chat in FakeFeishu.
type FeishuChat struct {
	ChatID string
	Name   string
}

// FeishuSentMessage captures a message or interactive card sent via POST /open-apis/im/v1/messages.
type FeishuSentMessage struct {
	MessageID     string
	ReceiveIDType string
	ReceiveID     string
	MsgType       string
	Content       string
	Card          map[string]any // parsed JSON when MsgType == "interactive"
	UUID          string         // idempotency key if supplied
	SentAt        time.Time
	UpdatedCount  int
}

// FeishuCardAction describes a Feishu interactive card button callback (e.g. alert Acknowledge or
// release Sign-Off).
type FeishuCardAction struct {
	EventID       string         `json:"event_id"`
	Token         string         `json:"token"`
	OpenID        string         `json:"open_id"`
	UnionID       string         `json:"union_id"`
	OpenMessageID string         `json:"open_message_id"`
	ActionTag     string         `json:"tag"`
	ActionValue   map[string]any `json:"value"`
}

type feishuAuthCode struct {
	code          string
	openID        string
	redirectURI   string
	codeChallenge string
	scope         string
	expiresAt     time.Time
}

type feishuIssuedToken struct {
	openID       string
	accessToken  string
	refreshToken string
	scope        string
	revoked      bool
}

type feishuFailureRule struct {
	httpStatus int
	feishuCode int
	message    string
}

// FakeFeishu is a loopback HTTP server implementing Feishu Open Platform APIs used by Guild Hall:
//   - OAuth 2.0 PKCE S256 v1/v2 (`/open-apis/authen/v1/authorize`, `/open-apis/authen/v2/oauth/token`, `/open-apis/authen/v1/user_info`)
//   - Internal tenant access token (`/open-apis/auth/v3/tenant_access_token/internal`)
//   - Contacts v3 paginated user list (`/open-apis/contact/v3/users`)
//   - V6 Contacts search (`/open-apis/search/v1/user`, `/open-apis/contact/v3/users/batch_get_id`, `/open-apis/contact/v3/users/find_by_department`)
//   - IM messages & interactive cards (`/open-apis/im/v1/messages`, `PATCH .../messages/{id}`, `/open-apis/im/v1/chats`)
//   - Alert card ack callback dispatcher (`TriggerCardAction`)
type FakeFeishu struct {
	srv *httptest.Server

	mu              sync.Mutex
	clock           func() time.Time
	appID           string
	appSecret       string
	defaultOpenID   string // user auto-selected on GET /authorize when no login_open_id query param is passed
	users           map[string]*FeishuUser
	chats           map[string]*FeishuChat
	authCodes       map[string]*feishuAuthCode
	accessTokens    map[string]*feishuIssuedToken
	refreshTokens   map[string]*feishuIssuedToken
	tenantTokens    map[string]bool
	sentMessages    []*FeishuSentMessage
	sentByID        map[string]*FeishuSentMessage
	sentByUUID      map[string]*FeishuSentMessage
	cardCallbacks   []FeishuCardAction
	failures        map[string]feishuFailureRule
	unreachable     bool
	pageSizeCap     int
	seq             atomic.Int64
	redirectOnAuthz bool
}

// NewFakeFeishu starts a loopback FakeFeishu HTTP server pre-configured with app credentials and
// optional FakeClock (defaults to time.Now). Call Close() when done.
func NewFakeFeishu(appID, appSecret string, clock func() time.Time) *FakeFeishu {
	if appID == "" {
		appID = "cli_fake_guildhall"
	}
	if appSecret == "" {
		appSecret = "sec_fake_guildhall"
	}
	if clock == nil {
		clock = time.Now
	}
	ff := &FakeFeishu{
		clock:           clock,
		appID:           appID,
		appSecret:       appSecret,
		users:           make(map[string]*FeishuUser),
		chats:           make(map[string]*FeishuChat),
		authCodes:       make(map[string]*feishuAuthCode),
		accessTokens:    make(map[string]*feishuIssuedToken),
		refreshTokens:   make(map[string]*feishuIssuedToken),
		tenantTokens:    make(map[string]bool),
		sentByID:        make(map[string]*FeishuSentMessage),
		sentByUUID:      make(map[string]*FeishuSentMessage),
		failures:        make(map[string]feishuFailureRule),
		pageSizeCap:     50,
		redirectOnAuthz: true,
	}
	ff.srv = httptest.NewServer(http.HandlerFunc(ff.serveHTTP))
	return ff
}

// URL returns the loopback HTTP base URL of FakeFeishu (pass directly as identity.FeishuHTTPConfig.APIBase).
func (f *FakeFeishu) URL() string { return f.srv.URL }

// AppID returns the configured Feishu app_id.
func (f *FakeFeishu) AppID() string { return f.appID }

// AppSecret returns the configured Feishu app_secret.
func (f *FakeFeishu) AppSecret() string { return f.appSecret }

// Close shuts down the underlying httptest.Server.
func (f *FakeFeishu) Close() { f.srv.Close() }

// AddUser adds or updates a Feishu user in the fake tenant directory.
// The first added user becomes the default OAuth login identity unless SetDefaultLoginUser overrides it.
func (f *FakeFeishu) AddUser(u FeishuUser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := u
	if cp.Locale == "" {
		cp.Locale = "zh-Hans"
	}
	if cp.UnionID == "" && cp.OpenID != "" {
		cp.UnionID = "on_" + strings.TrimPrefix(cp.OpenID, "ou_")
	}
	f.users[cp.OpenID] = &cp
	if f.defaultOpenID == "" {
		f.defaultOpenID = cp.OpenID
	}
}

// SetDefaultLoginUser selects which OpenID `/open-apis/authen/v1/authorize` authenticates by default.
func (f *FakeFeishu) SetDefaultLoginUser(openID string) {
	f.mu.Lock()
	f.defaultOpenID = openID
	f.mu.Unlock()
}

// AddChat registers a fake Feishu group chat.
func (f *FakeFeishu) AddChat(chatID, name string) {
	f.mu.Lock()
	f.chats[chatID] = &FeishuChat{ChatID: chatID, Name: name}
	f.mu.Unlock()
}

// SetPageSizeCap sets the max items per page for GET /open-apis/contact/v3/users (useful for pagination tests).
func (f *FakeFeishu) SetPageSizeCap(n int) {
	f.mu.Lock()
	if n > 0 {
		f.pageSizeCap = n
	}
	f.mu.Unlock()
}

// SetUnreachable causes every endpoint on FakeFeishu to return HTTP 503 Service Unavailable.
func (f *FakeFeishu) SetUnreachable(unreachable bool) {
	f.mu.Lock()
	f.unreachable = unreachable
	f.mu.Unlock()
}

// SetFailure configures a simulated error on any request whose path starts with pathPrefix.
// Passing httpStatus==0 and feishuCode==0 clears the rule.
func (f *FakeFeishu) SetFailure(pathPrefix string, httpStatus, feishuCode int, msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if httpStatus == 0 && feishuCode == 0 {
		delete(f.failures, pathPrefix)
		return
	}
	f.failures[pathPrefix] = feishuFailureRule{
		httpStatus: httpStatus,
		feishuCode: feishuCode,
		message:    msg,
	}
}

// IssueAuthCode programmatically mints a valid authorization code bound to openID and PKCE challenge
// (handy when tests want to call /auth/feishu/callback directly without visiting /authorize).
func (f *FakeFeishu) IssueAuthCode(openID, redirectURI, codeChallenge string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	code := fmt.Sprintf("fcode_%d", f.seq.Add(1))
	f.authCodes[code] = &feishuAuthCode{
		code:          code,
		openID:        openID,
		redirectURI:   redirectURI,
		codeChallenge: codeChallenge,
		scope:         "contact:user.base:readonly im:message",
		expiresAt:     f.clock().UTC().Add(10 * time.Minute),
	}
	return code
}

// RevokeRefreshToken invalidates an issued refresh token so subsequent refresh requests fail.
func (f *FakeFeishu) RevokeRefreshToken(refreshToken string) {
	f.mu.Lock()
	if tok, ok := f.refreshTokens[refreshToken]; ok {
		tok.revoked = true
	}
	f.mu.Unlock()
}

// SearchContacts searches registered Feishu users by case-insensitive substring on name, en_name,
// email, or open_id (excluding exited/resigned accounts).
func (f *FakeFeishu) SearchContacts(query string) []FeishuUser {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searchContactsLocked(query)
}

func (f *FakeFeishu) searchContactsLocked(query string) []FeishuUser {
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]FeishuUser, 0, len(f.users))
	for _, u := range f.users {
		if u.IsExited || u.IsResigned {
			continue
		}
		if q == "" ||
			strings.Contains(strings.ToLower(u.Name), q) ||
			strings.Contains(strings.ToLower(u.EnName), q) ||
			strings.Contains(strings.ToLower(u.Email), q) ||
			strings.Contains(strings.ToLower(u.OpenID), q) {
			out = append(out, *u)
		}
	}
	slices.SortFunc(out, func(a, b FeishuUser) int {
		return strings.Compare(a.OpenID, b.OpenID)
	})
	return out
}

// SentMessages returns a snapshot of every IM message/card posted to FakeFeishu.
func (f *FakeFeishu) SentMessages() []FeishuSentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]FeishuSentMessage, 0, len(f.sentMessages))
	for _, m := range f.sentMessages {
		cp := *m
		out = append(out, cp)
	}
	return out
}

// SentCards returns only the interactive card messages posted to FakeFeishu.
func (f *FakeFeishu) SentCards() []FeishuSentMessage {
	all := f.SentMessages()
	cards := make([]FeishuSentMessage, 0, len(all))
	for _, m := range all {
		if m.MsgType == "interactive" {
			cards = append(cards, m)
		}
	}
	return cards
}

// RecordedCardCallbacks returns all card action callbacks dispatched via TriggerCardAction or RecordCardCallback.
func (f *FakeFeishu) RecordedCardCallbacks() []FeishuCardAction {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]FeishuCardAction, len(f.cardCallbacks))
	copy(out, f.cardCallbacks)
	return out
}

// RecordCardCallback records an in-process card action callback.
func (f *FakeFeishu) RecordCardCallback(act FeishuCardAction) {
	f.mu.Lock()
	f.cardCallbacks = append(f.cardCallbacks, act)
	f.mu.Unlock()
}

// TriggerCardAction POSTs a Feishu v2 `card.action.trigger` event payload (e.g. alert Acknowledge
// button click) to callbackURL, records the callback, and returns the HTTP status and response body.
func (f *FakeFeishu) TriggerCardAction(ctx context.Context, callbackURL string, act FeishuCardAction) (int, []byte, error) {
	if act.EventID == "" {
		act.EventID = fmt.Sprintf("evt_card_%d", f.seq.Add(1))
	}
	if act.ActionTag == "" {
		act.ActionTag = "button"
	}
	f.RecordCardCallback(act)

	envelope := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id":    act.EventID,
			"event_type":  "card.action.trigger",
			"create_time": strconv.FormatInt(f.clock().UTC().UnixMilli(), 10),
			"token":       act.Token,
			"app_id":      f.appID,
		},
		"event": map[string]any{
			"operator": map[string]any{
				"open_id":  act.OpenID,
				"union_id": act.UnionID,
			},
			"token": act.Token,
			"action": map[string]any{
				"tag":   act.ActionTag,
				"value": act.ActionValue,
			},
			"context": map[string]any{
				"open_message_id": act.OpenMessageID,
			},
		},
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return 0, nil, fmt.Errorf("testkit: marshal feishu card callback: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, callbackURL, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, fmt.Errorf("testkit: build feishu card callback request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("testkit: send feishu card callback: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("testkit: read feishu card callback response: %w", err)
	}
	return resp.StatusCode, body, nil
}

func (f *FakeFeishu) checkFailure(w http.ResponseWriter, path string) bool {
	f.mu.Lock()
	unreachable := f.unreachable
	var rule feishuFailureRule
	matched := false
	for prefix, r := range f.failures {
		if strings.HasPrefix(path, prefix) {
			rule = r
			matched = true
			break
		}
	}
	f.mu.Unlock()

	if unreachable {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{
			"code": 50300,
			"msg":  "feishu simulated unreachable",
		})
		return true
	}
	if matched {
		st := rule.httpStatus
		if st == 0 {
			st = http.StatusOK
		}
		writeJSONStatus(w, st, map[string]any{
			"code":  rule.feishuCode,
			"msg":   rule.message,
			"error": rule.message,
		})
		return true
	}
	return false
}

func (f *FakeFeishu) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if f.checkFailure(w, r.URL.Path) {
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/open-apis/authen/v1/authorize":
		f.handleAuthorize(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/open-apis/authen/v2/oauth/token":
		f.handleOAuthToken(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/open-apis/authen/v1/user_info":
		f.handleUserInfo(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
		f.handleTenantToken(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/open-apis/contact/v3/users":
		f.handleListUsers(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/open-apis/contact/v3/users/find_by_department":
		f.handleListUsers(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/open-apis/search/v1/user":
		f.handleSearchUsers(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/open-apis/contact/v3/users/batch_get_id":
		f.handleBatchGetID(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/messages":
		f.handleSendMessage(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/"):
		f.handleUpdateMessage(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/open-apis/im/v1/chats":
		f.handleListChats(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *FakeFeishu) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	challenge := q.Get("code_challenge")
	method := q.Get("code_challenge_method")

	if clientID != f.appID || redirectURI == "" || state == "" || challenge == "" || method != "S256" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{
			"error":             "invalid_request",
			"error_description": "missing or invalid PKCE S256 authorize parameters",
		})
		return
	}

	f.mu.Lock()
	openID := q.Get("login_open_id")
	if openID == "" {
		openID = f.defaultOpenID
	}
	if _, ok := f.users[openID]; !ok {
		f.mu.Unlock()
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{
			"error": "unknown_user",
		})
		return
	}
	code := fmt.Sprintf("fcode_%d", f.seq.Add(1))
	f.authCodes[code] = &feishuAuthCode{
		code:          code,
		openID:        openID,
		redirectURI:   redirectURI,
		codeChallenge: challenge,
		scope:         "contact:user.base:readonly im:message",
		expiresAt:     f.clock().UTC().Add(10 * time.Minute),
	}
	doRedirect := f.redirectOnAuthz
	f.mu.Unlock()

	if doRedirect {
		u, err := url.Parse(redirectURI)
		if err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid_redirect_uri"})
			return
		}
		rq := u.Query()
		rq.Set("code", code)
		rq.Set("state", state)
		u.RawQuery = rq.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
		return
	}

	writeJSONStatus(w, http.StatusOK, map[string]any{"code": code, "state": state})
}

func (f *FakeFeishu) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		GrantType    string `json:"grant_type"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Code         string `json:"code"`
		RedirectURI  string `json:"redirect_uri"`
		CodeVerifier string `json:"code_verifier"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 20001, "error": "invalid_request"})
		return
	}
	if req.ClientID != f.appID || req.ClientSecret != f.appSecret {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"code": 20003, "error": "invalid_client"})
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	switch req.GrantType {
	case "authorization_code":
		ac, ok := f.authCodes[req.Code]
		if !ok || f.clock().UTC().After(ac.expiresAt) {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 20004, "error": "invalid_grant"})
			return
		}
		delete(f.authCodes, req.Code)
		if ac.redirectURI != "" && req.RedirectURI != "" && ac.redirectURI != req.RedirectURI {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 20005, "error": "redirect_uri_mismatch"})
			return
		}
		if ac.codeChallenge != "" && !verifyPKCES256(req.CodeVerifier, ac.codeChallenge) {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 20006, "error": "invalid_code_verifier"})
			return
		}
		tok := f.mintUserTokenLocked(ac.openID, ac.scope)
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"code":                     0,
			"access_token":             tok.accessToken,
			"expires_in":               7200,
			"refresh_token":            tok.refreshToken,
			"refresh_token_expires_in": 30 * 24 * 3600,
			"scope":                    tok.scope,
		})

	case "refresh_token":
		old, ok := f.refreshTokens[req.RefreshToken]
		if !ok || old.revoked {
			writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"code": 20010, "error": "invalid_grant"})
			return
		}
		old.revoked = true
		tok := f.mintUserTokenLocked(old.openID, old.scope)
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"code":                     0,
			"access_token":             tok.accessToken,
			"expires_in":               7200,
			"refresh_token":            tok.refreshToken,
			"refresh_token_expires_in": 30 * 24 * 3600,
			"scope":                    tok.scope,
		})

	default:
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 20002, "error": "unsupported_grant_type"})
	}
}

func (f *FakeFeishu) mintUserTokenLocked(openID, scope string) *feishuIssuedToken {
	n := f.seq.Add(1)
	tok := &feishuIssuedToken{
		openID:       openID,
		accessToken:  fmt.Sprintf("u-fake-access-%d", n),
		refreshToken: fmt.Sprintf("ur-fake-refresh-%d", n),
		scope:        scope,
	}
	f.accessTokens[tok.accessToken] = tok
	f.refreshTokens[tok.refreshToken] = tok
	return tok
}

func (f *FakeFeishu) handleUserInfo(w http.ResponseWriter, r *http.Request) {
	bearer := parseBearer(r.Header.Get("Authorization"))
	f.mu.Lock()
	tok, ok := f.accessTokens[bearer]
	var u *FeishuUser
	if ok {
		u = f.users[tok.openID]
	}
	f.mu.Unlock()
	if !ok || u == nil {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"code": 99991663, "msg": "invalid user access token"})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{
			"open_id":            u.OpenID,
			"union_id":           u.UnionID,
			"name":               u.Name,
			"en_name":            u.EnName,
			"email":              u.Email,
			"enterprise_email":   u.Email,
			"locale":             u.Locale,
			"open_department_id": u.DepartmentID,
		},
	})
}

func (f *FakeFeishu) handleTenantToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AppID     string `json:"app_id"`
		AppSecret string `json:"app_secret"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 10003, "msg": "invalid json"})
		return
	}
	if req.AppID != f.appID || req.AppSecret != f.appSecret {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"code": 10014, "msg": "invalid app credentials"})
		return
	}
	tok := fmt.Sprintf("t-fake-tenant-%d", f.seq.Add(1))
	f.mu.Lock()
	f.tenantTokens[tok] = true
	f.mu.Unlock()
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"code":                0,
		"msg":                 "ok",
		"tenant_access_token": tok,
		"expire":              7200,
	})
}

func (f *FakeFeishu) requireTenantAuth(w http.ResponseWriter, r *http.Request) bool {
	bearer := parseBearer(r.Header.Get("Authorization"))
	f.mu.Lock()
	ok := f.tenantTokens[bearer]
	f.mu.Unlock()
	if !ok {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"code": 99991663, "msg": "invalid tenant_access_token"})
		return false
	}
	return true
}

func (f *FakeFeishu) handleListUsers(w http.ResponseWriter, r *http.Request) {
	if !f.requireTenantAuth(w, r) {
		return
	}
	f.mu.Lock()
	all := make([]*FeishuUser, 0, len(f.users))
	deptFilter := strings.TrimSpace(r.URL.Query().Get("department_id"))
	for _, u := range f.users {
		if deptFilter != "" && deptFilter != "0" && u.DepartmentID != deptFilter {
			continue
		}
		all = append(all, u)
	}
	pageCap := f.pageSizeCap
	f.mu.Unlock()

	slices.SortFunc(all, func(a, b *FeishuUser) int {
		return strings.Compare(a.OpenID, b.OpenID)
	})

	pageSize := pageCap
	if ps, err := strconv.Atoi(r.URL.Query().Get("page_size")); err == nil && ps > 0 && ps < pageSize {
		pageSize = ps
	}
	offset := 0
	if pt := r.URL.Query().Get("page_token"); pt != "" {
		if off, err := strconv.Atoi(pt); err == nil && off >= 0 {
			offset = off
		}
	}
	if offset > len(all) {
		offset = len(all)
	}
	end := min(offset+pageSize, len(all))
	hasMore := end < len(all)
	nextToken := ""
	if hasMore {
		nextToken = strconv.Itoa(end)
	}

	items := make([]map[string]any, 0, end-offset)
	for _, u := range all[offset:end] {
		var depts []string
		if u.DepartmentID != "" {
			depts = []string{u.DepartmentID}
		}
		items = append(items, map[string]any{
			"open_id":          u.OpenID,
			"union_id":         u.UnionID,
			"name":             u.Name,
			"en_name":          u.EnName,
			"email":            u.Email,
			"enterprise_email": u.Email,
			"department_ids":   depts,
			"status": map[string]any{
				"is_frozen":   u.IsFrozen,
				"is_resigned": u.IsResigned,
				"is_exited":   u.IsExited,
			},
		})
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{
			"has_more":   hasMore,
			"page_token": nextToken,
			"items":      items,
		},
	})
}

func (f *FakeFeishu) handleSearchUsers(w http.ResponseWriter, r *http.Request) {
	// Feishu search/v1/user accepts either user_access_token or tenant_access_token in tests.
	bearer := parseBearer(r.Header.Get("Authorization"))
	f.mu.Lock()
	_, isUser := f.accessTokens[bearer]
	isTenant := f.tenantTokens[bearer]
	matches := f.searchContactsLocked(r.URL.Query().Get("query"))
	f.mu.Unlock()
	if !isUser && !isTenant {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"code": 99991663, "msg": "unauthorized"})
		return
	}

	users := make([]map[string]any, 0, len(matches))
	for _, u := range matches {
		var depts []string
		if u.DepartmentID != "" {
			depts = []string{u.DepartmentID}
		}
		users = append(users, map[string]any{
			"open_id":         u.OpenID,
			"union_id":        u.UnionID,
			"name":            u.Name,
			"en_name":         u.EnName,
			"email":           u.Email,
			"department_ids":  depts,
			"department_name": u.DepartmentName,
		})
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{
			"has_more": false,
			"users":    users,
		},
	})
}

func (f *FakeFeishu) handleBatchGetID(w http.ResponseWriter, r *http.Request) {
	if !f.requireTenantAuth(w, r) {
		return
	}
	var req struct {
		Emails []string `json:"emails"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 10003, "msg": "invalid json"})
		return
	}
	f.mu.Lock()
	byEmail := make(map[string]*FeishuUser, len(f.users))
	for _, u := range f.users {
		if u.Email != "" {
			byEmail[strings.ToLower(u.Email)] = u
		}
	}
	f.mu.Unlock()

	list := make([]map[string]any, 0, len(req.Emails))
	for _, em := range req.Emails {
		entry := map[string]any{"email": em}
		if u, ok := byEmail[strings.ToLower(strings.TrimSpace(em))]; ok {
			entry["user_id"] = u.OpenID
			entry["open_id"] = u.OpenID
			entry["union_id"] = u.UnionID
			entry["name"] = u.Name
		}
		list = append(list, entry)
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{
			"user_list": list,
		},
	})
}

func (f *FakeFeishu) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	if !f.requireTenantAuth(w, r) {
		return
	}
	var req struct {
		ReceiveID string `json:"receive_id"`
		MsgType   string `json:"msg_type"`
		Content   string `json:"content"`
		UUID      string `json:"uuid"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 230001, "msg": "invalid json"})
		return
	}
	if req.ReceiveID == "" || req.MsgType == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 230001, "msg": "receive_id and msg_type required"})
		return
	}
	recvType := r.URL.Query().Get("receive_id_type")
	if recvType == "" {
		recvType = "open_id"
	}

	f.mu.Lock()
	if req.UUID != "" {
		if existing, ok := f.sentByUUID[req.UUID]; ok {
			f.mu.Unlock()
			writeJSONStatus(w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "ok",
				"data": map[string]any{"message_id": existing.MessageID},
			})
			return
		}
	}
	msgID := fmt.Sprintf("om_fake_%d", f.seq.Add(1))
	var card map[string]any
	if req.MsgType == "interactive" {
		_ = json.Unmarshal([]byte(req.Content), &card)
	}
	msg := &FeishuSentMessage{
		MessageID:     msgID,
		ReceiveIDType: recvType,
		ReceiveID:     req.ReceiveID,
		MsgType:       req.MsgType,
		Content:       req.Content,
		Card:          card,
		UUID:          req.UUID,
		SentAt:        f.clock().UTC(),
	}
	f.sentMessages = append(f.sentMessages, msg)
	f.sentByID[msgID] = msg
	if req.UUID != "" {
		f.sentByUUID[req.UUID] = msg
	}
	f.mu.Unlock()

	writeJSONStatus(w, http.StatusOK, map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{"message_id": msgID},
	})
}

func (f *FakeFeishu) handleUpdateMessage(w http.ResponseWriter, r *http.Request) {
	if !f.requireTenantAuth(w, r) {
		return
	}
	msgID := strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/")
	var req struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"code": 230001, "msg": "invalid json"})
		return
	}
	f.mu.Lock()
	msg, ok := f.sentByID[msgID]
	if ok {
		msg.Content = req.Content
		if msg.MsgType == "interactive" {
			var card map[string]any
			if json.Unmarshal([]byte(req.Content), &card) == nil {
				msg.Card = card
			}
		}
		msg.UpdatedCount++
	}
	f.mu.Unlock()
	if !ok {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"code": 230011, "msg": "message not found"})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{"code": 0, "msg": "ok"})
}

func (f *FakeFeishu) handleListChats(w http.ResponseWriter, r *http.Request) {
	if !f.requireTenantAuth(w, r) {
		return
	}
	f.mu.Lock()
	items := make([]map[string]any, 0, len(f.chats))
	for _, ch := range f.chats {
		items = append(items, map[string]any{
			"chat_id": ch.ChatID,
			"name":    ch.Name,
		})
	}
	f.mu.Unlock()
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{"items": items, "has_more": false},
	})
}

func parseBearer(header string) string {
	h := strings.TrimSpace(header)
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func verifyPKCES256(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return got == challenge
}

func writeJSONStatus(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
