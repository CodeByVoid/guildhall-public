package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
)

const (
	feishuDefaultHTTPTimeout = 15 * time.Second
	feishuMaxOrgPages        = 500
	feishuMaxResponseBytes   = 4 << 20
)

// FeishuHTTPConfig configures HTTPFeishuClient. APIBase defaults to https://open.feishu.cn (Q3).
type FeishuHTTPConfig struct {
	APIBase    string
	AppID      string
	AppSecret  string
	HTTPClient *http.Client
	Now        func() time.Time
}

// String redacts AppSecret so config values never leak in logs.
func (c FeishuHTTPConfig) String() string {
	return fmt.Sprintf("FeishuHTTPConfig{APIBase:%q, AppID:%q, AppSecret:[redacted]}", c.APIBase, c.AppID)
}

// HTTPFeishuClient calls Feishu Open Platform OAuth and Contacts APIs against a configurable base URL
// (default https://open.feishu.cn; changing APIBase switches tenants with no code changes).
type HTTPFeishuClient struct {
	apiBase   string
	appID     string
	appSecret string
	http      *http.Client
	now       func() time.Time
}

// NewHTTPFeishuClient constructs a FeishuClient targeting cfg.APIBase (default https://open.feishu.cn).
func NewHTTPFeishuClient(cfg FeishuHTTPConfig) (*HTTPFeishuClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = config.DefaultFeishuAPIBase
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("invalid feishu api_base %q", cfg.APIBase), err)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: feishuDefaultHTTPTimeout}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &HTTPFeishuClient{
		apiBase:   base,
		appID:     strings.TrimSpace(cfg.AppID),
		appSecret: cfg.AppSecret,
		http:      hc,
		now:       now,
	}, nil
}

// APIBase returns the normalized base URL configured for this client.
func (c *HTTPFeishuClient) APIBase() string { return c.apiBase }

