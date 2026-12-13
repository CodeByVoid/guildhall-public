package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// UserTokenProvider hands out short-lived per-member Feishu user access tokens (`*tokens.Broker`
// satisfies this interface directly; Master Plan C8, Dev Plan §16.9).
type UserTokenProvider interface {
	GetFeishuUserToken(ctx context.Context, memberID string) (tokens.FeishuHandout, error)
}

const (
	defaultHTTPTimeout         = 30 * time.Second
	maxAPIResponseBytes        = 4 << 20
	defaultRetryCount          = 3
	defaultRateLimitRetryAfter = 2 * time.Second
	tenantTokenRefreshAhead    = 10 * time.Minute

	// Feishu Open Platform standard error codes.
	feishuCodeRateLimited       = 99991400
	feishuCodeRateLimitedBurst  = 99991401
	feishuCodeTokenInvalid      = 99991663
	feishuCodeAppTokenInvalid   = 99991664
	feishuCodeTenantTokenExpire = 99991668
)

// ClientConfig configures the Feishu Open Platform HTTP client (C25, Q3).
type ClientConfig struct {
	// APIBase is the Feishu Open Platform base URL. Defaults to config.DefaultFeishuAPIBase
	// ("https://open.feishu.cn", Q3); changing it switches tenants with zero code changes.
	APIBase string
	// Domain optionally enforces C25's `feishu.domain` setting ("feishu" or empty). Any non-empty
	// value other than "feishu" is refused with ErrDomainUnsupported.
	Domain string
	// StrictChinaTenant when true rejects known international Lark hosts (*.larksuite.com,
	// *.larkoffice.com) with ErrDomainUnsupported while permitting *.feishu.cn and loopback hosts.
	StrictChinaTenant bool

	AppID       string
	AppSecret   secrets.Secret
	UserTokens  UserTokenProvider
	HTTPClient  *http.Client
	RateLimiter *RateLimiter
	Filter      *OutputFilter
	Metrics     Metrics
	Logger      *slog.Logger
	Now         func() time.Time
	Sleep       func(ctx context.Context, d time.Duration) error
	MaxRetries  int // default 3 (C25)
}

// String always redacts AppSecret.
func (c ClientConfig) String() string {
	return fmt.Sprintf("ClientConfig{APIBase:%q, Domain:%q, AppID:%q, AppSecret:%s}",
		c.APIBase, c.Domain, c.AppID, secrets.Redacted)
}

// ValidateChinaTenant checks that rawURL targets the Feishu China tenant (or a loopback test server)
// and rejects international Lark domains with ErrDomainUnsupported (C25, Q3).
func ValidateChinaTenant(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return errInvalidArg(fmt.Sprintf("invalid feishu api_base %q", rawURL))
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	if host == "feishu.cn" || strings.HasSuffix(host, ".feishu.cn") {
		return nil
	}
	if strings.HasSuffix(host, "larksuite.com") || strings.HasSuffix(host, "larkoffice.com") {
		return errDomainUnsupported(host)
	}
	return errDomainUnsupported(host)
}

// Client talks to Feishu Open Platform HTTP APIs with automatic tenant_access_token refresh,
// global per-family token-bucket rate limiting, output filtering before every outbound send,
// and C25 429/5xx retry handling.
type Client struct {
	apiBase    string
	appID      string
	appSecret  secrets.Secret
	userTokens UserTokenProvider
	http       *http.Client
	limiter    *RateLimiter
	filter     *OutputFilter
	metrics    Metrics
	logger     *slog.Logger
	now        func() time.Time
	sleep      func(ctx context.Context, d time.Duration) error
	maxRetries int

	tokMu     sync.Mutex
	tenantTok secrets.Secret
	tokExp    time.Time
}

