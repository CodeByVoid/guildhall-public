package cloudrunner

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
)

// DefaultGitHubAPIBase is the production GitHub REST API base URL.
const DefaultGitHubAPIBase = "https://api.github.com"

const (
	maxGitHubJSONBytes = 4 << 20  // 4 MiB cap on REST JSON bodies
	maxGitHubLogBytes  = 16 << 20 // 16 MiB cap on extracted workflow run logs
)

// GitHubActionsDriver implements ProviderDriver against the GitHub Actions REST API
// (Master Plan Part 20 C12, Part 23·A3, WP-191, WP-503).
type GitHubActionsDriver struct {
	apiBase          string
	workflowID       string
	workflowRef      string
	maxArtifactBytes int64
	client           *http.Client
	now              func() time.Time
}

// GitHubDriverOptions configures GitHubActionsDriver.
type GitHubDriverOptions struct {
	APIBase          string
	WorkflowID       string
	WorkflowRef      string
	MaxArtifactBytes int64
	HTTPClient       *http.Client
	Now              func() time.Time
}

// NewGitHubActionsDriver constructs a GitHubActionsDriver.
func NewGitHubActionsDriver(opts GitHubDriverOptions) *GitHubActionsDriver {
	base := strings.TrimRight(strings.TrimSpace(opts.APIBase), "/")
	if base == "" {
		base = DefaultGitHubAPIBase
	}
	wf := strings.TrimSpace(opts.WorkflowID)
	if wf == "" {
		wf = DefaultWorkflowID
	}
	wfRef := strings.TrimSpace(opts.WorkflowRef)
	if wfRef == "" {
		wfRef = "main"
	}
	maxArt := opts.MaxArtifactBytes
	if maxArt <= 0 {
		maxArt = 100 << 20
	}
	cl := opts.HTTPClient
	if cl == nil {
		cl = &http.Client{Timeout: 30 * time.Second}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &GitHubActionsDriver{
		apiBase:          base,
		workflowID:       wf,
		workflowRef:      wfRef,
		maxArtifactBytes: maxArt,
		client:           cl,
		now:              nowFn,
	}
}

// Provider returns ProviderGitHubActions.
func (d *GitHubActionsDriver) Provider() Provider { return ProviderGitHubActions }

// CheckAccess verifies that cfg.Token can read cfg.Repository via GET /repos/{owner}/{repo}
// and optionally inspects registered Actions runners when accessible.
func (d *GitHubActionsDriver) CheckAccess(ctx context.Context, cfg DriverConfig) (RepoCheckResult, error) {
	owner, repo, err := ValidateGitHubRepository(cfg.Repository)
	if err != nil {
		return RepoCheckResult{}, err
	}
	repoURL := fmt.Sprintf("%s/repos/%s/%s", d.apiBase, url.PathEscape(owner), url.PathEscape(repo))
	body, status, err := d.doRequest(ctx, http.MethodGet, repoURL, cfg.Token, nil)
	if err != nil {
		return RepoCheckResult{}, fmt.Errorf("github_actions check repository: %w", err)
	}
	if status != http.StatusOK {
		return RepoCheckResult{}, fmt.Errorf("github_actions repository check returned HTTP %d: %s", status, extractGitHubMessage(body, cfg.Token))
	}

	var repoResp struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
		Private       bool   `json:"private"`
	}
	if err := json.Unmarshal(body, &repoResp); err != nil {
		return RepoCheckResult{}, fmt.Errorf("github_actions decode repository response: %w", err)
	}

	res := RepoCheckResult{
		Repository:    owner + "/" + repo,
		DefaultBranch: repoResp.DefaultBranch,
		Private:       repoResp.Private,
	}
	if res.DefaultBranch == "" {
		res.DefaultBranch = d.workflowRef
	}

	// Best-effort read of /actions/runners to surface any self-hosted runner labels.
	runnersURL := fmt.Sprintf("%s/repos/%s/%s/actions/runners", d.apiBase, url.PathEscape(owner), url.PathEscape(repo))
	if rBody, rStatus, rErr := d.doRequest(ctx, http.MethodGet, runnersURL, cfg.Token, nil); rErr == nil && rStatus == http.StatusOK {
		var rList struct {
			Runners []struct {
				Labels []any `json:"labels"`
			} `json:"runners"`
		}
		if json.Unmarshal(rBody, &rList) == nil {
			seen := make(map[string]bool)
			for _, rn := range rList.Runners {
				for _, rawLbl := range rn.Labels {
					var name string
					switch v := rawLbl.(type) {
					case string:
						name = strings.TrimSpace(v)
					case map[string]any:
						if s, ok := v["name"].(string); ok {
							name = strings.TrimSpace(s)
						}
					}
					if name != "" && !seen[strings.ToLower(name)] {
						seen[strings.ToLower(name)] = true
						res.RunnerLabels = append(res.RunnerLabels, name)
					}
				}
			}
		}
	}
	return res, nil
}

