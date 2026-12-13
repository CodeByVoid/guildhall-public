package testkit

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// GitHubMintedToken records an installation access token minted via
// POST /app/installations/{installation_id}/access_tokens.
type GitHubMintedToken struct {
	InstallationID int64
	Token          string
	Repositories   []string
	Permissions    map[string]string
	ExpiresAt      time.Time
}

// GitHubRepo represents a repository stored in FakeGitHub.
type GitHubRepo struct {
	Owner         string
	Name          string
	DefaultBranch string
	Private       bool
	Branches      map[string]string // branch -> commit SHA
}

// GitHubPullRequest represents a pull request in FakeGitHub.
type GitHubPullRequest struct {
	Number  int      `json:"number"`
	Owner   string   `json:"owner"`
	Repo    string   `json:"repo"`
	Title   string   `json:"title"`
	Body    string   `json:"body"`
	Head    string   `json:"head"`
	Base    string   `json:"base"`
	State   string   `json:"state"` // "open", "closed", "merged"
	Merged  bool     `json:"merged"`
	HTMLURL string   `json:"html_url"`
	Reviews []string `json:"reviews"`
}

// GitHubCommitStatus records a commit status posted to /repos/{owner}/{repo}/statuses/{sha}.
type GitHubCommitStatus struct {
	Owner       string
	Repo        string
	SHA         string
	State       string // "success", "failure", "pending", "error"
	Context     string
	Description string
}

// GitHubWorkflowRun represents a V6 GitHub Actions cloud runner workflow run (R42).
type GitHubWorkflowRun struct {
	ID           int64             `json:"id"`
	Owner        string            `json:"owner"`
	Repo         string            `json:"repo"`
	WorkflowID   string            `json:"workflow_id"`
	Ref          string            `json:"ref"`
	Inputs       map[string]string `json:"inputs,omitempty"`
	Status       string            `json:"status"`     // "queued", "in_progress", "completed"
	Conclusion   string            `json:"conclusion"` // "", "success", "failure", "cancelled"
	Labels       []string          `json:"labels,omitempty"`
	QueueSeconds int64             `json:"queue_seconds"`
	RunSeconds   int64             `json:"run_seconds"`
	Logs         string            `json:"logs"`
	CreatedAt    time.Time         `json:"created_at"`
	UpdatedAt    time.Time         `json:"updated_at"`
	HTMLURL      string            `json:"html_url"`
}

// GitHubRunnerInfo represents a registered Actions runner for a repository.
type GitHubRunnerInfo struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	OS     string   `json:"os"`
	Status string   `json:"status"` // "online", "offline"
	Busy   bool     `json:"busy"`
	Labels []string `json:"labels"`
}

// FakeGitHub is a loopback HTTP server implementing the GitHub REST API endpoints used by Guild Hall:
//   - GitHub App installation token minting (`POST /app/installations/{id}/access_tokens`, R10)
//   - Repositories, branches, pull requests, reviews, merge, commit statuses, and org team members (R10, R44)
//   - V6 GitHub Actions cloud runner dispatch, run polling, log download, cancellation, and runner listing (R42)
type FakeGitHub struct {
	srv *httptest.Server

	mu                sync.Mutex
	clock             func() time.Time
	repos             map[string]*GitHubRepo // "owner/repo"
	prs               map[string][]*GitHubPullRequest
	statuses          []GitHubCommitStatus
	teamMembers       map[string][]string // "org/team" -> logins
	mintedTokens      []GitHubMintedToken
	validTokens       map[string]bool
	runs              map[int64]*GitHubWorkflowRun
	runners           map[string][]GitHubRunnerInfo // "owner/repo"
	defaultRunStatus  string                        // default "completed" or "queued"
	defaultConclusion string                        // default "success"
	defaultRunLogs    string
	defaultQueueSec   int64
	defaultRunSec     int64
	failures          map[string]int // pathPrefix -> HTTP status
	seq               atomic.Int64
	prCounter         atomic.Int64
	runCounter        atomic.Int64
}