// AuthorizeURL builds the Feishu OAuth 2.0 authorize URL with PKCE S256 challenge and state.
func (c *HTTPFeishuClient) AuthorizeURL(params FeishuAuthorizeParams) (string, error) {
	if c.appID == "" {
		return "", newError(ErrInvalidArgument, "feishu app_id is not configured", nil)
	}
	if params.State == "" || params.CodeChallenge == "" || params.RedirectURI == "" {
		return "", newError(ErrInvalidArgument, "state, code_challenge and redirect_uri are required", nil)
	}
	u, err := url.Parse(c.apiBase + "/open-apis/authen/v1/authorize")
	if err != nil {
		return "", fmt.Errorf("identity: build feishu authorize url: %w", err)
	}
	q := u.Query()
	q.Set("client_id", c.appID)
	q.Set("redirect_uri", params.RedirectURI)
	q.Set("response_type", "code")
	q.Set("state", params.State)
	q.Set("code_challenge", params.CodeChallenge)
	q.Set("code_challenge_method", "S256")
	if params.ForcePrompt {
		q.Set("prompt", "consent")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ExchangeCode redeems a Feishu OAuth authorization code with its PKCE verifier via OAuth v2.
func (c *HTTPFeishuClient) ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI string) (FeishuUserToken, error) {
	if code == "" || codeVerifier == "" {
		return FeishuUserToken{}, newError(ErrInvalidArgument, "feishu authorization code and verifier are required", nil)
	}
	reqBody := map[string]string{
		"grant_type":    "authorization_code",
		"client_id":     c.appID,
		"client_secret": c.appSecret,
		"code":          code,
		"redirect_uri":  redirectURI,
		"code_verifier": codeVerifier,
	}
	var resp struct {
		Code                  int    `json:"code"`
		Error                 string `json:"error"`
		ErrorDescription      string `json:"error_description"`
		AccessToken           string `json:"access_token"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshToken          string `json:"refresh_token"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
		Scope                 string `json:"scope"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/open-apis/authen/v2/oauth/token", "", reqBody, &resp); err != nil {
		return FeishuUserToken{}, err
	}
	if resp.Code != 0 || resp.Error != "" || resp.AccessToken == "" {
		return FeishuUserToken{}, newError(ErrFeishuUnreachable,
			fmt.Sprintf("feishu token exchange failed (code=%d, error=%s)", resp.Code, resp.Error), nil)
	}
	now := c.now().UTC()
	expIn := resp.ExpiresIn
	if expIn <= 0 {
		expIn = 7200
	}
	refExpIn := resp.RefreshTokenExpiresIn
	if refExpIn <= 0 {
		refExpIn = 30 * 24 * 3600
	}
	return FeishuUserToken{
		AccessToken:      resp.AccessToken,
		RefreshToken:     resp.RefreshToken,
		ExpiresAt:        now.Add(time.Duration(expIn) * time.Second),
		RefreshExpiresAt: now.Add(time.Duration(refExpIn) * time.Second),
		Scope:            resp.Scope,
	}, nil
}

// GetUserInfo fetches the authenticated Feishu user's identity and contact fields.
func (c *HTTPFeishuClient) GetUserInfo(ctx context.Context, userAccessToken string) (FeishuUserInfo, error) {
	if userAccessToken == "" {
		return FeishuUserInfo{}, newError(ErrInvalidArgument, "feishu user access token is required", nil)
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			OpenID          string `json:"open_id"`
			UnionID         string `json:"union_id"`
			Name            string `json:"name"`
			EnName          string `json:"en_name"`
			Email           string `json:"email"`
			EnterpriseEmail string `json:"enterprise_email"`
			Locale          string `json:"locale"`
			DepartmentID    string `json:"open_department_id"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/open-apis/authen/v1/user_info", userAccessToken, nil, &resp); err != nil {
		return FeishuUserInfo{}, err
	}
	if resp.Code != 0 || resp.Data.OpenID == "" {
		return FeishuUserInfo{}, newError(ErrFeishuUnreachable,
			fmt.Sprintf("feishu user_info failed (code=%d)", resp.Code), nil)
	}
	name := strings.TrimSpace(resp.Data.Name)
	if name == "" {
		name = strings.TrimSpace(resp.Data.EnName)
	}
	email := strings.TrimSpace(resp.Data.EnterpriseEmail)
	if email == "" {
		email = strings.TrimSpace(resp.Data.Email)
	}
	return FeishuUserInfo{
		OpenID:       resp.Data.OpenID,
		UnionID:      resp.Data.UnionID,
		Name:         name,
		Email:        email,
		DepartmentID: resp.Data.DepartmentID,
		Locale:       NormalizeLocale(resp.Data.Locale),
	}, nil
}

// ListOrgUsers fetches all users from Feishu's tenant directory for the 30-minute org sync.
func (c *HTTPFeishuClient) ListOrgUsers(ctx context.Context) ([]FeishuUserInfo, error) {
	tenantTok, err := c.fetchTenantAccessToken(ctx)
	if err != nil {
		return nil, err
	}
	var out []FeishuUserInfo
	pageToken := ""
	for page := 0; page < feishuMaxOrgPages; page++ {
		path := "/open-apis/contact/v3/users?user_id_type=open_id&department_id_type=open_department_id&page_size=50"
		if pageToken != "" {
			path += "&page_token=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				HasMore   bool   `json:"has_more"`
				PageToken string `json:"page_token"`
				Items     []struct {
					OpenID          string   `json:"open_id"`
					UnionID         string   `json:"union_id"`
					Name            string   `json:"name"`
					EnName          string   `json:"en_name"`
					Email           string   `json:"email"`
					EnterpriseEmail string   `json:"enterprise_email"`
					DepartmentIDs   []string `json:"department_ids"`
					Status          struct {
						IsFrozen   bool `json:"is_frozen"`
						IsResigned bool `json:"is_resigned"`
						IsExited   bool `json:"is_exited"`
					} `json:"status"`
				} `json:"items"`
			} `json:"data"`
		}
		if err := c.doJSON(ctx, http.MethodGet, path, tenantTok, nil, &resp); err != nil {
			return nil, err
		}
		if resp.Code != 0 {
			return nil, newError(ErrFeishuUnreachable, fmt.Sprintf("feishu contact list failed (code=%d)", resp.Code), nil)
		}
		for _, item := range resp.Data.Items {
			name := strings.TrimSpace(item.Name)
			if name == "" {
				name = strings.TrimSpace(item.EnName)
			}
			email := strings.TrimSpace(item.EnterpriseEmail)
			if email == "" {
				email = strings.TrimSpace(item.Email)
			}
			deptID := ""
			if len(item.DepartmentIDs) > 0 {
				deptID = item.DepartmentIDs[0]
			}
			out = append(out, FeishuUserInfo{
				OpenID:       item.OpenID,
				UnionID:      item.UnionID,
				Name:         name,
				Email:        email,
				DepartmentID: deptID,
				IsResigned:   item.Status.IsResigned,
				IsDeleted:    item.Status.IsExited,
			})
		}
		if !resp.Data.HasMore || resp.Data.PageToken == "" {
			break
		}
		pageToken = resp.Data.PageToken
	}
	return out, nil
}

