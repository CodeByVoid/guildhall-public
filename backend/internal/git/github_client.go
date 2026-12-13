package git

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

// GitHubClientConfig configures HTTPGitHubClient.
type GitHubClientConfig struct {
	APIBase    string
	HTTPClient *http.Client
}

// HTTPGitHubClient is a lightweight GitHub REST API v3 client using stdlib net/http.
// Non-2xx responses are returned as *outbox.HTTPStatusError so the outbox engine applies C19
// retry/uncertain/failed classification accurately without ever leaking tokens.
type HTTPGitHubClient struct {
	apiBase string
	http    *http.Client
}

var _ GitHubClient = (*HTTPGitHubClient)(nil)

// NewHTTPGitHubClient constructs an HTTPGitHubClient targeting cfg.APIBase (default https://api.github.com).
func NewHTTPGitHubClient(cfg GitHubClientConfig) (*HTTPGitHubClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = defaultGitHubAPIBase
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid GitHub API base %q", ErrInvalidArgument, cfg.APIBase)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultGitHubTimeout}
	}
	return &HTTPGitHubClient{
		apiBase: base,
		http:    hc,
	}, nil
}

// ParseGitHubRepo extracts (owner, repo) from an HTTPS/HTTP/SSH/SCP Git remote URL or "owner/repo" slug.
// Local filesystem paths (starting with '/' or containing more than two segments outside a URL) return ok=false.
func ParseGitHubRepo(raw string) (owner, repo string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false
	}

	// Reject bare local filesystem paths.
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "file://") {
		return "", "", false
	}

	var pathPart string
	switch {
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", "", false
		}
		if u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh" && u.Scheme != "git" {
			return "", "", false
		}
		pathPart = strings.Trim(u.Path, "/")
	case strings.Contains(s, "@") && strings.Contains(s, ":"):
		// SCP-like SSH address: git@github.com:owner/repo.git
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
	// Accept /owner/repo(.git) (or take the trailing two segments for HTTP paths like /git/owner/repo.git).
	if len(parts) > 2 && !strings.Contains(s, "://") && !strings.Contains(s, "@") {
		return "", "", false
	}
	owner = strings.TrimSpace(parts[len(parts)-2])
	repo = strings.TrimSuffix(strings.TrimSpace(parts[len(parts)-1]), ".git")
	if !isValidGitHubSegment(owner) || !isValidGitHubSegment(repo) {
		return "", "", false
	}
	return owner, repo, true
}

func isValidGitHubSegment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	if strings.ContainsAny(s, " \t\r\n/*?\\:@") {
		return false
	}
	return true
}

type wirePullRequest struct {
	Number  int             `json:"number"`
	Title   string          `json:"title"`
	Body    string          `json:"body"`
	State   string          `json:"state"`
	Merged  bool            `json:"merged"`
	Draft   bool            `json:"draft"`
	Head    json.RawMessage `json:"head"`
	Base    json.RawMessage `json:"base"`
	HTMLURL string          `json:"html_url"`
	Labels  []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func decodePRRef(raw json.RawMessage) (ref, sha string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s, ""
		}
		return "", ""
	}
	var obj struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		return obj.Ref, obj.SHA
	}
	return "", ""
}

func (w wirePullRequest) toDomain() GitHubPullRequest {
	headRef, headSHA := decodePRRef(w.Head)
	baseRef, _ := decodePRRef(w.Base)
	labels := make([]string, 0, len(w.Labels))
	for _, l := range w.Labels {
		if l.Name != "" {
			labels = append(labels, l.Name)
		}
	}
	return GitHubPullRequest{
		Number:  w.Number,
		Title:   w.Title,
		Body:    w.Body,
		State:   w.State,
		Merged:  w.Merged,
		Draft:   w.Draft,
		HeadRef: headRef,
		HeadSHA: headSHA,
		BaseRef: baseRef,
		HTMLURL: w.HTMLURL,
		Labels:  labels,
	}
}

// ListOpenPRs returns open pull requests for owner/repo matching headBranch (filtering client-side
// as well as via query parameters so both real GitHub and simple test servers behave identically).
func (c *HTTPGitHubClient) ListOpenPRs(ctx context.Context, token secrets.Secret, owner, repo, headBranch string) ([]GitHubPullRequest, error) {
	q := url.Values{}
	q.Set("state", "open")
	if headBranch != "" {
		q.Set("head", owner+":"+headBranch)
	}
	q.Set("per_page", "100")

	var raw []wirePullRequest
	path := fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(owner), url.PathEscape(repo))
	if err := c.doJSON(ctx, token, http.MethodGet, path, q, nil, &raw); err != nil {
		return nil, err
	}

	out := make([]GitHubPullRequest, 0, len(raw))
	for _, item := range raw {
		pr := item.toDomain()
		if pr.State != "" && !strings.EqualFold(pr.State, "open") {
			continue
		}
		if headBranch != "" && !matchesHeadBranch(pr.HeadRef, owner, headBranch) {
			continue
		}
		out = append(out, pr)
	}
	return out, nil
}