// NewClient constructs a Feishu HTTP Client from cfg.
func NewClient(cfg ClientConfig) (*Client, error) {
	if dom := strings.TrimSpace(strings.ToLower(cfg.Domain)); dom != "" && dom != "feishu" {
		return nil, errDomainUnsupported(dom)
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = config.DefaultFeishuAPIBase
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errInvalidArg(fmt.Sprintf("invalid feishu api_base %q", cfg.APIBase))
	}
	if cfg.StrictChinaTenant {
		if err := ValidateChinaTenant(base); err != nil {
			return nil, err
		}
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	met := cfg.Metrics
	if met == nil {
		met = nopMetrics{}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = sleepContext
	}
	lim := cfg.RateLimiter
	if lim == nil {
		lim = NewRateLimiter(RateLimiterOptions{Metrics: met, Now: nowFn, Sleep: sleepFn})
	}
	flt := cfg.Filter
	if flt == nil {
		flt = NewOutputFilter(met)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	retries := cfg.MaxRetries
	if retries <= 0 {
		retries = defaultRetryCount
	}
	return &Client{
		apiBase:    base,
		appID:      strings.TrimSpace(cfg.AppID),
		appSecret:  secrets.NewSecretBytes(cfg.AppSecret.Bytes()),
		userTokens: cfg.UserTokens,
		http:       hc,
		limiter:    lim,
		filter:     flt,
		metrics:    met,
		logger:     logger,
		now:        nowFn,
		sleep:      sleepFn,
		maxRetries: retries,
	}, nil
}

// APIBase returns the normalized base URL configured for this client.
func (c *Client) APIBase() string { return c.apiBase }

// Filter returns the OutputFilter applied before every outbound Feishu send.
func (c *Client) Filter() *OutputFilter { return c.filter }

// Limiter returns the hub-wide per-family token-bucket RateLimiter.
func (c *Client) Limiter() *RateLimiter { return c.limiter }

// Close zeroes cached credentials held in memory.
func (c *Client) Close() {
	c.tokMu.Lock()
	c.tenantTok.Zero()
	c.tokExp = time.Time{}
	c.tokMu.Unlock()
	c.appSecret.Zero()
}

// SendMessageRequest describes a POST /open-apis/im/v1/messages call.
type SendMessageRequest struct {
	ReceiveIDType string // open_id | union_id | user_id | chat_id | email
	ReceiveID     string
	MsgType       string // text | interactive | post
	Content       string // JSON string per Feishu IM spec; filtered by OutputFilter before send
	UUID          string // optional idempotency key
}

// SendMessageResponse carries the Feishu open_message_id returned on message creation.
type SendMessageResponse struct {
	MessageID string
}

// SendMessage filters req.Content through OutputFilter and posts a message to Feishu IM.
func (c *Client) SendMessage(ctx context.Context, req SendMessageRequest) (SendMessageResponse, error) {
	if strings.TrimSpace(req.ReceiveID) == "" || strings.TrimSpace(req.MsgType) == "" {
		return SendMessageResponse{}, errInvalidArg("receive_id and msg_type are required")
	}
	recvType := strings.TrimSpace(req.ReceiveIDType)
	if recvType == "" {
		recvType = "open_id"
	}
	// Mandatory OutputFilter execution before every outbound send (C25, WP-110).
	filteredContent, _, err := c.filter.FilterJSON([]byte(req.Content))
	if err != nil {
		return SendMessageResponse{}, err
	}

	body := map[string]any{
		"receive_id": req.ReceiveID,
		"msg_type":   req.MsgType,
		"content":    string(filteredContent),
	}
	if req.UUID != "" {
		body["uuid"] = req.UUID
	}
	path := "/open-apis/im/v1/messages?receive_id_type=" + url.QueryEscape(recvType)
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if err := c.doTenantJSON(ctx, FamilyIM, http.MethodPost, path, body, req.UUID != "", &resp); err != nil {
		return SendMessageResponse{}, err
	}
	return SendMessageResponse{MessageID: resp.Data.MessageID}, nil
}

// SendTextMessage masks secrets/hosts in text and sends a plain Feishu text message.
func (c *Client) SendTextMessage(ctx context.Context, receiveIDType, receiveID, text, uuid string) (SendMessageResponse, error) {
	clean := c.filter.FilterText(text)
	content, err := json.Marshal(map[string]string{"text": clean})
	if err != nil {
		return SendMessageResponse{}, fmt.Errorf("feishu: encode text content: %w", err)
	}
	return c.SendMessage(ctx, SendMessageRequest{
		ReceiveIDType: receiveIDType,
		ReceiveID:     receiveID,
		MsgType:       "text",
		Content:       string(content),
		UUID:          uuid,
	})
}

// SendCard validates, filters, and sends an interactive Card to receiveID.
func (c *Client) SendCard(ctx context.Context, receiveIDType, receiveID string, card Card, uuid string) (SendMessageResponse, error) {
	raw, err := card.MarshalFilteredJSON(c.filter)
	if err != nil {
		return SendMessageResponse{}, err
	}
	if err := ValidateCardJSON(raw); err != nil {
		return SendMessageResponse{}, err
	}
	return c.SendMessage(ctx, SendMessageRequest{
		ReceiveIDType: receiveIDType,
		ReceiveID:     receiveID,
		MsgType:       "interactive",
		Content:       string(raw),
		UUID:          uuid,
	})
}

// UpdateCard filters card through OutputFilter and replaces an existing card in place via
// PATCH /open-apis/im/v1/messages/{message_id}.
func (c *Client) UpdateCard(ctx context.Context, messageID string, card Card) error {
	if strings.TrimSpace(messageID) == "" {
		return errInvalidArg("message_id is required")
	}
	raw, err := card.MarshalFilteredJSON(c.filter)
	if err != nil {
		return err
	}
	if err := ValidateCardJSON(raw); err != nil {
		return err
	}
	body := map[string]string{
		"content": string(raw),
	}
	path := "/open-apis/im/v1/messages/" + url.PathEscape(messageID)
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	// PATCH replaces the entire card content idempotently.
	return c.doTenantJSON(ctx, FamilyCard, http.MethodPatch, path, body, true, &resp)
}

// ContactUser represents a Feishu directory contact returned by Contacts search APIs (V6-3, C25).
type ContactUser struct {
	OpenID         string
	UnionID        string
	Name           string
	EnName         string
	Email          string
	DepartmentIDs  []string
	DepartmentName string
}

// SearchContacts searches Feishu tenant contacts by name or email (V6-3 provisioning, C25).
func (c *Client) SearchContacts(ctx context.Context, query string) ([]ContactUser, error) {
	path := "/open-apis/search/v1/user?query=" + url.QueryEscape(strings.TrimSpace(query))
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Users []struct {
				OpenID         string   `json:"open_id"`
				UnionID        string   `json:"union_id"`
				Name           string   `json:"name"`
				EnName         string   `json:"en_name"`
				Email          string   `json:"email"`
				DepartmentIDs  []string `json:"department_ids"`
				DepartmentName string   `json:"department_name"`
			} `json:"users"`
		} `json:"data"`
	}
	if err := c.doTenantJSON(ctx, FamilyContacts, http.MethodGet, path, nil, true, &resp); err != nil {
		return nil, err
	}
	out := make([]ContactUser, 0, len(resp.Data.Users))
	for _, u := range resp.Data.Users {
		out = append(out, ContactUser{
			OpenID:         u.OpenID,
			UnionID:        u.UnionID,
			Name:           u.Name,
			EnName:         u.EnName,
			Email:          u.Email,
			DepartmentIDs:  append([]string(nil), u.DepartmentIDs...),
			DepartmentName: u.DepartmentName,
		})
	}
	return out, nil
}