// Dispatch triggers a GitHub Actions workflow_dispatch event and locates the resulting workflow run ID.
func (d *GitHubActionsDriver) Dispatch(ctx context.Context, cfg DriverConfig, req DispatchRequest) (RunRef, error) {
	owner, repo, err := ValidateGitHubRepository(cfg.Repository)
	if err != nil {
		return RunRef{}, err
	}
	wfID := strings.TrimSpace(cfg.WorkflowID)
	if wfID == "" {
		wfID = d.workflowID
	}
	wfRef := strings.TrimSpace(req.WorkflowRef)
	if wfRef == "" {
		wfRef = d.workflowRef
	}

	labels := req.Labels
	if len(labels) == 0 {
		labels = cfg.Labels
	}
	srcRepo := strings.TrimSpace(req.SourceRepo)
	if srcRepo == "" {
		srcRepo = owner + "/" + repo
	}
	inputs := map[string]string{
		"repo":          srcRepo,
		"ref":           req.Ref,
		"sha":           req.CommitSHA,
		"job_id":        req.JobID,
		"cmd":           req.Command,
		"runner_labels": strings.Join(labels, ","),
		"is_test":       strconv.FormatBool(req.IsTest),
	}
	if strings.TrimSpace(req.CwdRel) != "" {
		inputs["cwd_rel"] = req.CwdRel
	}
	payload, err := json.Marshal(map[string]any{
		"ref":    wfRef,
		"inputs": inputs,
	})
	if err != nil {
		return RunRef{}, fmt.Errorf("github_actions encode workflow_dispatch: %w", err)
	}

	dispatchTime := d.now().UTC()
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/actions/workflows/%s/dispatches",
		d.apiBase, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(wfID),
	)
	hdr, body, status, err := d.doRequestWithHeader(ctx, http.MethodPost, endpoint, cfg.Token, payload)
	if err != nil {
		return RunRef{}, fmt.Errorf("github_actions workflow_dispatch: %w", err)
	}
	if status != http.StatusNoContent && status != http.StatusOK && status != http.StatusCreated && status != http.StatusAccepted {
		return RunRef{}, fmt.Errorf("github_actions workflow_dispatch returned HTTP %d: %s", status, extractGitHubMessage(body, cfg.Token))
	}

	// Fast path: fake server or custom webhook returning run ID directly in header.
	if runID := strings.TrimSpace(hdr.Get("X-Fake-Workflow-Run-Id")); runID != "" {
		return RunRef{
			Provider:   ProviderGitHubActions,
			Repository: owner + "/" + repo,
			RunID:      runID,
			Dispatched: dispatchTime,
		}, nil
	}
	if runID := strings.TrimSpace(hdr.Get("X-Workflow-Run-Id")); runID != "" {
		return RunRef{
			Provider:   ProviderGitHubActions,
			Repository: owner + "/" + repo,
			RunID:      runID,
			Dispatched: dispatchTime,
		}, nil
	}

	// Standard GitHub Actions path: list recent workflow runs to locate the dispatched run.
	runID, htmlURL, err := d.findDispatchedRun(ctx, owner, repo, cfg.Token, req.JobID, dispatchTime)
	if err != nil {
		return RunRef{}, err
	}
	return RunRef{
		Provider:   ProviderGitHubActions,
		Repository: owner + "/" + repo,
		RunID:      runID,
		HTMLURL:    htmlURL,
		Dispatched: dispatchTime,
	}, nil
}