func matchesHeadBranch(actual, owner, want string) bool {
	if actual == want {
		return true
	}
	if actual == owner+":"+want {
		return true
	}
	if _, after, ok := strings.Cut(actual, ":"); ok && after == want {
		return true
	}
	return false
}

// GetPR retrieves a single pull request by number.
func (c *HTTPGitHubClient) GetPR(ctx context.Context, token secrets.Secret, owner, repo string, number int) (GitHubPullRequest, error) {
	var raw wirePullRequest
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	if err := c.doJSON(ctx, token, http.MethodGet, path, nil, nil, &raw); err != nil {
		return GitHubPullRequest{}, err
	}
	return raw.toDomain(), nil
}

// CreatePR opens a new pull request.
func (c *HTTPGitHubClient) CreatePR(ctx context.Context, token secrets.Secret, owner, repo string, in GitHubCreatePRInput) (GitHubPullRequest, error) {
	body := map[string]any{
		"title": in.Title,
		"body":  in.Body,
		"head":  in.Head,
		"base":  in.Base,
		"draft": in.Draft,
	}
	var raw wirePullRequest
	path := fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(owner), url.PathEscape(repo))
	if err := c.doJSON(ctx, token, http.MethodPost, path, nil, body, &raw); err != nil {
		return GitHubPullRequest{}, err
	}
	return raw.toDomain(), nil
}

// UpdatePR updates an existing pull request's title and/or body.
func (c *HTTPGitHubClient) UpdatePR(ctx context.Context, token secrets.Secret, owner, repo string, number int, in GitHubUpdatePRInput) (GitHubPullRequest, error) {
	body := map[string]any{}
	if in.Title != "" {
		body["title"] = in.Title
	}
	if in.Body != "" {
		body["body"] = in.Body
	}
	var raw wirePullRequest
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	if err := c.doJSON(ctx, token, http.MethodPatch, path, nil, body, &raw); err != nil {
		return GitHubPullRequest{}, err
	}
	return raw.toDomain(), nil
}

// AddLabels applies labels to a pull request via the GitHub Issues Labels API.
func (c *HTTPGitHubClient) AddLabels(ctx context.Context, token secrets.Secret, owner, repo string, number int, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/labels", url.PathEscape(owner), url.PathEscape(repo), number)
	return c.doJSON(ctx, token, http.MethodPost, path, nil, map[string]any{"labels": labels}, nil)
}

// CreatePRComment posts a comment on a pull request via the GitHub Issue Comments API.
func (c *HTTPGitHubClient) CreatePRComment(ctx context.Context, token secrets.Secret, owner, repo string, number int, body string) (GitHubPRComment, error) {
	var raw struct {
		ID      int64  `json:"id"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
	}
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", url.PathEscape(owner), url.PathEscape(repo), number)
	if err := c.doJSON(ctx, token, http.MethodPost, path, nil, map[string]any{"body": body}, &raw); err != nil {
		return GitHubPRComment{}, err
	}
	return GitHubPRComment{
		ID:      raw.ID,
		Body:    raw.Body,
		HTMLURL: raw.HTMLURL,
	}, nil
}

// ListPRComments retrieves issue/PR comments (used by read-only outbox Checker).
func (c *HTTPGitHubClient) ListPRComments(ctx context.Context, token secrets.Secret, owner, repo string, number int) ([]GitHubPRComment, error) {
	q := url.Values{}
	q.Set("per_page", "100")
	var raw []struct {
		ID      int64  `json:"id"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
	}
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", url.PathEscape(owner), url.PathEscape(repo), number)
	if err := c.doJSON(ctx, token, http.MethodGet, path, q, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]GitHubPRComment, 0, len(raw))
	for _, item := range raw {
		out = append(out, GitHubPRComment{
			ID:      item.ID,
			Body:    item.Body,
			HTMLURL: item.HTMLURL,
		})
	}
	return out, nil
}