// NewFakeGitHub starts a loopback FakeGitHub HTTP server ready for tokens.NewHTTPGitHubAppClient
// and cloud runner / repo / PR tests. Call Close() when finished.
func NewFakeGitHub(clock func() time.Time) *FakeGitHub {
	if clock == nil {
		clock = time.Now
	}
	fg := &FakeGitHub{
		clock:             clock,
		repos:             make(map[string]*GitHubRepo),
		prs:               make(map[string][]*GitHubPullRequest),
		teamMembers:       make(map[string][]string),
		validTokens:       make(map[string]bool),
		runs:              make(map[int64]*GitHubWorkflowRun),
		runners:           make(map[string][]GitHubRunnerInfo),
		defaultRunStatus:  "completed",
		defaultConclusion: "success",
		defaultRunLogs:    "==> Cloud runner smoke test passed\n",
		defaultQueueSec:   4,
		defaultRunSec:     12,
		failures:          make(map[string]int),
	}
	fg.runCounter.Store(1000)
	fg.srv = httptest.NewServer(http.HandlerFunc(fg.serveHTTP))
	return fg
}

// URL returns the loopback HTTP base URL of FakeGitHub (pass directly as tokens.GitHubHTTPConfig.APIBase).
func (g *FakeGitHub) URL() string { return g.srv.URL }

// Close shuts down the underlying httptest.Server.
func (g *FakeGitHub) Close() { g.srv.Close() }

// AddRepo registers a repository in FakeGitHub.
func (g *FakeGitHub) AddRepo(owner, name, defaultBranch string, private bool) {
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	g.mu.Lock()
	g.repos[owner+"/"+name] = &GitHubRepo{
		Owner:         owner,
		Name:          name,
		DefaultBranch: defaultBranch,
		Private:       private,
		Branches:      map[string]string{defaultBranch: "deadbeef00000000000000000000000000000001"},
	}
	g.mu.Unlock()
}

// AddTeamMembers configures the logins returned by GET /orgs/{org}/teams/{slug}/members (R44).
func (g *FakeGitHub) AddTeamMembers(org, teamSlug string, logins []string) {
	g.mu.Lock()
	g.teamMembers[org+"/"+teamSlug] = append([]string(nil), logins...)
	g.mu.Unlock()
}

// AddRunner registers a simulated Actions runner for owner/repo.
func (g *FakeGitHub) AddRunner(owner, repo string, r GitHubRunnerInfo) {
	g.mu.Lock()
	if r.ID == 0 {
		r.ID = g.seq.Add(1)
	}
	if r.Status == "" {
		r.Status = "online"
	}
	key := owner + "/" + repo
	g.runners[key] = append(g.runners[key], r)
	g.mu.Unlock()
}

// SetDefaultWorkflowOutcome configures how newly dispatched Actions workflow runs behave.
func (g *FakeGitHub) SetDefaultWorkflowOutcome(status, conclusion, logs string, queueSec, runSec int64) {
	g.mu.Lock()
	g.defaultRunStatus = status
	g.defaultConclusion = conclusion
	g.defaultRunLogs = logs
	g.defaultQueueSec = queueSec
	g.defaultRunSec = runSec
	g.mu.Unlock()
}

// SetFailure injects an HTTP error status code for any request path starting with pathPrefix.
// Passing status==0 removes the failure.
func (g *FakeGitHub) SetFailure(pathPrefix string, status int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if status == 0 {
		delete(g.failures, pathPrefix)
		return
	}
	g.failures[pathPrefix] = status
}

// CompleteRun updates a tracked workflow run to completed with conclusion and optional logs.
func (g *FakeGitHub) CompleteRun(runID int64, conclusion, logs string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return false
	}
	r.Status = "completed"
	r.Conclusion = conclusion
	if logs != "" {
		r.Logs = logs
	}
	r.UpdatedAt = g.clock().UTC()
	return true
}

// MintedTokens returns a snapshot of all installation tokens minted by FakeGitHub.
func (g *FakeGitHub) MintedTokens() []GitHubMintedToken {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]GitHubMintedToken, len(g.mintedTokens))
	copy(out, g.mintedTokens)
	return out
}

// PullRequests returns a snapshot of pull requests for owner/repo.
func (g *FakeGitHub) PullRequests(owner, repo string) []GitHubPullRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	src := g.prs[owner+"/"+repo]
	out := make([]GitHubPullRequest, 0, len(src))
	for _, pr := range src {
		out = append(out, *pr)
	}
	return out
}