func (d *GitHubActionsDriver) findDispatchedRun(
	ctx context.Context,
	owner, repo, token, jobID string,
	dispatchedAt time.Time,
) (string, string, error) {
	runsURL := fmt.Sprintf(
		"%s/repos/%s/%s/actions/runs?event=workflow_dispatch&per_page=20",
		d.apiBase, url.PathEscape(owner), url.PathEscape(repo),
	)
	body, status, err := d.doRequest(ctx, http.MethodGet, runsURL, token, nil)
	if err != nil {
		return "", "", fmt.Errorf("github_actions list workflow runs: %w", err)
	}
	if status != http.StatusOK {
		return "", "", fmt.Errorf("github_actions list workflow runs returned HTTP %d: %s", status, extractGitHubMessage(body, token))
	}

	var resp struct {
		WorkflowRuns []struct {
			ID        int64             `json:"id"`
			Inputs    map[string]string `json:"inputs"`
			CreatedAt time.Time         `json:"created_at"`
			HTMLURL   string            `json:"html_url"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", "", fmt.Errorf("github_actions decode workflow runs: %w", err)
	}
	if len(resp.WorkflowRuns) == 0 {
		return "", "", errors.New("github_actions workflow_dispatch created no visible workflow run")
	}

	// Prefer exact inputs.job_id match when available.
	if jobID != "" {
		for _, r := range resp.WorkflowRuns {
			if r.Inputs != nil && r.Inputs["job_id"] == jobID {
				return strconv.FormatInt(r.ID, 10), r.HTMLURL, nil
			}
		}
	}

	// Otherwise choose the newest run created at or just before dispatch (allowing small clock skew).
	cutoff := dispatchedAt.Add(-5 * time.Second)
	for _, r := range resp.WorkflowRuns {
		if r.CreatedAt.IsZero() || !r.CreatedAt.Before(cutoff) {
			return strconv.FormatInt(r.ID, 10), r.HTMLURL, nil
		}
	}
	first := resp.WorkflowRuns[0]
	return strconv.FormatInt(first.ID, 10), first.HTMLURL, nil
}

// Poll fetches the current state of ref via GET /repos/{owner}/{repo}/actions/runs/{run_id}.
func (d *GitHubActionsDriver) Poll(ctx context.Context, cfg DriverConfig, ref RunRef) (RunStatus, error) {
	owner, repo, err := ValidateGitHubRepository(ref.Repository)
	if err != nil {
		return RunStatus{}, err
	}
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/actions/runs/%s",
		d.apiBase, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref.RunID),
	)
	body, status, err := d.doRequest(ctx, http.MethodGet, endpoint, cfg.Token, nil)
	if err != nil {
		return RunStatus{}, fmt.Errorf("github_actions poll run %s: %w", ref.RunID, err)
	}
	if status != http.StatusOK {
		return RunStatus{}, fmt.Errorf("github_actions poll run %s returned HTTP %d: %s", ref.RunID, status, extractGitHubMessage(body, cfg.Token))
	}

	var runResp struct {
		ID           int64      `json:"id"`
		Status       string     `json:"status"`
		Conclusion   string     `json:"conclusion"`
		QueueSeconds int64      `json:"queue_seconds"`
		RunSeconds   int64      `json:"run_seconds"`
		CreatedAt    *time.Time `json:"created_at"`
		RunStartedAt *time.Time `json:"run_started_at"`
		UpdatedAt    *time.Time `json:"updated_at"`
		HTMLURL      string     `json:"html_url"`
	}
	if err := json.Unmarshal(body, &runResp); err != nil {
		return RunStatus{}, fmt.Errorf("github_actions decode run %s: %w", ref.RunID, err)
	}

	out := RunStatus{
		Status:       strings.ToLower(strings.TrimSpace(runResp.Status)),
		Conclusion:   strings.ToLower(strings.TrimSpace(runResp.Conclusion)),
		QueueSeconds: runResp.QueueSeconds,
		RunSeconds:   runResp.RunSeconds,
		StartedAt:    runResp.RunStartedAt,
		HTMLURL:      runResp.HTMLURL,
	}
	if out.Status == "completed" && runResp.UpdatedAt != nil {
		t := *runResp.UpdatedAt
		out.CompletedAt = &t
	}
	if out.QueueSeconds == 0 && runResp.RunStartedAt != nil && runResp.CreatedAt != nil {
		if delta := int64(runResp.RunStartedAt.Sub(*runResp.CreatedAt).Seconds()); delta > 0 {
			out.QueueSeconds = delta
		}
	}
	if out.RunSeconds == 0 && out.Status == "completed" && runResp.UpdatedAt != nil {
		base := runResp.RunStartedAt
		if base == nil {
			base = runResp.CreatedAt
		}
		if base != nil {
			if delta := int64(runResp.UpdatedAt.Sub(*base).Seconds()); delta > 0 {
				out.RunSeconds = delta
			}
		}
	}
	return out, nil
}

// Logs downloads workflow run logs via GET /repos/{owner}/{repo}/actions/runs/{run_id}/logs,
// transparently unpacking ZIP log archives or returning plain text, and scrubs any credentials.
func (d *GitHubActionsDriver) Logs(ctx context.Context, cfg DriverConfig, ref RunRef) ([]byte, error) {
	owner, repo, err := ValidateGitHubRepository(ref.Repository)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/actions/runs/%s/logs",
		d.apiBase, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref.RunID),
	)
	raw, status, err := d.doRequestLimited(ctx, http.MethodGet, endpoint, cfg.Token, nil, maxGitHubLogBytes)
	if err != nil {
		return nil, fmt.Errorf("github_actions fetch logs for run %s: %w", ref.RunID, err)
	}
	if status == http.StatusNotFound || status == http.StatusGone {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("github_actions fetch logs for run %s returned HTTP %d: %s", ref.RunID, status, extractGitHubMessage(raw, cfg.Token))
	}
	extracted, err := extractWorkflowLogs(raw, maxGitHubLogBytes)
	if err != nil {
		return nil, fmt.Errorf("github_actions extract logs for run %s: %w", ref.RunID, err)
	}
	return scrubSecretBytes(extracted, cfg.Token), nil
}

// Artifacts lists and downloads non-expired workflow run artifacts via
// GET /repos/{owner}/{repo}/actions/runs/{run_id}/artifacts.
// A 404 response is treated as "no artifacts" so minimal API fakes without an artifacts route succeed.
func (d *GitHubActionsDriver) Artifacts(ctx context.Context, cfg DriverConfig, ref RunRef) ([]DownloadedArtifact, error) {
	owner, repo, err := ValidateGitHubRepository(ref.Repository)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/actions/runs/%s/artifacts",
		d.apiBase, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref.RunID),
	)
	body, status, err := d.doRequest(ctx, http.MethodGet, endpoint, cfg.Token, nil)
	if err != nil {
		return nil, fmt.Errorf("github_actions list artifacts for run %s: %w", ref.RunID, err)
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("github_actions list artifacts for run %s returned HTTP %d: %s", ref.RunID, status, extractGitHubMessage(body, cfg.Token))
	}

	var listResp struct {
		Artifacts []struct {
			ID                 int64  `json:"id"`
			Name               string `json:"name"`
			SizeInBytes        int64  `json:"size_in_bytes"`
			ArchiveDownloadURL string `json:"archive_download_url"`
			Expired            bool   `json:"expired"`
		} `json:"artifacts"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		return nil, fmt.Errorf("github_actions decode artifacts for run %s: %w", ref.RunID, err)
	}
	if len(listResp.Artifacts) == 0 {
		return nil, nil
	}

	out := make([]DownloadedArtifact, 0, len(listResp.Artifacts))
	for _, item := range listResp.Artifacts {
		if item.Expired {
			continue
		}
		if item.SizeInBytes > d.maxArtifactBytes {
			return nil, fmt.Errorf("github_actions artifact %q size %d exceeds limit %d", item.Name, item.SizeInBytes, d.maxArtifactBytes)
		}
		dlURL := strings.TrimSpace(item.ArchiveDownloadURL)
		if dlURL == "" {
			dlURL = fmt.Sprintf(
				"%s/repos/%s/%s/actions/artifacts/%d/zip",
				d.apiBase, url.PathEscape(owner), url.PathEscape(repo), item.ID,
			)
		}
		tok := ""
		if d.sameOrigin(dlURL) {
			tok = cfg.Token
		}
		hdr, data, dlStatus, dlErr := d.doRequestWithHeaderLimited(ctx, http.MethodGet, dlURL, tok, nil, d.maxArtifactBytes)
		if dlErr != nil {
			return nil, fmt.Errorf("github_actions download artifact %q: %w", item.Name, dlErr)
		}
		if dlStatus != http.StatusOK {
			return nil, fmt.Errorf("github_actions download artifact %q returned HTTP %d: %s", item.Name, dlStatus, extractGitHubMessage(data, cfg.Token))
		}
		ct := strings.TrimSpace(hdr.Get("Content-Type"))
		if ct == "" {
			ct = "application/zip"
		}
		out = append(out, DownloadedArtifact{
			Name:        item.Name,
			ContentType: ct,
			Data:        data,
		})
	}
	return out, nil
}

// Cancel requests cancellation via POST /repos/{owner}/{repo}/actions/runs/{run_id}/cancel.
func (d *GitHubActionsDriver) Cancel(ctx context.Context, cfg DriverConfig, ref RunRef) error {
	owner, repo, err := ValidateGitHubRepository(ref.Repository)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/actions/runs/%s/cancel",
		d.apiBase, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref.RunID),
	)
	body, status, err := d.doRequest(ctx, http.MethodPost, endpoint, cfg.Token, nil)
	if err != nil {
		return fmt.Errorf("github_actions cancel run %s: %w", ref.RunID, err)
	}
	if status != http.StatusAccepted && status != http.StatusOK && status != http.StatusConflict {
		return fmt.Errorf("github_actions cancel run %s returned HTTP %d: %s", ref.RunID, status, extractGitHubMessage(body, cfg.Token))
	}
	return nil
}

