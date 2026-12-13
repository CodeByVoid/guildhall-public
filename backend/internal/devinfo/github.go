//go:build cgo

package devinfo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	defaultGitHubAPIBase   = "https://api.github.com"
	defaultGitHubTimeout   = 30 * time.Second
	maxGitHubResponseBytes = 4 << 20 // 4 MiB
)

// GitHubClientConfig configures HTTPDevinfoGitHubClient.
type GitHubClientConfig struct {
	APIBase    string
	HTTPClient *http.Client
}

// HTTPDevinfoGitHubClient implements DevinfoGitHubClient using stdlib net/http.
// Non-2xx responses are returned as *outbox.HTTPStatusError so C19 retry/uncertain/failed
// classification applies cleanly without ever leaking tokens.
type HTTPDevinfoGitHubClient struct {
	apiBase string
	http    *http.Client
}

var _ DevinfoGitHubClient = (*HTTPDevinfoGitHubClient)(nil)

// NewHTTPDevinfoGitHubClient constructs an HTTPDevinfoGitHubClient targeting cfg.APIBase.
func NewHTTPDevinfoGitHubClient(cfg GitHubClientConfig) (*HTTPDevinfoGitHubClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = defaultGitHubAPIBase
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid GitHub API base %q", ErrInvalidRemoteURL, cfg.APIBase)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultGitHubTimeout}
	}
	return &HTTPDevinfoGitHubClient{
		apiBase: base,
		http:    hc,
	}, nil
}

// ParseGitHubOwnerRepo extracts (owner, repo) from an HTTPS/HTTP/SSH/SCP Git remote URL or "owner/repo" slug.
func ParseGitHubOwnerRepo(raw string) (owner, repo string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "file://") {
		return "", "", false
	}

	var pathPart string
	switch {
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", "", false
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "http", "ssh", "git":
		default:
			return "", "", false
		}
		pathPart = strings.Trim(u.Path, "/")
	case strings.Contains(s, "@") && strings.Contains(s, ":"):
		_, after, found := strings.Cut(s, ":")
		if !found {
			return "", "", false
		}
		pathPart = strings.Trim(after, "/")
	default:
		pathPart = strings.Trim(s, "/")
	}

	parts := strings.Split(pathPart, "/")
	if len(parts) < 2 {
		return "", "", false
	}
	if len(parts) > 2 && !strings.Contains(s, "://") && !strings.Contains(s, "@") {
		return "", "", false
	}
	owner = strings.TrimSpace(parts[len(parts)-2])
	repo = strings.TrimSuffix(strings.TrimSpace(parts[len(parts)-1]), ".git")
	if !isValidSlugSegment(owner) || !isValidSlugSegment(repo) {
		return "", "", false
	}
	return owner, repo, true
}

func isValidSlugSegment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	return !strings.ContainsAny(s, " \t\r\n/*?\\:@")
}

type wirePR struct {
	Number  int             `json:"number"`
	Title   string          `json:"title"`
	Body    string          `json:"body"`
	State   string          `json:"state"`
	Head    json.RawMessage `json:"head"`
	Base    json.RawMessage `json:"base"`
	HTMLURL string          `json:"html_url"`
	Labels  []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func decodePRGitRef(raw json.RawMessage) (ref, sha string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s), ""
		}
		return "", ""
	}
	var obj struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		return strings.TrimSpace(obj.Ref), strings.TrimSpace(obj.SHA)
	}
	return "", ""
}

func (w wirePR) toDomain() PullRequest {
	headRef, headSHA := decodePRGitRef(w.Head)
	baseRef, baseSHA := decodePRGitRef(w.Base)
	labels := make([]string, 0, len(w.Labels))
	for _, l := range w.Labels {
		if l.Name != "" {
			labels = append(labels, l.Name)
		}
	}
	return PullRequest{
		Number:  w.Number,
		Title:   w.Title,
		Body:    w.Body,
		State:   w.State,
		HeadRef: headRef,
		HeadSHA: headSHA,
		BaseRef: baseRef,
		BaseSHA: baseSHA,
		HTMLURL: w.HTMLURL,
		Labels:  labels,
	}
}

// ListOpenPRs retrieves open pull requests for owner/repo (optionally filtered by headBranch).
func (c *HTTPDevinfoGitHubClient) ListOpenPRs(ctx context.Context, token secrets.Secret, owner, repo, headBranch string) ([]PullRequest, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("per_page", "100")
	if headBranch != "" {
		q.Set("head", owner+":"+headBranch)
	}
	var raw []wirePR
	p := fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(owner), url.PathEscape(repo))
	if err := c.doJSON(ctx, token, http.MethodGet, p, q, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]PullRequest, 0, len(raw))
	for _, item := range raw {
		pr := item.toDomain()
		if pr.State != "" && !strings.EqualFold(pr.State, "open") {
			continue
		}
		if headBranch != "" && !matchesPRHeadBranch(pr.HeadRef, owner, headBranch) {
			continue
		}
		out = append(out, pr)
	}
	return out, nil
}