// SearchContactsAsUser searches Feishu contacts acting as memberID via the WP-019 token broker.
func (c *Client) SearchContactsAsUser(ctx context.Context, memberID, query string) ([]ContactUser, error) {
	path := "/open-apis/search/v1/user?query=" + url.QueryEscape(strings.TrimSpace(query))
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Users []struct {
				OpenID         string   `json:"open_id"`
				UnionID        string   `json:"union_id"`
				Name           string   `json:"name"`
				EnName         string   `json:"en_name"`
				Email          string   `json:"email"`
				DepartmentIDs  []string `json:"department_ids"`
				DepartmentName string   `json:"department_name"`
			} `json:"users"`
		} `json:"data"`
	}
	if err := c.DoUserJSON(ctx, memberID, FamilyContacts, http.MethodGet, path, nil, true, &resp); err != nil {
		return nil, err
	}
	out := make([]ContactUser, 0, len(resp.Data.Users))
	for _, u := range resp.Data.Users {
		out = append(out, ContactUser{
			OpenID:         u.OpenID,
			UnionID:        u.UnionID,
			Name:           u.Name,
			EnName:         u.EnName,
			Email:          u.Email,
			DepartmentIDs:  append([]string(nil), u.DepartmentIDs...),
			DepartmentName: u.DepartmentName,
		})
	}
	return out, nil
}