// FeishuContactSearchResult is one contact returned by SearchUsers or BatchGetUsersByEmail.
type FeishuContactSearchResult struct {
	OpenID         string
	UnionID        string
	Name           string
	EnName         string
	Email          string
	DepartmentID   string
	DepartmentName string
}

// SearchUsers searches Feishu tenant contacts by name or email via /open-apis/search/v1/user (WP-181).
func (c *HTTPFeishuClient) SearchUsers(ctx context.Context, query string) ([]FeishuContactSearchResult, error) {
	tenantTok, err := c.fetchTenantAccessToken(ctx)
	if err != nil {
		return nil, err
	}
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
	if err := c.doJSON(ctx, http.MethodGet, path, tenantTok, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, newError(ErrFeishuUnreachable, fmt.Sprintf("feishu user search failed (code=%d)", resp.Code), nil)
	}
	out := make([]FeishuContactSearchResult, 0, len(resp.Data.Users))
	for _, u := range resp.Data.Users {
		deptID := ""
		if len(u.DepartmentIDs) > 0 {
			deptID = u.DepartmentIDs[0]
		}
		name := strings.TrimSpace(u.Name)
		if name == "" {
			name = strings.TrimSpace(u.EnName)
		}
		out = append(out, FeishuContactSearchResult{
			OpenID:         u.OpenID,
			UnionID:        u.UnionID,
			Name:           name,
			EnName:         strings.TrimSpace(u.EnName),
			Email:          strings.TrimSpace(u.Email),
			DepartmentID:   deptID,
			DepartmentName: strings.TrimSpace(u.DepartmentName),
		})
	}
	return out, nil
}

// BatchGetUsersByEmail resolves emails to Feishu open_id and union_id via contact/v3/users/batch_get_id.
func (c *HTTPFeishuClient) BatchGetUsersByEmail(ctx context.Context, emails []string) ([]FeishuContactSearchResult, error) {
	if len(emails) == 0 {
		return nil, nil
	}
	tenantTok, err := c.fetchTenantAccessToken(ctx)
	if err != nil {
		return nil, err
	}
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
	if err := c.doJSON(ctx, http.MethodPost, "/open-apis/contact/v3/users/batch_get_id?user_id_type=open_id",
		tenantTok, map[string]any{"emails": emails}, &resp); err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, newError(ErrFeishuUnreachable, fmt.Sprintf("feishu batch_get_id failed (code=%d)", resp.Code), nil)
	}
	out := make([]FeishuContactSearchResult, 0, len(resp.Data.UserList))
	for _, u := range resp.Data.UserList {
		if strings.TrimSpace(u.OpenID) == "" {
			continue
		}
		out = append(out, FeishuContactSearchResult{
			OpenID:  u.OpenID,
			UnionID: u.UnionID,
			Name:    strings.TrimSpace(u.Name),
			Email:   strings.TrimSpace(u.Email),
		})
	}
	return out, nil
}