// MergePR merges a pull request via PUT /repos/{owner}/{repo}/pulls/{number}/merge.
func (c *HTTPGitHubClient) MergePR(ctx context.Context, token secrets.Secret, owner, repo string, number int, in GitHubMergePRInput) (GitHubMergeResult, error) {
	body := map[string]any{}
	if in.CommitTitle != "" {
		body["commit_title"] = in.CommitTitle
	}
	if in.CommitMessage != "" {
		body["commit_message"] = in.CommitMessage
	}
	if in.SHA != "" {
		body["sha"] = in.SHA
	}
	if in.MergeMethod != "" {
		body["merge_method"] = in.MergeMethod
	}
	var raw struct {
		Merged  bool   `json:"merged"`
		SHA     string `json:"sha"`
		Message string `json:"message"`
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", url.PathEscape(owner), url.PathEscape(repo), number)
	if err := c.doJSON(ctx, token, http.MethodPut, path, nil, body, &raw); err != nil {
		return GitHubMergeResult{}, err
	}
	return GitHubMergeResult{
		Merged:  raw.Merged,
		SHA:     raw.SHA,
		Message: raw.Message,
	}, nil
}

// ListPRCommits retrieves commits in a pull request via GET /repos/{owner}/{repo}/pulls/{number}/commits.
func (c *HTTPGitHubClient) ListPRCommits(ctx context.Context, token secrets.Secret, owner, repo string, number int) ([]GitHubPRCommit, error) {
	q := url.Values{}
	q.Set("per_page", "100")
	var raw []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
			Author  struct {
				Name  string `json:"name"`
				Email string `json:"email"`
			} `json:"author"`
		} `json:"commit"`
		Author *struct {
			Login string `json:"login"`
		} `json:"author"`
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/commits", url.PathEscape(owner), url.PathEscape(repo), number)
	if err := c.doJSON(ctx, token, http.MethodGet, path, q, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]GitHubPRCommit, 0, len(raw))
	for _, item := range raw {
		login := ""
		if item.Author != nil {
			login = strings.TrimSpace(item.Author.Login)
		}
		out = append(out, GitHubPRCommit{
			SHA:         strings.TrimSpace(item.SHA),
			Message:     item.Commit.Message,
			AuthorName:  strings.TrimSpace(item.Commit.Author.Name),
			AuthorEmail: strings.TrimSpace(item.Commit.Author.Email),
			AuthorLogin: login,
		})
	}
	return out, nil
}

// ListPRReviews retrieves reviews on a pull request via GET /repos/{owner}/{repo}/pulls/{number}/reviews.
func (c *HTTPGitHubClient) ListPRReviews(ctx context.Context, token secrets.Secret, owner, repo string, number int) ([]GitHubPRReview, error) {
	q := url.Values{}
	q.Set("per_page", "100")
	var raw []struct {
		ID   int64 `json:"id"`
		User *struct {
			Login string `json:"login"`
		} `json:"user"`
		State       string `json:"state"`
		CommitID    string `json:"commit_id"`
		SubmittedAt string `json:"submitted_at"`
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", url.PathEscape(owner), url.PathEscape(repo), number)
	if err := c.doJSON(ctx, token, http.MethodGet, path, q, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]GitHubPRReview, 0, len(raw))
	for _, item := range raw {
		login := ""
		if item.User != nil {
			login = strings.TrimSpace(item.User.Login)
		}
		var ts time.Time
		if item.SubmittedAt != "" {
			if parsed, err := time.Parse(time.RFC3339, item.SubmittedAt); err == nil {
				ts = parsed.UTC()
			}
		}
		out = append(out, GitHubPRReview{
			ID:          item.ID,
			UserLogin:   login,
			State:       strings.ToUpper(strings.TrimSpace(item.State)),
			CommitID:    strings.TrimSpace(item.CommitID),
			SubmittedAt: ts,
		})
	}
	return out, nil
}

// CreateCommitStatus posts a commit status check to POST /repos/{owner}/{repo}/statuses/{sha}.
func (c *HTTPGitHubClient) CreateCommitStatus(ctx context.Context, token secrets.Secret, owner, repo, sha string, in GitHubCommitStatusInput) error {
	body := map[string]any{
		"state":       in.State,
		"context":     in.Context,
		"description": in.Description,
	}
	if in.TargetURL != "" {
		body["target_url"] = in.TargetURL
	}
	path := fmt.Sprintf("/repos/%s/%s/statuses/%s", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	return c.doJSON(ctx, token, http.MethodPost, path, nil, body, nil)
}

func (c *HTTPGitHubClient) doJSON(ctx context.Context, token secrets.Secret, method, path string, query url.Values, reqBody any, respOut any) error {
	endpoint := c.apiBase + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		rawReq, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("git: marshal github request %s %s: %w", method, path, err)
		}
		bodyReader = bytes.NewReader(rawReq)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("git: build github request %s %s: %w", method, path, err)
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
		// Preserve underlying network error chain for outbox.classifyError while scrubbing any token.
		if !token.IsEmpty() && strings.Contains(err.Error(), token.Value()) {
			return fmt.Errorf("git: github %s %s: %s", method, path, secrets.ScrubString(err.Error(), token))
		}
		return fmt.Errorf("git: github %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseBytes))
	if err != nil {
		return fmt.Errorf("git: read github response %s %s: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractGitHubErrorMessage(rawResp)
		if !token.IsEmpty() {
			msg = secrets.ScrubString(msg, token)
		}
		return &outbox.HTTPStatusError{
			StatusCode: resp.StatusCode,
			Body:       msg,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	if respOut != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respOut); err != nil {
			return fmt.Errorf("git: decode github response %s %s: %w", method, path, err)
		}
	}
	return nil
}

func extractGitHubErrorMessage(raw []byte) string {
	var body struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &body); err == nil && strings.TrimSpace(body.Message) != "" {
		return strings.TrimSpace(body.Message)
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) > 512 {
		trimmed = trimmed[:512]
	}
	return trimmed
}

func parseRetryAfter(hdr string) time.Duration {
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