// DoUserJSON executes a Feishu API call authenticated with memberID's short-lived user access token
// obtained from the WP-019 token broker, applying the global rate limiter and zeroing the handout
// bytes on return (Dev Plan §16.9, Master Plan C8).
func (c *Client) DoUserJSON(ctx context.Context, memberID string, family APIFamily, method, path string, reqBody any, retryOn5xx bool, out any) error {
	if c.userTokens == nil {
		return errInvalidArg("user token broker is not configured")
	}
	if strings.TrimSpace(memberID) == "" {
		return errInvalidArg("member_id is required for user-scoped Feishu API calls")
	}
	return c.doJSON(ctx, family, method, path, reqBody, retryOn5xx, out, func(ctx context.Context) (secrets.Secret, func(), error) {
		handout, err := c.userTokens.GetFeishuUserToken(ctx, memberID)
		if err != nil {
			return secrets.Secret{}, nil, err
		}
		return handout.Token, func() { handout.Zero() }, nil
	}, false)
}

// BatchGetUsersByEmail resolves emails to Feishu open_id and union_id (V6-3 provisioning).
func (c *Client) BatchGetUsersByEmail(ctx context.Context, emails []string) ([]ContactUser, error) {
	if len(emails) == 0 {
		return nil, nil
	}
	body := map[string]any{"emails": emails}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			UserList []struct {
				Email   string `json:"email"`
				OpenID  string `json:"open_id"`
				UnionID string `json:"union_id"`
				Name    string `json:"name"`
			} `json:"user_list"`
		} `json:"data"`
	}
	if err := c.doTenantJSON(ctx, FamilyContacts, http.MethodPost,
		"/open-apis/contact/v3/users/batch_get_id?user_id_type=open_id", body, true, &resp); err != nil {
		return nil, err
	}
	out := make([]ContactUser, 0, len(resp.Data.UserList))
	for _, u := range resp.Data.UserList {
		if u.OpenID == "" {
			continue
		}
		out = append(out, ContactUser{
			OpenID:  u.OpenID,
			UnionID: u.UnionID,
			Name:    u.Name,
			Email:   u.Email,
		})
	}
	return out, nil
}

// ChatInfo represents a Feishu group chat visible to the Guild Hall bot.
type ChatInfo struct {
	ChatID string
	Name   string
}