// CommitStatuses returns all recorded commit statuses.
func (g *FakeGitHub) CommitStatuses() []GitHubCommitStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]GitHubCommitStatus, len(g.statuses))
	copy(out, g.statuses)
	return out
}

// DispatchedRuns returns all Actions workflow runs sorted by ID.
func (g *FakeGitHub) DispatchedRuns() []GitHubWorkflowRun {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]GitHubWorkflowRun, 0, len(g.runs))
	for _, r := range g.runs {
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b GitHubWorkflowRun) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return out
}

func (g *FakeGitHub) serveHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	for prefix, st := range g.failures {
		if strings.HasPrefix(r.URL.Path, prefix) {
			g.mu.Unlock()
			writeJSONStatus(w, st, map[string]any{"message": fmt.Sprintf("simulated github HTTP %d", st)})
			return
		}
	}
	g.mu.Unlock()

	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/app/installations/") && strings.HasSuffix(p, "/access_tokens"):
		g.handleMintInstallationToken(w, r)
	case strings.HasPrefix(p, "/repos/"):
		g.handleRepoRoutes(w, r)
	case strings.HasPrefix(p, "/orgs/"):
		g.handleOrgRoutes(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (g *FakeGitHub) handleMintInstallationToken(w http.ResponseWriter, r *http.Request) {
	jwtStr := parseBearer(r.Header.Get("Authorization"))
	// Verify structurally valid 3-part RS256 JWT.
	if parts := strings.Split(jwtStr, "."); len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"message": "invalid GitHub App JWT"})
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/app/installations/")
	trimmed = strings.TrimSuffix(trimmed, "/access_tokens")
	instID, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || instID <= 0 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"message": "invalid installation_id"})
		return
	}
	var req struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)

	tok := fmt.Sprintf("ghs_fake_%d_%d", instID, g.seq.Add(1))
	exp := g.clock().UTC().Add(time.Hour)
	perms := make(map[string]string, len(req.Permissions))
	for k, v := range req.Permissions {
		perms[k] = v
	}

	g.mu.Lock()
	g.validTokens[tok] = true
	g.mintedTokens = append(g.mintedTokens, GitHubMintedToken{
		InstallationID: instID,
		Token:          tok,
		Repositories:   append([]string(nil), req.Repositories...),
		Permissions:    perms,
		ExpiresAt:      exp,
	})
	g.mu.Unlock()

	writeJSONStatus(w, http.StatusCreated, map[string]any{
		"token":       tok,
		"expires_at":  exp.Format(time.RFC3339),
		"permissions": perms,
	})
}