func (d *GitHubActionsDriver) sameOrigin(rawURL string) bool {
	baseU, err1 := url.Parse(d.apiBase)
	targetU, err2 := url.Parse(rawURL)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(baseU.Scheme, targetU.Scheme) && strings.EqualFold(baseU.Host, targetU.Host)
}

func (d *GitHubActionsDriver) doRequest(ctx context.Context, method, endpoint, token string, body []byte) ([]byte, int, error) {
	_, respBody, status, err := d.doRequestWithHeaderLimited(ctx, method, endpoint, token, body, maxGitHubJSONBytes)
	return respBody, status, err
}

func (d *GitHubActionsDriver) doRequestLimited(ctx context.Context, method, endpoint, token string, body []byte, limit int64) ([]byte, int, error) {
	_, respBody, status, err := d.doRequestWithHeaderLimited(ctx, method, endpoint, token, body, limit)
	return respBody, status, err
}

func (d *GitHubActionsDriver) doRequestWithHeader(ctx context.Context, method, endpoint, token string, body []byte) (http.Header, []byte, int, error) {
	return d.doRequestWithHeaderLimited(ctx, method, endpoint, token, body, maxGitHubJSONBytes)
}

func (d *GitHubActionsDriver) doRequestWithHeaderLimited(
	ctx context.Context,
	method, endpoint, token string,
	body []byte,
	limit int64,
) (http.Header, []byte, int, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, nil, 0, errors.New(scrubSecret(err.Error(), token))
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "guildhall-cloudrunner")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, nil, 0, errors.New(scrubSecret(err.Error(), token))
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, resp.StatusCode, errors.New(scrubSecret(err.Error(), token))
	}
	if int64(len(data)) > limit {
		return resp.Header, nil, resp.StatusCode, fmt.Errorf("response body exceeded %d bytes", limit)
	}
	return resp.Header, data, resp.StatusCode, nil
}