// ListChats lists group chats the Guild Hall bot belongs to.
func (c *Client) ListChats(ctx context.Context) ([]ChatInfo, error) {
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Items []struct {
				ChatID string `json:"chat_id"`
				Name   string `json:"name"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := c.doTenantJSON(ctx, FamilyIM, http.MethodGet, "/open-apis/im/v1/chats", nil, true, &resp); err != nil {
		return nil, err
	}
	out := make([]ChatInfo, 0, len(resp.Data.Items))
	for _, item := range resp.Data.Items {
		out = append(out, ChatInfo{ChatID: item.ChatID, Name: item.Name})
	}
	return out, nil
}

// CreateApprovalInstanceRequest creates a Feishu Approval v4 instance (red-line or release).
type CreateApprovalInstanceRequest struct {
	ApprovalCode    string
	RequesterOpenID string
	ApproverOpenIDs []string
	Category        string
	Title           string
	Summary         string
	FormJSON        string
	UUID            string
}

// CreateApprovalInstanceResponse contains the Feishu approval instance code and optional link.
type CreateApprovalInstanceResponse struct {
	InstanceCode string
	ApprovalURL  string
}

// CreateApprovalInstance filters all text fields and submits POST /open-apis/approval/v4/instances.
func (c *Client) CreateApprovalInstance(ctx context.Context, req CreateApprovalInstanceRequest) (CreateApprovalInstanceResponse, error) {
	if len(req.ApproverOpenIDs) == 0 {
		return CreateApprovalInstanceResponse{}, ErrNoApprovers
	}
	title := c.filter.FilterText(req.Title)
	summary := c.filter.FilterText(req.Summary)
	form := req.FormJSON
	if form != "" {
		cleanForm, _, err := c.filter.FilterJSON([]byte(form))
		if err != nil {
			return CreateApprovalInstanceResponse{}, err
		}
		form = string(cleanForm)
	}
	body := map[string]any{
		"approval_code": req.ApprovalCode,
		"open_id":       req.RequesterOpenID,
		"approver_ids":  req.ApproverOpenIDs,
		"category":      req.Category,
		"title":         title,
		"summary":       summary,
		"form":          form,
	}
	if req.UUID != "" {
		body["uuid"] = req.UUID
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			InstanceCode string `json:"instance_code"`
			ApprovalURL  string `json:"approval_url"`
		} `json:"data"`
	}
	if err := c.doTenantJSON(ctx, FamilyApproval, http.MethodPost, "/open-apis/approval/v4/instances", body, req.UUID != "", &resp); err != nil {
		return CreateApprovalInstanceResponse{}, err
	}
	return CreateApprovalInstanceResponse{
		InstanceCode: resp.Data.InstanceCode,
		ApprovalURL:  resp.Data.ApprovalURL,
	}, nil
}

// RemoteApprovalInstance represents the status returned by GET /open-apis/approval/v4/instances/{code}.
type RemoteApprovalInstance struct {
	InstanceCode   string
	Status         string // PENDING | APPROVED | REJECTED | CANCELED | DELETED
	ApproverOpenID string
	Note           string
	UpdatedAt      time.Time
}

// GetApprovalInstance fetches the current status of a Feishu Approval instance.
func (c *Client) GetApprovalInstance(ctx context.Context, instanceCode string) (RemoteApprovalInstance, error) {
	if strings.TrimSpace(instanceCode) == "" {
		return RemoteApprovalInstance{}, errInvalidArg("instance_code is required")
	}
	path := "/open-apis/approval/v4/instances/" + url.PathEscape(instanceCode)
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			InstanceCode   string `json:"instance_code"`
			Status         string `json:"status"`
			ApproverOpenID string `json:"approver_open_id"`
			Comment        string `json:"comment"`
			EndTimeMs      int64  `json:"end_time"`
		} `json:"data"`
	}
	if err := c.doTenantJSON(ctx, FamilyApproval, http.MethodGet, path, nil, true, &resp); err != nil {
		return RemoteApprovalInstance{}, err
	}
	var upd time.Time
	if resp.Data.EndTimeMs > 0 {
		upd = time.UnixMilli(resp.Data.EndTimeMs).UTC()
	}
	code := resp.Data.InstanceCode
	if code == "" {
		code = instanceCode
	}
	return RemoteApprovalInstance{
		InstanceCode:   code,
		Status:         strings.ToUpper(strings.TrimSpace(resp.Data.Status)),
		ApproverOpenID: resp.Data.ApproverOpenID,
		Note:           resp.Data.Comment,
		UpdatedAt:      upd,
	}, nil
}

// WSEndpointInfo is returned by Feishu's long-connection bootstrap endpoint (/callback/ws/endpoint).
type WSEndpointInfo struct {
	URL          string
	PingInterval time.Duration
}

// FetchWSEndpoint requests a Feishu long-connection WebSocket URL using AppID and AppSecret.
func (c *Client) FetchWSEndpoint(ctx context.Context) (WSEndpointInfo, error) {
	if c.appID == "" || c.appSecret.IsEmpty() {
		return WSEndpointInfo{}, errInvalidArg("feishu app_id and app_secret are required")
	}
	reqBody := map[string]string{
		"AppID":     c.appID,
		"AppSecret": c.appSecret.Value(),
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return WSEndpointInfo{}, fmt.Errorf("feishu: marshal ws endpoint request: %w", err)
	}
	defer secrets.ZeroBytes(rawBody)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/callback/ws/endpoint", bytes.NewReader(rawBody))
	if err != nil {
		return WSEndpointInfo{}, errUnreachable("build ws endpoint request failed", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := c.http.Do(req)
	if err != nil {
		safe := secrets.ScrubString(err.Error(), c.appSecret)
		return WSEndpointInfo{}, errUnreachable("fetch ws endpoint failed: "+safe, nil)
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return WSEndpointInfo{}, errUnreachable("read ws endpoint response failed", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return WSEndpointInfo{}, errUnreachable(fmt.Sprintf("ws endpoint returned HTTP %d", resp.StatusCode), nil)
	}
	var parsed struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			URL          string `json:"URL"`
			ClientConfig struct {
				PingInterval int `json:"PingInterval"`
			} `json:"ClientConfig"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return WSEndpointInfo{}, errUnreachable("decode ws endpoint response failed", err)
	}
	if parsed.Code != 0 || parsed.Data.URL == "" {
		return WSEndpointInfo{}, errUnreachable(fmt.Sprintf("ws endpoint rejected (code=%d)", parsed.Code), nil)
	}
	ping := 120 * time.Second
	if parsed.Data.ClientConfig.PingInterval > 0 {
		ping = time.Duration(parsed.Data.ClientConfig.PingInterval) * time.Second
	}
	return WSEndpointInfo{URL: parsed.Data.URL, PingInterval: ping}, nil
}