func matchesPRHeadBranch(actual, owner, want string) bool {
	if actual == want || actual == owner+":"+want {
		return true
	}
	if _, after, ok := strings.Cut(actual, ":"); ok && after == want {
		return true
	}
	return false
}

// CreatePR opens a pull request via POST /repos/{owner}/{repo}/pulls.
func (c *HTTPDevinfoGitHubClient) CreatePR(ctx context.Context, token secrets.Secret, owner, repo string, in CreatePRInput) (PullRequest, error) {
	body := map[string]any{
		"title": in.Title,
		"body":  in.Body,
		"head":  in.Head,
		"base":  in.Base,
		"draft": in.Draft,
	}
	var raw wirePR
	p := fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(owner), url.PathEscape(repo))
	if err := c.doJSON(ctx, token, http.MethodPost, p, nil, body, &raw); err != nil {
		return PullRequest{}, err
	}
	return raw.toDomain(), nil
}

// AddLabels applies labels via POST /repos/{owner}/{repo}/issues/{number}/labels.
func (c *HTTPDevinfoGitHubClient) AddLabels(ctx context.Context, token secrets.Secret, owner, repo string, number int, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	p := fmt.Sprintf("/repos/%s/%s/issues/%d/labels", url.PathEscape(owner), url.PathEscape(repo), number)
	return c.doJSON(ctx, token, http.MethodPost, p, nil, map[string]any{"labels": labels}, nil)
}

// CreateCommitStatus posts a commit status check via POST /repos/{owner}/{repo}/statuses/{sha}.
func (c *HTTPDevinfoGitHubClient) CreateCommitStatus(ctx context.Context, token secrets.Secret, owner, repo, sha string, in CommitStatusInput) error {
	body := map[string]any{
		"state":       in.State,
		"context":     in.Context,
		"description": truncateStatusDescription(in.Description),
	}
	if strings.TrimSpace(in.TargetURL) != "" {
		body["target_url"] = strings.TrimSpace(in.TargetURL)
	}
	p := fmt.Sprintf("/repos/%s/%s/statuses/%s", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	return c.doJSON(ctx, token, http.MethodPost, p, nil, body, nil)
}

func (c *HTTPDevinfoGitHubClient) doJSON(ctx context.Context, token secrets.Secret, method, path string, query url.Values, reqBody any, respOut any) error {
	endpoint := c.apiBase + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		rawReq, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("devinfo: marshal github request %s %s: %w", method, path, err)
		}
		bodyReader = bytes.NewReader(rawReq)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("devinfo: build github request %s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "guildhall-hub")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if !token.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+token.Value())
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if !token.IsEmpty() && strings.Contains(err.Error(), token.Value()) {
			return fmt.Errorf("devinfo: github %s %s: %s", method, path, secrets.ScrubString(err.Error(), token))
		}
		return fmt.Errorf("devinfo: github %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseBytes))
	if err != nil {
		return fmt.Errorf("devinfo: read github response %s %s: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractGHError(rawResp)
		if !token.IsEmpty() {
			msg = secrets.ScrubString(msg, token)
		}
		return &outbox.HTTPStatusError{
			StatusCode: resp.StatusCode,
			Body:       msg,
			RetryAfter: parseGHRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	if respOut != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respOut); err != nil {
			return fmt.Errorf("devinfo: decode github response %s %s: %w", method, path, err)
		}
	}
	return nil
}

func extractGHError(raw []byte) string {
	var body struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &body); err == nil && strings.TrimSpace(body.Message) != "" {
		return strings.TrimSpace(body.Message)
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) > 256 {
		trimmed = trimmed[:256]
	}
	return trimmed
}

func parseGHRetryAfter(hdr string) time.Duration {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return 0
	}
	if secs, err := strconv.Atoi(hdr); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if ts, err := http.ParseTime(hdr); err == nil {
		if d := time.Until(ts); d > 0 {
			return d
		}
	}
	return 0
}

func truncateStatusDescription(desc string) string {
	s := strings.TrimSpace(desc)
	if len(s) <= MaxGitHubStatusDescriptionBytes {
		return s
	}
	if MaxGitHubStatusDescriptionBytes <= 3 {
		return s[:MaxGitHubStatusDescriptionBytes]
	}
	return s[:MaxGitHubStatusDescriptionBytes-3] + "..."
}