func extractGitHubMessage(body []byte, token string) string {
	var payload struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Message) != "" {
		return scrubSecret(strings.TrimSpace(payload.Message), token)
	}
	trimmed := strings.TrimSpace(string(body))
	if len(trimmed) > 200 {
		trimmed = trimmed[:200]
	}
	return scrubSecret(trimmed, token)
}

func extractWorkflowLogs(raw []byte, maxBytes int64) ([]byte, error) {
	if len(raw) < 4 || !bytes.Equal(raw[:4], []byte{'P', 'K', 0x03, 0x04}) {
		return raw, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return raw, nil
	}
	files := append([]*zip.File(nil), zr.File...)
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })

	var out bytes.Buffer
	var total int64
	for _, f := range files {
		if f.FileInfo().IsDir() {
			continue
		}
		if total >= maxBytes {
			break
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		remaining := maxBytes - total
		chunk, rerr := io.ReadAll(io.LimitReader(rc, remaining))
		_ = rc.Close()
		if rerr != nil {
			return nil, rerr
		}
		if len(chunk) > 0 {
			out.Write(chunk)
			if chunk[len(chunk)-1] != '\n' {
				out.WriteByte('\n')
			}
			total += int64(len(chunk))
		}
	}
	return out.Bytes(), nil
}

func scrubSecret(s, token string) string {
	if s == "" {
		return s
	}
	out := string(buildrun.ScrubLogBytes([]byte(s)))
	if token != "" && strings.Contains(out, token) {
		out = strings.ReplaceAll(out, token, "[REDACTED:TOKEN]")
	}
	return out
}

func scrubSecretBytes(data []byte, token string) []byte {
	if len(data) == 0 {
		return data
	}
	out := buildrun.ScrubLogBytes(data)
	if token != "" && bytes.Contains(out, []byte(token)) {
		out = bytes.ReplaceAll(out, []byte(token), []byte("[REDACTED:TOKEN]"))
	}
	return out
}