func (g *FakeGitHub) handleRepoRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/repos/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	owner, repo := parts[0], parts[1]
	repoKey := owner + "/" + repo
	sub := parts[2:]

	// GET /repos/{owner}/{repo}
	if len(sub) == 0 && r.Method == http.MethodGet {
		g.mu.Lock()
		rp, ok := g.repos[repoKey]
		g.mu.Unlock()
		if !ok {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"full_name":      repoKey,
			"name":           rp.Name,
			"private":        rp.Private,
			"default_branch": rp.DefaultBranch,
		})
		return
	}

	// GET /repos/{owner}/{repo}/branches/{branch}
	if len(sub) == 2 && sub[0] == "branches" && r.Method == http.MethodGet {
		g.mu.Lock()
		rp, ok := g.repos[repoKey]
		var sha string
		if ok {
			sha = rp.Branches[sub[1]]
		}
		g.mu.Unlock()
		if !ok || sha == "" {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"message": "Branch not found"})
			return
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"name":   sub[1],
			"commit": map[string]any{"sha": sha},
		})
		return
	}

	// Pull requests: /repos/{owner}/{repo}/pulls...
	if len(sub) >= 1 && sub[0] == "pulls" {
		g.handlePullRequests(w, r, owner, repo, sub[1:])
		return
	}

	// Commit statuses: POST /repos/{owner}/{repo}/statuses/{sha}
	if len(sub) == 2 && sub[0] == "statuses" && r.Method == http.MethodPost {
		var req struct {
			State       string `json:"state"`
			Context     string `json:"context"`
			Description string `json:"description"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"message": "invalid json"})
			return
		}
		g.mu.Lock()
		g.statuses = append(g.statuses, GitHubCommitStatus{
			Owner:       owner,
			Repo:        repo,
			SHA:         sub[1],
			State:       req.State,
			Context:     req.Context,
			Description: req.Description,
		})
		g.mu.Unlock()
		writeJSONStatus(w, http.StatusCreated, map[string]any{
			"state":       req.State,
			"context":     req.Context,
			"description": req.Description,
		})
		return
	}

	// V6 GitHub Actions cloud runner routes: /repos/{owner}/{repo}/actions/...
	if len(sub) >= 1 && sub[0] == "actions" {
		g.handleActions(w, r, owner, repo, sub[1:])
		return
	}

	http.NotFound(w, r)
}

func (g *FakeGitHub) handlePullRequests(w http.ResponseWriter, r *http.Request, owner, repo string, sub []string) {
	key := owner + "/" + repo
	switch {
	case len(sub) == 0 && r.Method == http.MethodGet:
		g.mu.Lock()
		list := g.prs[key]
		out := make([]*GitHubPullRequest, len(list))
		copy(out, list)
		g.mu.Unlock()
		writeJSONStatus(w, http.StatusOK, out)

	case len(sub) == 0 && r.Method == http.MethodPost:
		var req struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Head  string `json:"head"`
			Base  string `json:"base"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"message": "invalid json"})
			return
		}
		num := int(g.prCounter.Add(1))
		pr := &GitHubPullRequest{
			Number:  num,
			Owner:   owner,
			Repo:    repo,
			Title:   req.Title,
			Body:    req.Body,
			Head:    req.Head,
			Base:    req.Base,
			State:   "open",
			HTMLURL: fmt.Sprintf("%s/%s/%s/pull/%d", g.srv.URL, owner, repo, num),
		}
		g.mu.Lock()
		g.prs[key] = append(g.prs[key], pr)
		g.mu.Unlock()
		writeJSONStatus(w, http.StatusCreated, pr)

	case len(sub) == 1 && r.Method == http.MethodGet:
		num, _ := strconv.Atoi(sub[0])
		g.mu.Lock()
		var found *GitHubPullRequest
		for _, pr := range g.prs[key] {
			if pr.Number == num {
				cp := *pr
				found = &cp
				break
			}
		}
		g.mu.Unlock()
		if found == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"message": "PR not found"})
			return
		}
		writeJSONStatus(w, http.StatusOK, found)

	case len(sub) == 2 && sub[1] == "reviews" && r.Method == http.MethodPost:
		num, _ := strconv.Atoi(sub[0])
		var req struct {
			Event string `json:"event"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		g.mu.Lock()
		for _, pr := range g.prs[key] {
			if pr.Number == num {
				pr.Reviews = append(pr.Reviews, req.Event)
				g.mu.Unlock()
				writeJSONStatus(w, http.StatusOK, map[string]any{"state": req.Event})
				return
			}
		}
		g.mu.Unlock()
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"message": "PR not found"})

	case len(sub) == 2 && sub[1] == "merge" && r.Method == http.MethodPut:
		num, _ := strconv.Atoi(sub[0])
		g.mu.Lock()
		for _, pr := range g.prs[key] {
			if pr.Number == num {
				pr.Merged = true
				pr.State = "closed"
				g.mu.Unlock()
				writeJSONStatus(w, http.StatusOK, map[string]any{"merged": true, "sha": "merged0000000000000000000000000000000001"})
				return
			}
		}
		g.mu.Unlock()
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"message": "PR not found"})

	default:
		http.NotFound(w, r)
	}
}

func (g *FakeGitHub) handleActions(w http.ResponseWriter, r *http.Request, owner, repo string, sub []string) {
	key := owner + "/" + repo
	switch {
	// POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches
	case len(sub) == 3 && sub[0] == "workflows" && sub[2] == "dispatches" && r.Method == http.MethodPost:
		var req struct {
			Ref    string            `json:"ref"`
			Inputs map[string]string `json:"inputs"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"message": "invalid dispatch payload"})
			return
		}
		now := g.clock().UTC()
		runID := g.runCounter.Add(1)
		g.mu.Lock()
		run := &GitHubWorkflowRun{
			ID:           runID,
			Owner:        owner,
			Repo:         repo,
			WorkflowID:   sub[1],
			Ref:          req.Ref,
			Inputs:       req.Inputs,
			Status:       g.defaultRunStatus,
			Conclusion:   g.defaultConclusion,
			QueueSeconds: g.defaultQueueSec,
			RunSeconds:   g.defaultRunSec,
			Logs:         g.defaultRunLogs,
			CreatedAt:    now,
			UpdatedAt:    now,
			HTMLURL:      fmt.Sprintf("%s/%s/%s/actions/runs/%d", g.srv.URL, owner, repo, runID),
		}
		if run.Status != "completed" {
			run.Conclusion = ""
		}
		g.runs[runID] = run
		g.mu.Unlock()
		w.Header().Set("X-Fake-Workflow-Run-Id", strconv.FormatInt(runID, 10))
		w.WriteHeader(http.StatusNoContent)

	// GET /repos/{owner}/{repo}/actions/runs
	case len(sub) == 1 && sub[0] == "runs" && r.Method == http.MethodGet:
		g.mu.Lock()
		list := make([]*GitHubWorkflowRun, 0)
		for _, run := range g.runs {
			if run.Owner == owner && run.Repo == repo {
				cp := *run
				list = append(list, &cp)
			}
		}
		g.mu.Unlock()
		slices.SortFunc(list, func(a, b *GitHubWorkflowRun) int {
			if a.ID > b.ID {
				return -1
			}
			if a.ID < b.ID {
				return 1
			}
			return 0
		})
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"total_count":   len(list),
			"workflow_runs": list,
		})

	// GET /repos/{owner}/{repo}/actions/runs/{run_id}
	case len(sub) == 2 && sub[0] == "runs" && r.Method == http.MethodGet:
		id, _ := strconv.ParseInt(sub[1], 10, 64)
		g.mu.Lock()
		run, ok := g.runs[id]
		var cp GitHubWorkflowRun
		if ok {
			cp = *run
		}
		g.mu.Unlock()
		if !ok {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"message": "workflow run not found"})
			return
		}
		writeJSONStatus(w, http.StatusOK, cp)

	// GET /repos/{owner}/{repo}/actions/runs/{run_id}/logs
	case len(sub) == 3 && sub[0] == "runs" && sub[2] == "logs" && r.Method == http.MethodGet:
		id, _ := strconv.ParseInt(sub[1], 10, 64)
		g.mu.Lock()
		run, ok := g.runs[id]
		var logs string
		if ok {
			logs = run.Logs
		}
		g.mu.Unlock()
		if !ok {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"message": "workflow run not found"})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, logs)

	// POST /repos/{owner}/{repo}/actions/runs/{run_id}/cancel
	case len(sub) == 3 && sub[0] == "runs" && sub[2] == "cancel" && r.Method == http.MethodPost:
		id, _ := strconv.ParseInt(sub[1], 10, 64)
		g.mu.Lock()
		run, ok := g.runs[id]
		if ok {
			run.Status = "completed"
			run.Conclusion = "cancelled"
			run.UpdatedAt = g.clock().UTC()
		}
		g.mu.Unlock()
		if !ok {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"message": "workflow run not found"})
			return
		}
		w.WriteHeader(http.StatusAccepted)

	// GET /repos/{owner}/{repo}/actions/runners
	case len(sub) == 1 && sub[0] == "runners" && r.Method == http.MethodGet:
		g.mu.Lock()
		src := g.runners[key]
		out := make([]GitHubRunnerInfo, len(src))
		copy(out, src)
		g.mu.Unlock()
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"total_count": len(out),
			"runners":     out,
		})

	default:
		http.NotFound(w, r)
	}
}

func (g *FakeGitHub) handleOrgRoutes(w http.ResponseWriter, r *http.Request) {
	// GET /orgs/{org}/teams/{slug}/members
	rest := strings.TrimPrefix(r.URL.Path, "/orgs/")
	parts := strings.Split(rest, "/")
	if len(parts) == 4 && parts[1] == "teams" && parts[3] == "members" && r.Method == http.MethodGet {
		key := parts[0] + "/" + parts[2]
		g.mu.Lock()
		logins := append([]string(nil), g.teamMembers[key]...)
		g.mu.Unlock()
		out := make([]map[string]any, 0, len(logins))
		for _, login := range logins {
			out = append(out, map[string]any{"login": login})
		}
		writeJSONStatus(w, http.StatusOK, out)
		return
	}
	http.NotFound(w, r)
}