func (c *Client) getTenantAccessToken(ctx context.Context, forceRefresh bool) (secrets.Secret, error) {
	c.tokMu.Lock()
	if !forceRefresh && !c.tenantTok.IsEmpty() && c.now().UTC().Add(tenantTokenRefreshAhead).Before(c.tokExp) {
		tok := secrets.NewSecretBytes(c.tenantTok.Bytes())
		c.tokMu.Unlock()
		return tok, nil
	}
	c.tokMu.Unlock()

	if c.appID == "" || c.appSecret.IsEmpty() {
		return secrets.Secret{}, errInvalidArg("feishu app_id and app_secret are required")
	}

	reqBody := map[string]string{
		"app_id":     c.appID,
		"app_secret": c.appSecret.Value(),
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return secrets.Secret{}, fmt.Errorf("feishu: encode tenant token body: %w", err)
	}
	defer secrets.ZeroBytes(rawBody)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.apiBase+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(rawBody))
	if err != nil {
		return secrets.Secret{}, errUnreachable("build tenant token request failed", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := c.http.Do(req)
	if err != nil {
		safe := secrets.ScrubString(err.Error(), c.appSecret)
		return secrets.Secret{}, errUnreachable("feishu tenant token request failed: "+safe, nil)
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return secrets.Secret{}, errUnreachable("read tenant token response failed", err)
	}
	defer secrets.ZeroBytes(rawResp)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return secrets.Secret{}, &outbox.PermanentError{Err: fmt.Errorf("%w: HTTP %d", ErrUnauthorized, resp.StatusCode)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return secrets.Secret{}, &outbox.HTTPStatusError{StatusCode: resp.StatusCode}
	}

	var parsed struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int64  `json:"expire"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return secrets.Secret{}, errUnreachable("decode tenant token response failed", err)
	}
	if parsed.Code != 0 || parsed.TenantAccessToken == "" {
		return secrets.Secret{}, errUnreachable(fmt.Sprintf("feishu tenant token rejected (code=%d)", parsed.Code), nil)
	}

	expSec := parsed.Expire
	if expSec <= 0 {
		expSec = 7200
	}
	expAt := c.now().UTC().Add(time.Duration(expSec) * time.Second)
	tok := secrets.NewSecret(parsed.TenantAccessToken)

	c.tokMu.Lock()
	c.tenantTok.Zero()
	c.tenantTok = secrets.NewSecretBytes(tok.Bytes())
	c.tokExp = expAt
	c.tokMu.Unlock()

	return tok, nil
}

func (c *Client) invalidateTenantToken() {
	c.tokMu.Lock()
	c.tenantTok.Zero()
	c.tokExp = time.Time{}
	c.tokMu.Unlock()
}

type feishuBaseResp struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

func (c *Client) doTenantJSON(ctx context.Context, family APIFamily, method, path string, reqBody any, retryOn5xx bool, out any) error {
	return c.doJSON(ctx, family, method, path, reqBody, retryOn5xx, out, func(ctx context.Context) (secrets.Secret, func(), error) {
		tok, err := c.getTenantAccessToken(ctx, false)
		if err != nil {
			return secrets.Secret{}, nil, err
		}
		return tok, func() { tok.Zero() }, nil
	}, true)
}

func (c *Client) doJSON(
	ctx context.Context,
	family APIFamily,
	method, path string,
	reqBody any,
	retryOn5xx bool,
	out any,
	acquireToken func(ctx context.Context) (secrets.Secret, func(), error),
	canRefreshTenant bool,
) error {
	var rawReq []byte
	if reqBody != nil {
		var err error
		rawReq, err = json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("feishu: marshal %s: %w", path, err)
		}
	}

	refreshedToken := false
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := c.limiter.Wait(ctx, family); err != nil {
			c.metrics.IncCall(family, "canceled")
			return err
		}

		tok, releaseTok, err := acquireToken(ctx)
		if err != nil {
			c.metrics.IncCall(family, "auth_error")
			return err
		}

		var bodyReader io.Reader
		if rawReq != nil {
			bodyReader = bytes.NewReader(rawReq)
		}
		httpReq, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, bodyReader)
		if err != nil {
			releaseTok()
			c.metrics.IncCall(family, "error")
			return errUnreachable("build feishu request failed", err)
		}
		if rawReq != nil {
			httpReq.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
		httpReq.Header.Set("Authorization", "Bearer "+tok.Value())

		resp, err := c.http.Do(httpReq)
		if err != nil {
			safe := secrets.ScrubString(err.Error(), tok, c.appSecret)
			releaseTok()
			c.metrics.IncCall(family, "network_error")
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return &outbox.UncertainError{Err: err}
			}
			return errUnreachable("feishu request failed: "+safe, err)
		}
		releaseTok()

		rawResp, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			c.metrics.IncCall(family, "read_error")
			return &outbox.UncertainError{Err: readErr}
		}

		// Handle HTTP 429 rate limit (C25: wait for reset header or 2 s, up to 3 times).
		if resp.StatusCode == http.StatusTooManyRequests {
			wait := parseRetryAfter(resp.Header)
			c.limiter.Penalize(family, wait)
			c.metrics.IncCall(family, "rate_limited")
			if attempt < c.maxRetries {
				if err := c.sleep(ctx, wait); err != nil {
					return err
				}
				continue
			}
			return &outbox.HTTPStatusError{
				StatusCode: http.StatusTooManyRequests,
				Body:       c.filter.FilterText(string(rawResp)),
				RetryAfter: wait,
			}
		}

		// Handle HTTP 401 by refreshing tenant token once.
		if resp.StatusCode == http.StatusUnauthorized && canRefreshTenant && !refreshedToken {
			refreshedToken = true
			c.invalidateTenantToken()
			c.metrics.IncCall(family, "token_refresh")
			continue
		}

		// Handle HTTP 5xx (C25: retry only when idempotent / uuid is present).
		if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
			c.metrics.IncCall(family, "http_5xx")
			if retryOn5xx && attempt < c.maxRetries {
				if err := c.sleep(ctx, time.Duration(attempt+1)*500*time.Millisecond); err != nil {
					return err
				}
				continue
			}
			return &outbox.HTTPStatusError{
				StatusCode: resp.StatusCode,
				Body:       c.filter.FilterText(string(rawResp)),
			}
		}

		// Handle HTTP 4xx (permanent refusal).
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			c.metrics.IncCall(family, "http_4xx")
			return &outbox.HTTPStatusError{
				StatusCode: resp.StatusCode,
				Body:       c.filter.FilterText(string(rawResp)),
			}
		}

		// Check Feishu envelope code inside 200 OK JSON.
		var base feishuBaseResp
		if err := json.Unmarshal(rawResp, &base); err != nil {
			c.metrics.IncCall(family, "decode_error")
			return errUnreachable("decode feishu response failed", err)
		}
		if base.Code == feishuCodeRateLimited || base.Code == feishuCodeRateLimitedBurst {
			wait := parseRetryAfter(resp.Header)
			c.limiter.Penalize(family, wait)
			c.metrics.IncCall(family, "rate_limited")
			if attempt < c.maxRetries {
				if err := c.sleep(ctx, wait); err != nil {
					return err
				}
				continue
			}
			return &outbox.HTTPStatusError{
				StatusCode: http.StatusTooManyRequests,
				Body:       fmt.Sprintf("feishu code %d: %s", base.Code, c.filter.FilterText(base.Msg)),
				RetryAfter: wait,
			}
		}
		if canRefreshTenant && (base.Code == feishuCodeTokenInvalid || base.Code == feishuCodeAppTokenInvalid || base.Code == feishuCodeTenantTokenExpire) && !refreshedToken {
			refreshedToken = true
			c.invalidateTenantToken()
			c.metrics.IncCall(family, "token_refresh")
			continue
		}
		if base.Code != 0 {
			c.metrics.IncCall(family, "api_error")
			return &outbox.PermanentError{
				Err: fmt.Errorf("feishu api error (code=%d): %s", base.Code, c.filter.FilterText(base.Msg)),
			}
		}

		if out != nil {
			if err := json.Unmarshal(rawResp, out); err != nil {
				c.metrics.IncCall(family, "decode_error")
				return errUnreachable("decode feishu response payload failed", err)
			}
		}
		c.metrics.IncCall(family, "ok")
		return nil
	}
	return errUnreachable("feishu request exhausted retries", nil)
}

func parseRetryAfter(h http.Header) time.Duration {
	for _, key := range []string{"Retry-After", "X-RateLimit-Reset", "x-ogw-ratelimit-reset"} {
		val := strings.TrimSpace(h.Get(key))
		if val == "" {
			continue
		}
		if sec, err := strconv.Atoi(val); err == nil && sec > 0 {
			d := time.Duration(sec) * time.Second
			if d > 60*time.Second {
				return 60 * time.Second
			}
			return d
		}
		if t, err := http.ParseTime(val); err == nil {
			if d := time.Until(t); d > 0 {
				if d > 60*time.Second {
					return 60 * time.Second
				}
				return d
			}
		}
	}
	return defaultRateLimitRetryAfter
}