// SendInteractiveCard posts a Feishu interactive card message via /open-apis/im/v1/messages (WP-181).
func (c *HTTPFeishuClient) SendInteractiveCard(ctx context.Context, receiveIDType, receiveID string, card map[string]any, uuid string) (string, error) {
	if strings.TrimSpace(receiveID) == "" {
		return "", newError(ErrInvalidArgument, "receive_id is required", nil)
	}
	if strings.TrimSpace(receiveIDType) == "" {
		receiveIDType = "open_id"
	}
	tenantTok, err := c.fetchTenantAccessToken(ctx)
	if err != nil {
		return "", err
	}
	cardJSON, err := json.Marshal(card)
	if err != nil {
		return "", fmt.Errorf("identity: marshal interactive card: %w", err)
	}
	reqBody := map[string]any{
		"receive_id": receiveID,
		"msg_type":   "interactive",
		"content":    string(cardJSON),
	}
	if strings.TrimSpace(uuid) != "" {
		reqBody["uuid"] = uuid
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	path := "/open-apis/im/v1/messages?receive_id_type=" + url.QueryEscape(receiveIDType)
	if err := c.doJSON(ctx, http.MethodPost, path, tenantTok, reqBody, &resp); err != nil {
		return "", err
	}
	if resp.Code != 0 {
		return "", newError(ErrFeishuUnreachable, fmt.Sprintf("feishu send card failed (code=%d)", resp.Code), nil)
	}
	return resp.Data.MessageID, nil
}

// UpdateInteractiveCard updates an existing Feishu interactive card in place via PATCH /open-apis/im/v1/messages/{id}.
func (c *HTTPFeishuClient) UpdateInteractiveCard(ctx context.Context, messageID string, card map[string]any) error {
	if strings.TrimSpace(messageID) == "" {
		return newError(ErrInvalidArgument, "message_id is required", nil)
	}
	tenantTok, err := c.fetchTenantAccessToken(ctx)
	if err != nil {
		return err
	}
	cardJSON, err := json.Marshal(card)
	if err != nil {
		return fmt.Errorf("identity: marshal interactive card update: %w", err)
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	path := "/open-apis/im/v1/messages/" + url.PathEscape(messageID)
	if err := c.doJSON(ctx, http.MethodPatch, path, tenantTok, map[string]any{"content": string(cardJSON)}, &resp); err != nil {
		return err
	}
	if resp.Code != 0 {
		return newError(ErrFeishuUnreachable, fmt.Sprintf("feishu update card failed (code=%d)", resp.Code), nil)
	}
	return nil
}

func (c *HTTPFeishuClient) fetchTenantAccessToken(ctx context.Context) (string, error) {
	if c.appID == "" || c.appSecret == "" {
		return "", newError(ErrInvalidArgument, "feishu app_id and app_secret are required for org sync", nil)
	}
	reqBody := map[string]string{
		"app_id":     c.appID,
		"app_secret": c.appSecret,
	}
	var resp struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/open-apis/auth/v3/tenant_access_token/internal", "", reqBody, &resp); err != nil {
		return "", err
	}
	if resp.Code != 0 || resp.TenantAccessToken == "" {
		return "", newError(ErrFeishuUnreachable, fmt.Sprintf("feishu tenant token failed (code=%d)", resp.Code), nil)
	}
	return resp.TenantAccessToken, nil
}

func (c *HTTPFeishuClient) doJSON(ctx context.Context, method, path, bearer string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("identity: marshal feishu request %s: %w", path, err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, bodyReader)
	if err != nil {
		return newError(ErrFeishuUnreachable, fmt.Sprintf("build feishu request %s", path), err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return newError(ErrFeishuUnreachable, fmt.Sprintf("feishu request %s failed", path), err)
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, feishuMaxResponseBytes))
	if err != nil {
		return newError(ErrFeishuUnreachable, fmt.Sprintf("read feishu response %s", path), err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newError(ErrFeishuUnreachable, fmt.Sprintf("feishu %s returned HTTP %d", path, resp.StatusCode), nil)
	}
	if err := json.Unmarshal(rawResp, out); err != nil {
		return newError(ErrFeishuUnreachable, fmt.Sprintf("decode feishu response %s", path), err)
	}
	return nil
}
