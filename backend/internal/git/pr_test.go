package git_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/git"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// ---------- Full Fake GitHub REST API Server for WP-108 ----------

type fakeGHPR struct {
	Number   int
	Title    string
	Body     string
	HeadRef  string
	HeadSHA  string
	BaseRef  string
	State    string // "open", "closed"
	Merged   bool
	Draft    bool
	HTMLURL  string
	Labels   []string
	Commits  []fakeGHCommit
	Reviews  []fakeGHReview
	Comments []fakeGHComment
}

type fakeGHCommit struct {
	SHA         string
	Message     string
	AuthorName  string
	AuthorEmail string
	AuthorLogin string
}

type fakeGHReview struct {
	ID          int64
	UserLogin   string
	State       string
	CommitID    string
	SubmittedAt time.Time
}

type fakeGHComment struct {
	ID      int64
	Body    string
	HTMLURL string
}

type fakeGHStatus struct {
	Owner       string
	Repo        string
	SHA         string
	State       string
	Context     string
	Description string
}

type fakeGHMintedToken struct {
	InstallationID int64
	Token          string
	Repositories   []string
	Permissions    map[string]string
}

type fakeGitHubAPI struct {
	srv *httptest.Server

	mu           sync.Mutex
	minted       []fakeGHMintedToken
	validTokens  map[string]bool
	prs          map[string][]*fakeGHPR // "owner/repo" -> PRs
	statuses     []fakeGHStatus
	branchSHAs   map[string]string // "owner/repo:branch" -> sha
	bareDirs     map[string]string // "owner/repo" -> bare remote path on disk (optional)
	failNext     map[string]int    // "METHOD /path" -> status code (consumed once)
	requestCount map[string]int    // "METHOD /path" -> count
	seq          atomic.Int64
	prSeq        atomic.Int64
	commentSeq   atomic.Int64
	reviewSeq    atomic.Int64
}

func newFakeGitHubAPI(t *testing.T) *fakeGitHubAPI {
	t.Helper()
	fg := &fakeGitHubAPI{
		validTokens:  make(map[string]bool),
		prs:          make(map[string][]*fakeGHPR),
		branchSHAs:   make(map[string]string),
		bareDirs:     make(map[string]string),
		failNext:     make(map[string]int),
		requestCount: make(map[string]int),
	}
	fg.srv = httptest.NewServer(http.HandlerFunc(fg.serveHTTP))
	t.Cleanup(fg.srv.Close)
	return fg
}

func (g *fakeGitHubAPI) URL() string { return g.srv.URL }

func (g *fakeGitHubAPI) AttachBareRepo(ownerRepo, bareDir string) {
	g.mu.Lock()
	g.bareDirs[ownerRepo] = bareDir
	g.mu.Unlock()
}

func (g *fakeGitHubAPI) SetBranchSHA(ownerRepo, branch, sha string) {
	g.mu.Lock()
	g.branchSHAs[ownerRepo+":"+branch] = sha
	g.mu.Unlock()
}

func (g *fakeGitHubAPI) FailNext(method, path string, status int) {
	g.mu.Lock()
	g.failNext[method+" "+path] = status
	g.mu.Unlock()
}

func (g *fakeGitHubAPI) RequestCount(method, path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.requestCount[method+" "+path]
}

func (g *fakeGitHubAPI) IsValidToken(tok string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.validTokens[tok]
}

func (g *fakeGitHubAPI) MintedTokens() []fakeGHMintedToken {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]fakeGHMintedToken, len(g.minted))
	copy(out, g.minted)
	return out
}

func (g *fakeGitHubAPI) AddPRCommit(ownerRepo string, prNumber int, c fakeGHCommit) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, pr := range g.prs[ownerRepo] {
		if pr.Number == prNumber {
			pr.Commits = append(pr.Commits, c)
			if c.SHA != "" {
				pr.HeadSHA = c.SHA
			}
			return
		}
	}
}

func (g *fakeGitHubAPI) AddPRReview(ownerRepo string, prNumber int, login, state string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, pr := range g.prs[ownerRepo] {
		if pr.Number == prNumber {
			pr.Reviews = append(pr.Reviews, fakeGHReview{
				ID:          g.reviewSeq.Add(1),
				UserLogin:   login,
				State:       state,
				CommitID:    pr.HeadSHA,
				SubmittedAt: time.Now().UTC(),
			})
			return
		}
	}
}

func (g *fakeGitHubAPI) PullRequests(ownerRepo string) []fakeGHPR {
	g.mu.Lock()
	defer g.mu.Unlock()
	src := g.prs[ownerRepo]
	out := make([]fakeGHPR, 0, len(src))
	for _, p := range src {
		cp := *p
		cp.Labels = append([]string(nil), p.Labels...)
		cp.Commits = append([]fakeGHCommit(nil), p.Commits...)
		cp.Reviews = append([]fakeGHReview(nil), p.Reviews...)
		cp.Comments = append([]fakeGHComment(nil), p.Comments...)
		out = append(out, cp)
	}
	return out
}

func (g *fakeGitHubAPI) Statuses() []fakeGHStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]fakeGHStatus, len(g.statuses))
	copy(out, g.statuses)
	return out
}

func (g *fakeGitHubAPI) LatestStatus(sha, ctxName string) (fakeGHStatus, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := len(g.statuses) - 1; i >= 0; i-- {
		st := g.statuses[i]
		if st.Context == ctxName && (sha == "" || st.SHA == sha) {
			return st, true
		}
	}
	return fakeGHStatus{}, false
}

func (g *fakeGitHubAPI) serveHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.Path
	g.mu.Lock()
	g.requestCount[key]++
	if code, ok := g.failNext[key]; ok {
		delete(g.failNext, key)
		g.mu.Unlock()
		writeGHJSON(w, code, map[string]any{"message": fmt.Sprintf("injected failure %d", code)})
		return
	}
	g.mu.Unlock()

	p := r.URL.Path
	if r.Method == http.MethodPost && strings.HasPrefix(p, "/app/installations/") && strings.HasSuffix(p, "/access_tokens") {
		g.handleMint(w, r)
		return
	}

	// All /repos/* API routes require a valid installation token minted via /app/installations/...
	tok := strings.TrimPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if !g.IsValidToken(tok) {
		writeGHJSON(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})
		return
	}

	if !strings.HasPrefix(p, "/repos/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(p, "/repos/")
	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		http.NotFound(w, r)
		return
	}
	owner, repo := parts[0], parts[1]
	ownerRepo := owner + "/" + repo
	sub := parts[2:]

	switch sub[0] {
	case "pulls":
		g.handlePulls(w, r, owner, repo, ownerRepo, sub[1:])
	case "issues":
		g.handleIssues(w, r, ownerRepo, sub[1:])
	case "statuses":
		g.handleStatuses(w, r, owner, repo, sub[1:])
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGitHubAPI) handleMint(w http.ResponseWriter, r *http.Request) {
	jwtStr := strings.TrimPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	if parts := strings.Split(jwtStr, "."); len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		writeGHJSON(w, http.StatusUnauthorized, map[string]any{"message": "invalid app jwt"})
		return
	}
	trimmed := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app/installations/"), "/access_tokens")
	instID, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || instID <= 0 {
		writeGHJSON(w, http.StatusBadRequest, map[string]any{"message": "bad installation id"})
		return
	}
	var req struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)

	tok := fmt.Sprintf("ghs_CANARY_INST_%d_%d", instID, g.seq.Add(1))
	exp := time.Now().UTC().Add(time.Hour)
	g.mu.Lock()
	g.validTokens[tok] = true
	g.minted = append(g.minted, fakeGHMintedToken{
		InstallationID: instID,
		Token:          tok,
		Repositories:   append([]string(nil), req.Repositories...),
		Permissions:    req.Permissions,
	})
	g.mu.Unlock()

	writeGHJSON(w, http.StatusCreated, map[string]any{
		"token":       tok,
		"expires_at":  exp.Format(time.RFC3339),
		"permissions": req.Permissions,
	})
}

func (g *fakeGitHubAPI) resolveBranchSHA(ownerRepo, branch string) string {
	if sha := g.branchSHAs[ownerRepo+":"+branch]; sha != "" {
		return sha
	}
	if bareDir := g.bareDirs[ownerRepo]; bareDir != "" {
		out, _, err := runGitCmd(bareDir, nil, "rev-parse", "--verify", "refs/heads/"+branch)
		if err == nil {
			return strings.TrimSpace(out)
		}
	}
	return ""
}

func (g *fakeGitHubAPI) loadCommitsFromBareLocked(ownerRepo, baseRef, headRef string) []fakeGHCommit {
	bareDir := g.bareDirs[ownerRepo]
	if bareDir == "" || headRef == "" {
		return nil
	}
	rangeArg := "refs/heads/" + headRef
	if baseRef != "" {
		if _, _, err := runGitCmd(bareDir, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+baseRef); err == nil {
			rangeArg = "refs/heads/" + baseRef + "..refs/heads/" + headRef
		}
	}
	out, _, err := runGitCmd(bareDir, nil, "rev-list", "--reverse", rangeArg)
	if err != nil {
		return nil
	}
	var commits []fakeGHCommit
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		sha := strings.TrimSpace(line)
		if sha == "" {
			continue
		}
		metaOut, _, merr := runGitCmd(bareDir, nil, "log", "-1", "--format=%an%x00%ae%x00%B", sha)
		if merr != nil {
			continue
		}
		fields := strings.SplitN(metaOut, "\x00", 3)
		if len(fields) != 3 {
			continue
		}
		commits = append(commits, fakeGHCommit{
			SHA:         sha,
			AuthorName:  strings.TrimSpace(fields[0]),
			AuthorEmail: strings.TrimSpace(fields[1]),
			Message:     fields[2],
		})
	}
	return commits
}

func encodeGHPR(pr *fakeGHPR) map[string]any {
	labels := make([]map[string]any, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		labels = append(labels, map[string]any{"name": l})
	}
	return map[string]any{
		"number":   pr.Number,
		"title":    pr.Title,
		"body":     pr.Body,
		"state":    pr.State,
		"merged":   pr.Merged,
		"draft":    pr.Draft,
		"html_url": pr.HTMLURL,
		"head": map[string]any{
			"ref": pr.HeadRef,
			"sha": pr.HeadSHA,
		},
		"base": map[string]any{
			"ref": pr.BaseRef,
		},
		"labels": labels,
	}
}

func (g *fakeGitHubAPI) handlePulls(w http.ResponseWriter, r *http.Request, owner, repo, ownerRepo string, sub []string) {
	switch {
	case len(sub) == 0 && r.Method == http.MethodGet:
		stateFilter := r.URL.Query().Get("state")
		headFilter := r.URL.Query().Get("head")
		g.mu.Lock()
		var out []map[string]any
		for _, pr := range g.prs[ownerRepo] {
			if stateFilter != "" && stateFilter != "all" && !strings.EqualFold(pr.State, stateFilter) {
				continue
			}
			if headFilter != "" && headFilter != pr.HeadRef && headFilter != owner+":"+pr.HeadRef {
				continue
			}
			out = append(out, encodeGHPR(pr))
		}
		g.mu.Unlock()
		if out == nil {
			out = []map[string]any{}
		}
		writeGHJSON(w, http.StatusOK, out)

	case len(sub) == 0 && r.Method == http.MethodPost:
		var req struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Head  string `json:"head"`
			Base  string `json:"base"`
			Draft bool   `json:"draft"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeGHJSON(w, http.StatusBadRequest, map[string]any{"message": "invalid json"})
			return
		}
		num := int(g.prSeq.Add(1))
		g.mu.Lock()
		sha := g.resolveBranchSHA(ownerRepo, req.Head)
		commits := g.loadCommitsFromBareLocked(ownerRepo, req.Base, req.Head)
		if sha == "" && len(commits) > 0 {
			sha = commits[len(commits)-1].SHA
		}
		pr := &fakeGHPR{
			Number:  num,
			Title:   req.Title,
			Body:    req.Body,
			HeadRef: req.Head,
			HeadSHA: sha,
			BaseRef: req.Base,
			State:   "open",
			Draft:   req.Draft,
			HTMLURL: fmt.Sprintf("%s/%s/%s/pull/%d", g.srv.URL, owner, repo, num),
			Commits: commits,
		}
		g.prs[ownerRepo] = append(g.prs[ownerRepo], pr)
		resp := encodeGHPR(pr)
		g.mu.Unlock()
		writeGHJSON(w, http.StatusCreated, resp)

	case len(sub) == 1 && r.Method == http.MethodGet:
		num, _ := strconv.Atoi(sub[0])
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, pr := range g.prs[ownerRepo] {
			if pr.Number == num {
				if sha := g.resolveBranchSHA(ownerRepo, pr.HeadRef); sha != "" && len(pr.Commits) == 0 {
					pr.HeadSHA = sha
				}
				writeGHJSON(w, http.StatusOK, encodeGHPR(pr))
				return
			}
		}
		writeGHJSON(w, http.StatusNotFound, map[string]any{"message": "PR not found"})

	case len(sub) == 1 && r.Method == http.MethodPatch:
		num, _ := strconv.Atoi(sub[0])
		var req struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, pr := range g.prs[ownerRepo] {
			if pr.Number == num {
				if req.Title != "" {
					pr.Title = req.Title
				}
				if req.Body != "" {
					pr.Body = req.Body
				}
				if sha := g.resolveBranchSHA(ownerRepo, pr.HeadRef); sha != "" {
					pr.HeadSHA = sha
				}
				writeGHJSON(w, http.StatusOK, encodeGHPR(pr))
				return
			}
		}
		writeGHJSON(w, http.StatusNotFound, map[string]any{"message": "PR not found"})

	case len(sub) == 2 && sub[1] == "commits" && r.Method == http.MethodGet:
		num, _ := strconv.Atoi(sub[0])
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, pr := range g.prs[ownerRepo] {
			if pr.Number == num {
				out := make([]map[string]any, 0, len(pr.Commits))
				for _, c := range pr.Commits {
					item := map[string]any{
						"sha": c.SHA,
						"commit": map[string]any{
							"message": c.Message,
							"author": map[string]any{
								"name":  c.AuthorName,
								"email": c.AuthorEmail,
							},
						},
					}
					if c.AuthorLogin != "" {
						item["author"] = map[string]any{"login": c.AuthorLogin}
					}
					out = append(out, item)
				}
				writeGHJSON(w, http.StatusOK, out)
				return
			}
		}
		writeGHJSON(w, http.StatusNotFound, map[string]any{"message": "PR not found"})

	case len(sub) == 2 && sub[1] == "reviews" && r.Method == http.MethodGet:
		num, _ := strconv.Atoi(sub[0])
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, pr := range g.prs[ownerRepo] {
			if pr.Number == num {
				out := make([]map[string]any, 0, len(pr.Reviews))
				for _, rev := range pr.Reviews {
					out = append(out, map[string]any{
						"id":           rev.ID,
						"user":         map[string]any{"login": rev.UserLogin},
						"state":        rev.State,
						"commit_id":    rev.CommitID,
						"submitted_at": rev.SubmittedAt.Format(time.RFC3339),
					})
				}
				writeGHJSON(w, http.StatusOK, out)
				return
			}
		}
		writeGHJSON(w, http.StatusNotFound, map[string]any{"message": "PR not found"})

	case len(sub) == 2 && sub[1] == "merge" && r.Method == http.MethodPut:
		num, _ := strconv.Atoi(sub[0])
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, pr := range g.prs[ownerRepo] {
			if pr.Number == num {
				pr.Merged = true
				pr.State = "closed"
				writeGHJSON(w, http.StatusOK, map[string]any{
					"merged":  true,
					"sha":     "merged0000000000000000000000000000000001",
					"message": "Pull Request successfully merged",
				})
				return
			}
		}
		writeGHJSON(w, http.StatusNotFound, map[string]any{"message": "PR not found"})

	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGitHubAPI) handleIssues(w http.ResponseWriter, r *http.Request, ownerRepo string, sub []string) {
	if len(sub) != 2 {
		http.NotFound(w, r)
		return
	}
	num, _ := strconv.Atoi(sub[0])

	switch {
	case sub[1] == "labels" && r.Method == http.MethodPost:
		var req struct {
			Labels []string `json:"labels"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, pr := range g.prs[ownerRepo] {
			if pr.Number == num {
				for _, l := range req.Labels {
					if !slices.Contains(pr.Labels, l) {
						pr.Labels = append(pr.Labels, l)
					}
				}
				writeGHJSON(w, http.StatusOK, pr.Labels)
				return
			}
		}
		writeGHJSON(w, http.StatusNotFound, map[string]any{"message": "Issue not found"})

	case sub[1] == "comments" && r.Method == http.MethodPost:
		var req struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, pr := range g.prs[ownerRepo] {
			if pr.Number == num {
				cid := g.commentSeq.Add(1)
				c := fakeGHComment{
					ID:      cid,
					Body:    req.Body,
					HTMLURL: fmt.Sprintf("%s#issuecomment-%d", pr.HTMLURL, cid),
				}
				pr.Comments = append(pr.Comments, c)
				writeGHJSON(w, http.StatusCreated, map[string]any{
					"id":       c.ID,
					"body":     c.Body,
					"html_url": c.HTMLURL,
				})
				return
			}
		}
		writeGHJSON(w, http.StatusNotFound, map[string]any{"message": "Issue not found"})

	case sub[1] == "comments" && r.Method == http.MethodGet:
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, pr := range g.prs[ownerRepo] {
			if pr.Number == num {
				out := make([]map[string]any, 0, len(pr.Comments))
				for _, c := range pr.Comments {
					out = append(out, map[string]any{
						"id":       c.ID,
						"body":     c.Body,
						"html_url": c.HTMLURL,
					})
				}
				writeGHJSON(w, http.StatusOK, out)
				return
			}
		}
		writeGHJSON(w, http.StatusNotFound, map[string]any{"message": "Issue not found"})

	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGitHubAPI) handleStatuses(w http.ResponseWriter, r *http.Request, owner, repo string, sub []string) {
	if len(sub) != 1 || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	var req struct {
		State       string `json:"state"`
		Context     string `json:"context"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeGHJSON(w, http.StatusBadRequest, map[string]any{"message": "invalid json"})
		return
	}
	g.mu.Lock()
	g.statuses = append(g.statuses, fakeGHStatus{
		Owner:       owner,
		Repo:        repo,
		SHA:         sub[0],
		State:       req.State,
		Context:     req.Context,
		Description: req.Description,
	})
	g.mu.Unlock()
	writeGHJSON(w, http.StatusCreated, map[string]any{
		"state":       req.State,
		"context":     req.Context,
		"description": req.Description,
	})
}

func writeGHJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ---------- Authenticated Pure-Go Git Smart HTTP Server ----------

type authGitHTTPServer struct {
	srv         *httptest.Server
	barePath    string
	repoPath    string // e.g. "/acme/webapp.git"
	validateTok func(string) bool

	mu             sync.Mutex
	receivedUsers  []string
	receivedTokens []string
}

func startAuthGitHTTPServer(t *testing.T, barePath, owner, repo string, validateTok func(string) bool) *authGitHTTPServer {
	t.Helper()
	s := &authGitHTTPServer{
		barePath:    barePath,
		repoPath:    "/" + owner + "/" + repo + ".git",
		validateTok: validateTok,
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *authGitHTTPServer) RemoteURL() string { return s.srv.URL + s.repoPath }

func (s *authGitHTTPServer) ReceivedAuth() (users, toks []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.receivedUsers...), append([]string(nil), s.receivedTokens...)
}

func (s *authGitHTTPServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, s.repoPath+"/") {
		http.NotFound(w, r)
		return
	}
	suffix := strings.TrimPrefix(r.URL.Path, s.repoPath)

	requirePushAuth := suffix == "/git-receive-pack" ||
		(suffix == "/info/refs" && r.URL.Query().Get("service") == "git-receive-pack")

	if requirePushAuth {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || !s.validateTok(pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="Guild Hall Test Git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.mu.Lock()
		s.receivedUsers = append(s.receivedUsers, user)
		s.receivedTokens = append(s.receivedTokens, pass)
		s.mu.Unlock()
	}

	switch suffix {
	case "/info/refs":
		service := r.URL.Query().Get("service")
		var subcmd string
		switch service {
		case "git-upload-pack":
			subcmd = "upload-pack"
		case "git-receive-pack":
			subcmd = "receive-pack"
		default:
			http.Error(w, "unsupported service", http.StatusForbidden)
			return
		}
		cmd := exec.CommandContext(r.Context(), "git", subcmd, "--stateless-rpc", "--advertise-refs", s.barePath)
		out, err := cmd.Output()
		if err != nil {
			http.Error(w, "git advertise failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
		w.Header().Set("Cache-Control", "no-cache")
		pkt := "# service=" + service + "\n"
		_, _ = fmt.Fprintf(w, "%04x%s0000", len(pkt)+4, pkt)
		_, _ = w.Write(out)

	case "/git-upload-pack", "/git-receive-pack":
		service := strings.TrimPrefix(suffix, "/")
		subcmd := strings.TrimPrefix(service, "git-")
		var bodyReader io.Reader = r.Body
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "bad gzip", http.StatusBadRequest)
				return
			}
			defer func() { _ = gz.Close() }()
			bodyReader = gz
		}
		cmd := exec.CommandContext(r.Context(), "git", subcmd, "--stateless-rpc", s.barePath)
		cmd.Stdin = bodyReader
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			http.Error(w, "git rpc failed: "+errBuf.String(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-"+service+"-result")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(outBuf.Bytes())

	default:
		http.NotFound(w, r)
	}
}

// ---------- WP-108 Full Stack Test Harness ----------

type wp108Env struct {
	*testEnv
	ghAPI  *fakeGitHubAPI
	broker *tokens.Broker
	outbox *outbox.Engine
	logBuf *bytes.Buffer
	intSrv *httptest.Server
}

func newWP108Env(t *testing.T, caps limits.Caps, mutateOpts func(*git.Options)) *wp108Env {
	t.Helper()
	ctx := context.Background()
	ghAPI := newFakeGitHubAPI(t)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Build real encrypted secrets.Store + tokens.Broker with R10 `guildhall-hub` App RSA key.
	masterKey := make([]byte, secrets.MasterKeySize)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatalf("rand masterKey: %v", err)
	}
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(t.TempDir(), "secrets"),
		Keychain: secrets.NewMemoryKeychainProvider(masterKey),
		Logger:   logger,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	ghAppClient, err := tokens.NewHTTPGitHubAppClient(tokens.GitHubHTTPConfig{
		APIBase: ghAPI.URL(),
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubAppClient: %v", err)
	}
	broker, err := tokens.New(secStore, tokens.Config{
		GitHubApps: map[tokens.GitHubAppKind]tokens.GitHubAppConfig{
			tokens.GitHubAppHub: {
				AppID:          "1001",
				InstallationID: 77701,
			},
			tokens.GitHubAppDevinfo: {
				AppID:          "2002",
				InstallationID: 88802,
			},
		},
	}, tokens.Deps{
		GitHubAppClient: ghAppClient,
		Logger:          logger,
	})
	if err != nil {
		t.Fatalf("tokens.New: %v", err)
	}
	t.Cleanup(broker.Stop)

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})
	if err := broker.StoreGitHubAppKey(ctx, tokens.GitHubAppHub, secrets.NewSecretBytes(pemBytes)); err != nil {
		t.Fatalf("StoreGitHubAppKey: %v", err)
	}

	base := newTestEnv(t, caps, func(o *git.Options) {
		o.Logger = logger
		o.Tokens = broker
		o.GitHubAPIBase = ghAPI.URL()
		if mutateOpts != nil {
			mutateOpts(o)
		}
	})

	intSrv := httptest.NewServer(base.svc.InternalHandler())
	t.Cleanup(intSrv.Close)
	base.svc.SetInternalURL(intSrv.URL)

	reg := outbox.DefaultRegistry()
	if err := base.svc.RegisterOutboxHandlers(reg); err != nil {
		t.Fatalf("RegisterOutboxHandlers: %v", err)
	}
	ob, err := outbox.New(base.store, outbox.Config{
		Caps:          caps,
		Registry:      reg,
		Locks:         base.locks,
		Audit:         outbox.NewAuditSink(base.audit),
		Logger:        logger,
		RetryMax:      1,
		RetryBackoffs: []time.Duration{5 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	t.Cleanup(ob.Stop)
	base.svc.SetOutbox(ob)

	return &wp108Env{
		testEnv: base,
		ghAPI:   ghAPI,
		broker:  broker,
		outbox:  ob,
		logBuf:  &logBuf,
		intSrv:  intSrv,
	}
}

func seedMemberWithGitHub(t *testing.T, st *store.Store, projectID, threadID, visibility, title, memberID, feishuOpenID, name, email, githubLogin string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT OR IGNORE INTO organization (id, name, kind, created_at)
			VALUES ('org_01TEST', 'Test Org', 'company', ?)`, now); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status)
			VALUES (?, ?, ?, 'zh-Hans', ?, ?, ?, 'active')
			ON CONFLICT(id) DO UPDATE SET
				git_name = excluded.git_name,
				git_email = excluded.git_email,
				github_login = excluded.github_login`,
			memberID, feishuOpenID, name, name, email, githubLogin); err != nil {
			return err
		}
		if projectID != "" {
			if _, err := w.ExecContext(ctx, `
				INSERT OR IGNORE INTO project (id, org_id, name, stage, default_backend, created_at)
				VALUES (?, 'org_01TEST', ?, 'dev', 'hermes', ?)`,
				projectID, projectID, now); err != nil {
				return err
			}
		}
		if threadID != "" {
			if title == "" {
				title = "Site fixes"
			}
			if _, err := w.ExecContext(ctx, `
				INSERT OR IGNORE INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, 'open', ?, ?)`,
				threadID, projectID, visibility, memberID, title, now, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seedMemberWithGitHub: %v", err)
	}
}

func assertNoTokenLeaks(t *testing.T, env *wp108Env, barePath string) {
	t.Helper()
	minted := env.ghAPI.MintedTokens()
	if len(minted) == 0 {
		return
	}
	logs := env.logBuf.String()
	cfgBytes, _ := os.ReadFile(filepath.Join(barePath, "config"))
	cfgText := string(cfgBytes)
	events := env.audSink.Events()
	audJSON, _ := json.Marshal(events)

	for _, mt := range minted {
		if strings.Contains(logs, mt.Token) {
			t.Fatalf("SECURITY LEAK: minted GitHub token %q appeared in slog logs!", mt.Token)
		}
		if strings.Contains(cfgText, mt.Token) {
			t.Fatalf("SECURITY LEAK: minted GitHub token %q appeared in .git/config!", mt.Token)
		}
		if strings.Contains(cfgText, "x-access-token") {
			t.Fatalf("SECURITY LEAK: x-access-token credentials written into .git/config!")
		}
		if strings.Contains(string(audJSON), mt.Token) {
			t.Fatalf("SECURITY LEAK: minted GitHub token %q appeared in audit events!", mt.Token)
		}
	}

	// Verify no ephemeral git-auth-* directories remain under $GH/run/.
	entries, err := os.ReadDir(filepath.Join(env.hubRoot, "run"))
	if err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "git-auth-") {
				t.Fatalf("ephemeral auth dir %s was not cleaned up under $GH/run/", e.Name())
			}
		}
	}
}

// ---------- Tests ----------

func TestOutboxGitPush_AuthenticatedAndRefusesUnrecordedOrStaleLock(t *testing.T) {
	ctx := context.Background()
	env := newWP108Env(t, limits.For(limits.Lean, limits.DiskNormal), nil)

	bareRemote, _ := initBareRemote(t, nil)
	httpGit := startAuthGitHTTPServer(t, bareRemote, "acme", "webapp", env.ghAPI.IsValidToken)
	env.ghAPI.AttachBareRepo("acme/webapp", bareRemote)

	seedMemberWithGitHub(t, env.store, "prj_web", "thr_01PUSH", "shared", "Checkout flow",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_webapp",
		ProjectID:    "prj_web",
		ProjectSlug:  "webapp",
		RemoteURL:    httpGit.RemoteURL(),
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01PUSH",
		ProjectID:    "prj_web",
		ProjectSlug:  "webapp",
		ThreadSlug:   "checkout-flow",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	lockRes := locks.BranchResource(repo.ID, wt.Branch)
	fencingTok, err := env.locks.Acquire(ctx, lockRes, locks.Holder{TurnID: "trn_01PUSH01", PID: 1001})
	if err != nil {
		t.Fatalf("locks.Acquire: %v", err)
	}

	handle, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01PUSH01",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "checkout-flow",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Backend:               "hermes",
		Role:                  "coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          fencingTok,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext: %v", err)
	}

	writeWorktreeFile(t, wt.Path, "checkout.go", "package web\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "checkout.go")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "-m", "feat: add checkout handler")
	sha1 := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))

	// 1. Valid push via outbox -> authenticates over HTTP with freshly minted `guildhall-hub` token.
	var pushSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		pushSE, perr = env.svc.PlanPush(ctx, w, git.PlanPushRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01PUSH01",
			Branch:         wt.Branch,
			FencingToken:   fencingTok,
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanPush: %v", err)
	}

	resSE, err := env.outbox.Execute(ctx, pushSE.ID)
	if err != nil {
		t.Fatalf("outbox.Execute(git.push): %v", err)
	}
	if resSE.State != outbox.StateConfirmed {
		t.Fatalf("git.push state = %s, want Confirmed (result=%q)", resSE.State, resSE.Result)
	}

	// Verify commit landed on the bare remote.
	remoteTip := strings.TrimSpace(mustRunGit(t, bareRemote, nil, "rev-parse", "refs/heads/"+wt.Branch))
	if remoteTip != sha1 {
		t.Fatalf("remote branch tip = %s, want %s", remoteTip, sha1)
	}

	// Verify HTTP server actually received the minted `x-access-token:<ghs_...>` token.
	users, toks := httpGit.ReceivedAuth()
	if len(toks) == 0 || users[0] != "x-access-token" || !strings.HasPrefix(toks[0], "ghs_CANARY_INST_") {
		t.Fatalf("expected authenticated HTTP git push with minted installation token, got users=%v toks=%v", users, toks)
	}

	// Verify R10 single-repo narrow permission minting (`contents: write` on `webapp`).
	minted := env.ghAPI.MintedTokens()
	if len(minted) == 0 || !slices.Equal(minted[0].Repositories, []string{"webapp"}) || minted[0].Permissions["contents"] != "write" {
		t.Fatalf("unexpected minted token scope: %+v", minted)
	}

	// Verify commit_record.pushed_at is populated.
	rec1, err := env.svc.GetCommitRecord(ctx, sha1)
	if err != nil || rec1.PushedAt == nil {
		t.Fatalf("expected pushed_at to be set on commit_record %s, got rec=%+v err=%v", sha1, rec1, err)
	}

	// Verify read-only CheckPush reports Found=true.
	chk, err := env.outbox.CheckSideEffect(ctx, pushSE.ID)
	if err != nil || !chk.Found {
		t.Fatalf("CheckSideEffect(git.push) = %+v, err=%v; want Found=true", chk, err)
	}

	// Verify token never touched .git/config, logs, audit, or leftover $GH/run files.
	assertNoTokenLeaks(t, env, repo.BarePath)

	// 2. Unrecorded commit (--no-verify bypass) MUST be refused by git.push!
	writeWorktreeFile(t, wt.Path, "unrecorded.go", "package web\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "unrecorded.go")
	mustRunGit(t, wt.Path, handle.Env(), "-c", "core.hooksPath=/dev/null", "commit", "-m", "sneaky unrecorded commit")

	var badPushSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		badPushSE, perr = env.svc.PlanPush(ctx, w, git.PlanPushRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01PUSH01",
			Branch:         wt.Branch,
			FencingToken:   fencingTok,
			InitiatorID:    "mem_mia",
			IdemKey:        "push-unrecorded-test",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanPush (unrecorded): %v", err)
	}

	failedSE, execErr := env.outbox.Execute(ctx, badPushSE.ID)
	if !errors.Is(execErr, git.ErrUnrecordedCommit) {
		t.Fatalf("expected ErrUnrecordedCommit, got err=%v state=%s", execErr, failedSE.State)
	}
	if failedSE.State != outbox.StateFailed {
		t.Fatalf("expected Failed state on unrecorded commit, got %s", failedSE.State)
	}
	if gotTip := strings.TrimSpace(mustRunGit(t, bareRemote, nil, "rev-parse", "refs/heads/"+wt.Branch)); gotTip != sha1 {
		t.Fatalf("remote branch advanced despite unrecorded commit: got %s want %s", gotTip, sha1)
	}

	// 3. Stale fencing token MUST be refused by git.push!
	if err := env.locks.Release(ctx, lockRes, fencingTok); err != nil {
		t.Fatalf("locks.Release: %v", err)
	}
	if _, err := env.locks.Acquire(ctx, lockRes, locks.Holder{TurnID: "trn_01PUSH02", PID: 1002}); err != nil {
		t.Fatalf("locks.Acquire(tok2): %v", err)
	}

	var staleSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		staleSE, perr = env.svc.PlanPush(ctx, w, git.PlanPushRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01PUSH01",
			Branch:         wt.Branch,
			FencingToken:   fencingTok, // stale!
			InitiatorID:    "mem_mia",
			IdemKey:        "push-stale-lock-test",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanPush (stale): %v", err)
	}
	staleRes, staleErr := env.outbox.Execute(ctx, staleSE.ID)
	if !errors.Is(staleErr, locks.ErrStaleFencingToken) {
		t.Fatalf("expected ErrStaleFencingToken, got err=%v state=%s", staleErr, staleRes.State)
	}
	if staleRes.State != outbox.StateFailed {
		t.Fatalf("expected Failed state on stale fencing token, got %s", staleRes.State)
	}
}

func TestOutboxOpenPR_TemplateLabelDedupAndPrivateThreadSafety(t *testing.T) {
	ctx := context.Background()
	env := newWP108Env(t, limits.For(limits.Lean, limits.DiskNormal), nil)

	bareRemote, _ := initBareRemote(t, nil)
	env.ghAPI.AttachBareRepo("acme/site", bareRemote)

	seedMemberWithGitHub(t, env.store, "prj_site", "thr_01SITE", "shared", "Site fixes",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")
	seedMemberWithGitHub(t, env.store, "prj_site", "", "shared", "",
		"mem_leo", "ou_leo_02", "Leo Wang", "leo@example.com", "leo-gh")
	seedMemberWithGitHub(t, env.store, "prj_site", "thr_01PRIV", "private", "Secret Acquisition Plan",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_site",
		ProjectID:    "prj_site",
		ProjectSlug:  "site",
		RemoteURL:    bareRemote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	if err := env.svc.SetGitHubRepo(repo.ID, "acme/site"); err != nil {
		t.Fatalf("SetGitHubRepo: %v", err)
	}

	// Shared thread with 2 turns + co-sender -> commit & push.
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01SITE",
		ProjectID:    "prj_site",
		ProjectSlug:  "site",
		ThreadSlug:   "site-fixes",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}
	fTok, err := env.locks.Acquire(ctx, locks.BranchResource(repo.ID, wt.Branch), locks.Holder{TurnID: "trn_01JA01"})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	h1, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01JA01",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "site-fixes",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Cosenders:             []git.CoSender{{MemberID: "mem_leo", Name: "Leo Wang", Email: "leo@example.com"}},
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          fTok,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext 1: %v", err)
	}
	writeWorktreeFile(t, wt.Path, "index.html", "<h1>Fixed</h1>\n")
	mustRunGit(t, wt.Path, h1.Env(), "add", "index.html")
	mustRunGit(t, wt.Path, h1.Env(), "commit", "-m", "fix: repair header layout")

	h2, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01JB02",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "site-fixes",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          fTok,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext 2: %v", err)
	}
	writeWorktreeFile(t, wt.Path, "style.css", "body { margin: 0; }\n")
	mustRunGit(t, wt.Path, h2.Env(), "add", "style.css")
	mustRunGit(t, wt.Path, h2.Env(), "commit", "-m", "style: normalize margin")

	// Push branch first via outbox.
	var pushSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		pushSE, perr = env.svc.PlanPush(ctx, w, git.PlanPushRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01JB02",
			Branch:         wt.Branch,
			FencingToken:   fTok,
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanPush: %v", err)
	}
	if _, err := env.outbox.Execute(ctx, pushSE.ID); err != nil {
		t.Fatalf("Execute git.push: %v", err)
	}

	// Open PR #1 via outbox.
	var openSE1 outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		openSE1, perr = env.svc.PlanOpenPR(ctx, w, git.PlanOpenPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01JB02",
			Branch:         wt.Branch,
			Title:          "Fix header layout and margins",
			Summary:        "Fixes responsive header wrapping and resets body margin.",
			InitiatorID:    "mem_mia",
			IdemKey:        "open-pr-first",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanOpenPR 1: %v", err)
	}
	res1, err := env.outbox.Execute(ctx, openSE1.ID)
	if err != nil || res1.State != outbox.StateConfirmed {
		t.Fatalf("Execute git.open_pr 1: state=%s err=%v", res1.State, err)
	}

	prs := env.ghAPI.PullRequests("acme/site")
	if len(prs) != 1 {
		t.Fatalf("expected 1 PR on fake GitHub, got %d", len(prs))
	}
	pr1 := prs[0]
	for _, want := range []string{
		"Fixes responsive header wrapping",
		"Initiated by: @mia-gh (Mia Zhang) via Guild Hall",
		"Co-senders: @leo-gh",
		"[site-fixes](guildhall://thread/thr_01SITE)",
		"trn_01JA01",
		"trn_01JB02",
	} {
		if !strings.Contains(pr1.Body, want) {
			t.Fatalf("PR body missing %q:\n%s", want, pr1.Body)
		}
	}
	if !slices.Contains(pr1.Labels, git.PRLabelGuildHall) {
		t.Fatalf("expected label %q on PR #1, got %v", git.PRLabelGuildHall, pr1.Labels)
	}

	// Initial commit status `guildhall/non-author-review` must be posted as `pending`.
	st, ok := env.ghAPI.LatestStatus(pr1.HeadSHA, git.StatusContextNonAuthorReview)
	if !ok || st.State != git.ReviewStatePending {
		t.Fatalf("expected initial %s status pending, got ok=%v st=%+v", git.StatusContextNonAuthorReview, ok, st)
	}

	// Deduplication: calling git.open_pr a second time for the same head branch MUST update/return
	// existing PR #1 rather than opening PR #2!
	var openSE2 outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		openSE2, perr = env.svc.PlanOpenPR(ctx, w, git.PlanOpenPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01JB02",
			Branch:         wt.Branch,
			Title:          "Fix header layout and margins (updated)",
			Summary:        "Updated summary after follow-up edits.",
			InitiatorID:    "mem_mia",
			IdemKey:        "open-pr-second",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanOpenPR 2: %v", err)
	}
	res2, err := env.outbox.Execute(ctx, openSE2.ID)
	if err != nil || res2.State != outbox.StateConfirmed {
		t.Fatalf("Execute git.open_pr 2: state=%s err=%v", res2.State, err)
	}
	if !strings.Contains(res2.Result, "existing") {
		t.Fatalf("expected deduplicated summary mentioning existing PR, got %q", res2.Result)
	}
	prsAfter := env.ghAPI.PullRequests("acme/site")
	if len(prsAfter) != 1 {
		t.Fatalf("deduplication failed: expected still 1 PR, got %d", len(prsAfter))
	}
	if prsAfter[0].Title != "Fix header layout and margins (updated)" || !strings.Contains(prsAfter[0].Body, "Updated summary") {
		t.Fatalf("existing PR #1 was not updated on dedup: %+v", prsAfter[0])
	}

	chk, err := env.outbox.CheckSideEffect(ctx, openSE1.ID)
	if err != nil || !chk.Found {
		t.Fatalf("CheckOpenPR = %+v, err=%v; want Found=true", chk, err)
	}

	// Private thread PR: NEVER leak private thread title or deep link!
	privWT, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01PRIV",
		ProjectID:    "prj_site",
		ProjectSlug:  "site",
		ThreadSlug:   "priv-branch",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree(priv): %v", err)
	}
	privTok, err := env.locks.Acquire(ctx, locks.BranchResource(repo.ID, privWT.Branch), locks.Holder{TurnID: "trn_01PRIV01"})
	if err != nil {
		t.Fatalf("Acquire(priv): %v", err)
	}
	hp, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01PRIV01",
		ThreadID:              "thr_01PRIV",
		Private:               true,
		RepositoryID:          repo.ID,
		Branch:                privWT.Branch,
		WorktreePath:          privWT.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          privTok,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext(priv): %v", err)
	}
	writeWorktreeFile(t, privWT.Path, "refactor.go", "package site\n")
	mustRunGit(t, privWT.Path, hp.Env(), "add", "refactor.go")
	mustRunGit(t, privWT.Path, hp.Env(), "commit", "-m", "refactor: internal helper")

	var privOpenSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		privOpenSE, perr = env.svc.PlanOpenPR(ctx, w, git.PlanOpenPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       "thr_01PRIV",
			TurnID:         "trn_01PRIV01",
			Branch:         privWT.Branch,
			Title:          "Refactor internal helper",
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanOpenPR(priv): %v", err)
	}
	if _, err := env.outbox.Execute(ctx, privOpenSE.ID); err != nil {
		t.Fatalf("Execute git.open_pr(priv): %v", err)
	}

	prsFinal := env.ghAPI.PullRequests("acme/site")
	if len(prsFinal) != 2 {
		t.Fatalf("expected 2 PRs (shared + private), got %d", len(prsFinal))
	}
	privBody := prsFinal[1].Body
	if !strings.Contains(privBody, "Thread: private (thr_01PRIV)") {
		t.Fatalf("private PR body missing `Thread: private (thr_01PRIV)`:\n%s", privBody)
	}
	if strings.Contains(privBody, "Secret Acquisition Plan") || strings.Contains(privBody, "guildhall://thread/thr_01PRIV") {
		t.Fatalf("PRIVACY VIOLATION: private thread title or link leaked into PR body:\n%s", privBody)
	}
	assertNoTokenLeaks(t, env, repo.BarePath)
}

func TestOutboxCommentPRAndMergePR_AndCrashNoAutoReplay(t *testing.T) {
	ctx := context.Background()
	env := newWP108Env(t, limits.For(limits.Lean, limits.DiskNormal), nil)

	bareRemote, _ := initBareRemote(t, nil)
	env.ghAPI.AttachBareRepo("acme/api", bareRemote)

	seedMemberWithGitHub(t, env.store, "prj_api", "thr_01API", "shared", "API cleanup",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_api",
		ProjectID:    "prj_api",
		ProjectSlug:  "api",
		RemoteURL:    bareRemote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	if err := env.svc.SetGitHubRepo(repo.ID, "acme/api"); err != nil {
		t.Fatalf("SetGitHubRepo: %v", err)
	}

	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01API",
		ProjectID:    "prj_api",
		ProjectSlug:  "api",
		ThreadSlug:   "api-cleanup",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}
	fTok, err := env.locks.Acquire(ctx, locks.BranchResource(repo.ID, wt.Branch), locks.Holder{TurnID: "trn_01API01"})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// Open PR #1.
	var openSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		openSE, perr = env.svc.PlanOpenPR(ctx, w, git.PlanOpenPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01API01",
			Branch:         wt.Branch,
			Title:          "API cleanup",
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanOpenPR: %v", err)
	}
	if _, err := env.outbox.Execute(ctx, openSE.ID); err != nil {
		t.Fatalf("Execute open_pr: %v", err)
	}

	// Comment on PR #1 via outbox.
	var commentSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		commentSE, perr = env.svc.PlanCommentPR(ctx, w, git.PlanCommentPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			PRNumber:       1,
			Body:           "Build & tests green on lean hub.",
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanCommentPR: %v", err)
	}
	commentDone, err := env.outbox.Execute(ctx, commentSE.ID)
	if err != nil || commentDone.State != outbox.StateConfirmed {
		t.Fatalf("Execute comment_pr: state=%s err=%v", commentDone.State, err)
	}
	chkComment, err := env.outbox.CheckSideEffect(ctx, commentSE.ID)
	if err != nil || !chkComment.Found {
		t.Fatalf("CheckCommentPR = %+v err=%v", chkComment, err)
	}

	// 5xx on git.comment_pr MUST transition to Uncertain immediately with ZERO automatic retries (§0.2 item 10).
	commentPath := "/repos/acme/api/issues/1/comments"
	beforeCount := env.ghAPI.RequestCount(http.MethodPost, commentPath)
	env.ghAPI.FailNext(http.MethodPost, commentPath, http.StatusInternalServerError)

	var uncSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		uncSE, perr = env.svc.PlanCommentPR(ctx, w, git.PlanCommentPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			PRNumber:       1,
			Body:           "Should not be auto-replayed on 500",
			InitiatorID:    "mem_mia",
			IdemKey:        "comment-500-no-replay",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanCommentPR(500): %v", err)
	}
	uncRes, _ := env.outbox.Execute(ctx, uncSE.ID)
	if uncRes.State != outbox.StateUncertain {
		t.Fatalf("expected Uncertain on HTTP 500 (never auto-replayed), got %s", uncRes.State)
	}
	if calls := env.ghAPI.RequestCount(http.MethodPost, commentPath) - beforeCount; calls != 1 {
		t.Fatalf("expected exactly 1 HTTP call on 500 (zero retries), got %d", calls)
	}
	// Resolve the uncertain row by discarding so target repo:rep_api unblocks for merge.
	if _, err := env.outbox.ResolveSideEffect(ctx, uncSE.ID, outbox.ActionDiscard, "mem_mia", "verified not posted"); err != nil {
		t.Fatalf("ResolveSideEffect(discard): %v", err)
	}

	// Merge PR #1 via outbox.
	var mergeSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		mergeSE, perr = env.svc.PlanMergePR(ctx, w, git.PlanMergePRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			Branch:         wt.Branch,
			PRNumber:       1,
			MergeMethod:    "squash",
			FencingToken:   fTok,
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanMergePR: %v", err)
	}
	mergeDone, err := env.outbox.Execute(ctx, mergeSE.ID)
	if err != nil || mergeDone.State != outbox.StateConfirmed {
		t.Fatalf("Execute merge_pr: state=%s err=%v", mergeDone.State, err)
	}

	prRec, err := env.svc.GetPRRecord(ctx, repo.ID, 1)
	if err != nil || prRec.State != git.PRStateMerged {
		t.Fatalf("expected pr_record state=merged, got %+v err=%v", prRec, err)
	}
	chkMerge, err := env.outbox.CheckSideEffect(ctx, mergeSE.ID)
	if err != nil || !chkMerge.Found {
		t.Fatalf("CheckMergePR = %+v err=%v", chkMerge, err)
	}

	// Verify audit actions git.pr_opened, git.pr_commented, git.pr_merged were all recorded.
	actions := make(map[string]bool)
	for _, ev := range env.audSink.Events() {
		actions[ev.Action] = true
	}
	for _, want := range []string{"git.pr_opened", "git.pr_commented", "git.pr_merged"} {
		if !actions[want] {
			t.Fatalf("missing expected audit action %q (got %v)", want, actions)
		}
	}
	assertNoTokenLeaks(t, env, repo.BarePath)
}

// TestNonAuthorReviewCheck_Acceptance directly proves WP-108 Acceptance (Master Plan 9.4, §0.2 item 6):
//   - Initiator (and multi-commit co-initiator / external commit author) approval NEVER satisfies
//     `guildhall/non-author-review` (stays `pending`).
//   - Co-sender approval is controlled by per-repo `count_cosenders` (default false per Q25).
//   - A non-author reviewer's approval flips `guildhall/non-author-review` to `success`.
//   - Per-repository solo mode automatically posts `success` with exact description
//     `"Solo mode: no second reviewer"`, records it in `pr_record`, and audits the setting & check.
func TestNonAuthorReviewCheck_Acceptance(t *testing.T) {
	ctx := context.Background()
	env := newWP108Env(t, limits.For(limits.Lean, limits.DiskNormal), nil)

	bareRemote, _ := initBareRemote(t, nil)
	env.ghAPI.AttachBareRepo("acme/core", bareRemote)

	seedMemberWithGitHub(t, env.store, "prj_core", "thr_01CORE", "shared", "Core refactor",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")
	seedMemberWithGitHub(t, env.store, "prj_core", "", "shared", "",
		"mem_bob", "ou_bob_02", "Bob Chen", "bob@example.com", "bob-gh")
	seedMemberWithGitHub(t, env.store, "prj_core", "", "shared", "",
		"mem_leo", "ou_leo_03", "Leo Wang", "leo@example.com", "leo-gh")
	seedMemberWithGitHub(t, env.store, "prj_core", "", "shared", "",
		"mem_carol", "ou_carol_04", "Carol Lin", "carol@example.com", "carol-gh")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_core",
		ProjectID:    "prj_core",
		ProjectSlug:  "core",
		RemoteURL:    bareRemote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	if err := env.svc.SetGitHubRepo(repo.ID, "acme/core"); err != nil {
		t.Fatalf("SetGitHubRepo: %v", err)
	}

	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01CORE",
		ProjectID:    "prj_core",
		ProjectSlug:  "core",
		ThreadSlug:   "core-refactor",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}
	fTok, err := env.locks.Acquire(ctx, locks.BranchResource(repo.ID, wt.Branch), locks.Holder{TurnID: "trn_01CORE01"})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// Commit 1: initiated by Mia (@mia-gh), co-sender Leo (@leo-gh).
	h1, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01CORE01",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "core-refactor",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Cosenders:             []git.CoSender{{MemberID: "mem_leo", Name: "Leo Wang", Email: "leo@example.com"}},
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          fTok,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext 1: %v", err)
	}
	writeWorktreeFile(t, wt.Path, "engine.go", "package core\n")
	mustRunGit(t, wt.Path, h1.Env(), "add", "engine.go")
	mustRunGit(t, wt.Path, h1.Env(), "commit", "-m", "feat: core engine")

	// Commit 2: initiated by Bob (@bob-gh) on the same thread branch!
	h2, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01CORE02",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "core-refactor",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_bob",
		InitiatorName:         "Bob Chen",
		InitiatorEmail:        "bob@example.com",
		InitiatorFeishuOpenID: "ou_bob_02",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          fTok,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext 2: %v", err)
	}
	writeWorktreeFile(t, wt.Path, "engine_test.go", "package core\n")
	mustRunGit(t, wt.Path, h2.Env(), "add", "engine_test.go")
	mustRunGit(t, wt.Path, h2.Env(), "commit", "-m", "test: core engine unit test")

	// Push both commits and open PR #1.
	var pushSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		pushSE, perr = env.svc.PlanPush(ctx, w, git.PlanPushRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01CORE02",
			Branch:         wt.Branch,
			FencingToken:   fTok,
			InitiatorID:    "mem_bob",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanPush: %v", err)
	}
	if _, err := env.outbox.Execute(ctx, pushSE.ID); err != nil {
		t.Fatalf("Execute git.push: %v", err)
	}

	var openSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		openSE, perr = env.svc.PlanOpenPR(ctx, w, git.PlanOpenPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01CORE02",
			Branch:         wt.Branch,
			Title:          "Core engine refactor",
			InitiatorID:    "mem_bob",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanOpenPR: %v", err)
	}
	if _, err := env.outbox.Execute(ctx, openSE.ID); err != nil {
		t.Fatalf("Execute git.open_pr: %v", err)
	}

	// Simulate an external commit made outside Guild Hall by @dave-gh pushed directly to the PR branch.
	env.ghAPI.AddPRCommit("acme/core", 1, fakeGHCommit{
		SHA:         "e111111111111111111111111111111111111111",
		Message:     "chore: manual tweak outside guild hall",
		AuthorName:  "Dave External",
		AuthorEmail: "dave@external.example",
		AuthorLogin: "dave-gh",
	})

	// 1. Initiator @mia-gh approves -> MUST stay `pending`!
	env.ghAPI.AddPRReview("acme/core", 1, "mia-gh", "APPROVED")
	results, err := env.svc.PollOpenPRReviews(ctx)
	if err != nil || len(results) != 1 {
		t.Fatalf("PollOpenPRReviews(mia): res=%+v err=%v", results, err)
	}
	if results[0].Decision.State != git.ReviewStatePending || !results[0].Decision.InitiatorApproved {
		t.Fatalf("initiator @mia-gh approval MUST NOT satisfy check: got %+v", results[0].Decision)
	}
	st, ok := env.ghAPI.LatestStatus(results[0].HeadSHA, git.StatusContextNonAuthorReview)
	if !ok || st.State != git.ReviewStatePending {
		t.Fatalf("GitHub status after initiator approval = %+v (ok=%v), want pending", st, ok)
	}

	// 2. Co-initiator @bob-gh (from commit 2) approves -> MUST STILL stay `pending`!
	env.ghAPI.AddPRReview("acme/core", 1, "bob-gh", "APPROVED")
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || results[0].Decision.State != git.ReviewStatePending {
		t.Fatalf("second initiator @bob-gh approval MUST NOT satisfy check: got %+v err=%v", results, err)
	}

	// 3. External commit author @dave-gh approves -> MUST STILL stay `pending`! (Master Plan 9.4 [D3])
	env.ghAPI.AddPRReview("acme/core", 1, "dave-gh", "APPROVED")
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || results[0].Decision.State != git.ReviewStatePending {
		t.Fatalf("external commit author @dave-gh approval MUST NOT satisfy check: got %+v err=%v", results, err)
	}

	// 4. Co-sender @leo-gh when `count_cosenders = true` -> MUST stay `pending`!
	if _, err := env.svc.SetCountCosenders(ctx, repo.ID, "mem_admin", true); err != nil {
		t.Fatalf("SetCountCosenders(true): %v", err)
	}
	env.ghAPI.AddPRReview("acme/core", 1, "leo-gh", "APPROVED")
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || results[0].Decision.State != git.ReviewStatePending {
		t.Fatalf("co-sender @leo-gh approval MUST NOT satisfy check when count_cosenders=true: got %+v err=%v", results, err)
	}

	// 5. Co-sender @leo-gh when default `count_cosenders = false` -> satisfies check (`success`)!
	if _, err := env.svc.SetCountCosenders(ctx, repo.ID, "mem_admin", false); err != nil {
		t.Fatalf("SetCountCosenders(false): %v", err)
	}
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || results[0].Decision.State != git.ReviewStateSuccess || results[0].Decision.ApprovedBy != "leo-gh" {
		t.Fatalf("co-sender @leo-gh should satisfy check when count_cosenders=false: got %+v err=%v", results, err)
	}

	// Dismiss @leo-gh's review -> flips back to `pending`.
	env.ghAPI.AddPRReview("acme/core", 1, "leo-gh", "DISMISSED")
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || results[0].Decision.State != git.ReviewStatePending {
		t.Fatalf("expected pending after dismissing @leo-gh review: got %+v err=%v", results, err)
	}

	// 6. Independent non-author @carol-gh approves -> MUST flip to `success`!
	env.ghAPI.AddPRReview("acme/core", 1, "carol-gh", "APPROVED")
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || results[0].Decision.State != git.ReviewStateSuccess || results[0].Decision.ApprovedBy != "carol-gh" {
		t.Fatalf("non-author @carol-gh approval MUST flip status to success: got %+v err=%v", results, err)
	}
	st, ok = env.ghAPI.LatestStatus(results[0].HeadSHA, git.StatusContextNonAuthorReview)
	if !ok || st.State != git.ReviewStateSuccess {
		t.Fatalf("GitHub status after non-author approval = %+v (ok=%v), want success", st, ok)
	}
	prRec, err := env.svc.GetPRRecord(ctx, repo.ID, 1)
	if err != nil || prRec.ReviewCheck != git.ReviewStateSuccess {
		t.Fatalf("pr_record.review_check = %q, want %q (err=%v)", prRec.ReviewCheck, git.ReviewStateSuccess, err)
	}

	// Follow-up COMMENTED review by @carol-gh preserves success without posting duplicate status.
	statusCountBefore := len(env.ghAPI.Statuses())
	env.ghAPI.AddPRReview("acme/core", 1, "carol-gh", "COMMENTED")
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || results[0].Decision.State != git.ReviewStateSuccess || results[0].Published {
		t.Fatalf("COMMENTED after APPROVED should stay success without republishing: got %+v err=%v", results, err)
	}
	if len(env.ghAPI.Statuses()) != statusCountBefore {
		t.Fatalf("unexpected duplicate status posted on unchanged poll")
	}

	// CHANGES_REQUESTED by @carol-gh revokes approval -> flips back to `pending`.
	env.ghAPI.AddPRReview("acme/core", 1, "carol-gh", "CHANGES_REQUESTED")
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || results[0].Decision.State != git.ReviewStatePending {
		t.Fatalf("expected pending after CHANGES_REQUESTED: got %+v err=%v", results, err)
	}

	// 7. Solo mode per repository -> posts `success` with description `"Solo mode: no second reviewer"` + audit!
	updatedRepo, err := env.svc.SetSoloMode(ctx, repo.ID, "mem_admin", true)
	if err != nil || !updatedRepo.SoloMode {
		t.Fatalf("SetSoloMode(true): repo=%+v err=%v", updatedRepo, err)
	}
	results, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || len(results) != 1 {
		t.Fatalf("PollOpenPRReviews(solo): res=%+v err=%v", results, err)
	}
	if results[0].Decision.State != git.ReviewStateSuccess || results[0].Decision.Description != git.SoloModeDescription {
		t.Fatalf("solo mode decision = %+v, want state=success description=%q", results[0].Decision, git.SoloModeDescription)
	}
	st, ok = env.ghAPI.LatestStatus(results[0].HeadSHA, git.StatusContextNonAuthorReview)
	if !ok || st.State != git.ReviewStateSuccess || st.Description != git.SoloModeDescription {
		t.Fatalf("GitHub solo status = %+v, want success / %q", st, git.SoloModeDescription)
	}
	prRec, err = env.svc.GetPRRecord(ctx, repo.ID, 1)
	if err != nil || prRec.ReviewCheck != git.SoloModeDescription {
		t.Fatalf("pr_record solo note = %q, want %q (err=%v)", prRec.ReviewCheck, git.SoloModeDescription, err)
	}

	// Verify audit entries for solo_mode setting + solo review check!
	var sawSoloSet, sawSettingChanged, sawSoloCheck bool
	for _, ev := range env.audSink.Events() {
		switch ev.Action {
		case "git.solo_mode_set":
			if ev.Target == repo.ID && ev.Detail["old"] == false && ev.Detail["new"] == true {
				sawSoloSet = true
			}
		case "setting.changed":
			if ev.Target == "repository."+repo.ID+".solo_mode" && ev.Detail["old"] == false && ev.Detail["new"] == true {
				sawSettingChanged = true
			}
		case "git.review_check_solo":
			if ev.Detail["description"] == git.SoloModeDescription {
				sawSoloCheck = true
			}
		}
	}
	if !sawSoloSet || !sawSettingChanged || !sawSoloCheck {
		t.Fatalf("missing solo mode audit entries: solo_set=%v setting_changed=%v solo_check=%v",
			sawSoloSet, sawSettingChanged, sawSoloCheck)
	}

	assertNoTokenLeaks(t, env, repo.BarePath)
}

func TestReviewPollLoopAndSchedulerIntegration(t *testing.T) {
	ctx := context.Background()
	env := newWP108Env(t, limits.For(limits.Lean, limits.DiskNormal), func(o *git.Options) {
		o.ReviewPollInterval = 15 * time.Millisecond
	})

	bareRemote, _ := initBareRemote(t, nil)
	env.ghAPI.AttachBareRepo("acme/poll", bareRemote)

	seedMemberWithGitHub(t, env.store, "prj_poll", "thr_01POLL", "shared", "Poll test",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")
	seedMemberWithGitHub(t, env.store, "prj_poll", "", "shared", "",
		"mem_carol", "ou_carol_04", "Carol Lin", "carol@example.com", "carol-gh")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_poll",
		ProjectID:    "prj_poll",
		ProjectSlug:  "poll",
		RemoteURL:    bareRemote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	if err := env.svc.SetGitHubRepo(repo.ID, "acme/poll"); err != nil {
		t.Fatalf("SetGitHubRepo: %v", err)
	}
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01POLL",
		ProjectID:    "prj_poll",
		ProjectSlug:  "poll",
		ThreadSlug:   "poll-branch",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}
	fTok, err := env.locks.Acquire(ctx, locks.BranchResource(repo.ID, wt.Branch), locks.Holder{TurnID: "trn_01POLL01"})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	h, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01POLL01",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "poll-branch",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          fTok,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext: %v", err)
	}
	writeWorktreeFile(t, wt.Path, "poll.go", "package poll\n")
	mustRunGit(t, wt.Path, h.Env(), "add", "poll.go")
	mustRunGit(t, wt.Path, h.Env(), "commit", "-m", "feat: add poll test")
	headSHA := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))
	env.ghAPI.SetBranchSHA("acme/poll", wt.Branch, headSHA)

	var openSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		openSE, perr = env.svc.PlanOpenPR(ctx, w, git.PlanOpenPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			TurnID:         "trn_01POLL01",
			Branch:         wt.Branch,
			Title:          "Poll test PR",
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanOpenPR: %v", err)
	}
	if _, err := env.outbox.Execute(ctx, openSE.ID); err != nil {
		t.Fatalf("Execute open_pr: %v", err)
	}

	// Start the injectable-interval polling loop and add a non-author approval asynchronously.
	loopCtx, cancelLoop := context.WithCancel(ctx)
	doneLoop := make(chan struct{})
	go func() {
		defer close(doneLoop)
		env.svc.RunReviewPollLoop(loopCtx)
	}()

	env.ghAPI.AddPRReview("acme/poll", 1, "carol-gh", "APPROVED")

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := env.ghAPI.LatestStatus(headSHA, git.StatusContextNonAuthorReview); ok && st.State == git.ReviewStateSuccess {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancelLoop()
	<-doneLoop

	st, ok := env.ghAPI.LatestStatus(headSHA, git.StatusContextNonAuthorReview)
	if !ok || st.State != git.ReviewStateSuccess {
		t.Fatalf("RunReviewPollLoop did not flip status to success: ok=%v st=%+v", ok, st)
	}

	// Also verify ReviewPollHandler plugs cleanly into internal/scheduler.Scheduler on JobGitHubReviewPoll.
	clk := scheduler.NewFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	sched, err := scheduler.New(scheduler.Config{
		Store:  env.store,
		BootID: "boot_poll_01",
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	if err := sched.RegisterHandler(scheduler.JobGitHubReviewPoll, env.svc.ReviewPollHandler()); err != nil {
		t.Fatalf("RegisterHandler(JobGitHubReviewPoll): %v", err)
	}
	if err := env.svc.ReviewPollHandler()(ctx, scheduler.RunContext{Job: scheduler.JobGitHubReviewPoll, DueAt: clk.Now()}); err != nil {
		t.Fatalf("ReviewPollHandler direct call: %v", err)
	}
}

func TestNightlyBackupRefs_PushesOnlyUnpushedThreadBranches(t *testing.T) {
	ctx := context.Background()
	env := newWP108Env(t, limits.For(limits.Lean, limits.DiskNormal), nil)

	bareRemote, initialMainSHA := initBareRemote(t, nil)
	httpGit := startAuthGitHTTPServer(t, bareRemote, "acme", "mobile", env.ghAPI.IsValidToken)
	env.ghAPI.AttachBareRepo("acme/mobile", bareRemote)

	seedMemberWithGitHub(t, env.store, "prj_mob", "thr_pushed", "shared", "Pushed feature",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")
	seedMemberWithGitHub(t, env.store, "prj_mob", "thr_unpushed", "shared", "Unpushed WIP",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_mobile",
		ProjectID:    "prj_mob",
		ProjectSlug:  "mobile",
		RemoteURL:    httpGit.RemoteURL(),
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}

	// Thread 1: committed AND pushed to its remote PR branch -> must NOT be backed up!
	wtPushed, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_pushed",
		ProjectID:    "prj_mob",
		ProjectSlug:  "mobile",
		ThreadSlug:   "pushed-work",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree(pushed): %v", err)
	}
	tok1, err := env.locks.Acquire(ctx, locks.BranchResource(repo.ID, wtPushed.Branch), locks.Holder{TurnID: "trn_01BAK01"})
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	h1, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01BAK01",
		ThreadID:              "thr_pushed",
		ThreadSlug:            "pushed-work",
		RepositoryID:          repo.ID,
		Branch:                wtPushed.Branch,
		WorktreePath:          wtPushed.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          tok1,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext 1: %v", err)
	}
	writeWorktreeFile(t, wtPushed.Path, "pushed.txt", "already on origin\n")
	mustRunGit(t, wtPushed.Path, h1.Env(), "add", "pushed.txt")
	mustRunGit(t, wtPushed.Path, h1.Env(), "commit", "-m", "feat: pushed feature")

	var pushSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		pushSE, perr = env.svc.PlanPush(ctx, w, git.PlanPushRequest{
			RepositoryID:   repo.ID,
			ThreadID:       "thr_pushed",
			TurnID:         "trn_01BAK01",
			Branch:         wtPushed.Branch,
			FencingToken:   tok1,
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanPush(thr_pushed): %v", err)
	}
	if _, err := env.outbox.Execute(ctx, pushSE.ID); err != nil {
		t.Fatalf("Execute git.push(thr_pushed): %v", err)
	}

	// Thread 2: 2 local unpushed commits -> MUST be backed up to refs/guildhall/backup/thr_unpushed!
	wtUnpushed, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_unpushed",
		ProjectID:    "prj_mob",
		ProjectSlug:  "mobile",
		ThreadSlug:   "unpushed-wip",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree(unpushed): %v", err)
	}
	tok2, err := env.locks.Acquire(ctx, locks.BranchResource(repo.ID, wtUnpushed.Branch), locks.Holder{TurnID: "trn_01BAK02"})
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	h2, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01BAK02",
		ThreadID:              "thr_unpushed",
		ThreadSlug:            "unpushed-wip",
		RepositoryID:          repo.ID,
		Branch:                wtUnpushed.Branch,
		WorktreePath:          wtUnpushed.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          tok2,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext 2: %v", err)
	}
	writeWorktreeFile(t, wtUnpushed.Path, "wip1.txt", "wip 1\n")
	mustRunGit(t, wtUnpushed.Path, h2.Env(), "add", "wip1.txt")
	mustRunGit(t, wtUnpushed.Path, h2.Env(), "commit", "-m", "wip: part 1")

	writeWorktreeFile(t, wtUnpushed.Path, "wip2.txt", "wip 2\n")
	mustRunGit(t, wtUnpushed.Path, h2.Env(), "add", "wip2.txt")
	mustRunGit(t, wtUnpushed.Path, h2.Env(), "commit", "-m", "wip: part 2")
	unpushedHead := strings.TrimSpace(mustRunGit(t, wtUnpushed.Path, nil, "rev-parse", "HEAD"))

	// Trigger via the nightly scheduler handler hook!
	if err := env.svc.NightlyBackupRefsHandler()(ctx, scheduler.RunContext{
		Job:   "git_backup_refs_nightly",
		DueAt: time.Now().UTC(),
		Actor: "system",
	}); err != nil {
		t.Fatalf("NightlyBackupRefsHandler: %v", err)
	}

	// 1. Remote must have `refs/guildhall/backup/thr_unpushed` at exact unpushed HEAD SHA.
	gotBackup := strings.TrimSpace(mustRunGit(t, bareRemote, nil, "rev-parse", "refs/guildhall/backup/thr_unpushed"))
	if gotBackup != unpushedHead {
		t.Fatalf("remote refs/guildhall/backup/thr_unpushed = %s, want %s", gotBackup, unpushedHead)
	}

	// 2. Remote must NOT have `refs/heads/gh/mobile/unpushed-wip` (PR branch untouched!).
	if _, _, err := runGitCmd(bareRemote, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+wtUnpushed.Branch); err == nil {
		t.Fatalf("backup push MUST NOT create or touch remote branch refs/heads/%s", wtUnpushed.Branch)
	}

	// 3. Remote `refs/heads/main` must remain completely untouched at initialMainSHA.
	if gotMain := strings.TrimSpace(mustRunGit(t, bareRemote, nil, "rev-parse", "refs/heads/main")); gotMain != initialMainSHA {
		t.Fatalf("remote main changed unexpectedly: got %s want %s", gotMain, initialMainSHA)
	}

	// 4. Remote must NOT have a backup ref for `thr_pushed` (already pushed to origin).
	if _, _, err := runGitCmd(bareRemote, nil, "show-ref", "--verify", "--quiet", "refs/guildhall/backup/thr_pushed"); err == nil {
		t.Fatalf("pushed thread thr_pushed should not have a backup ref created")
	}

	// 5. Outbox `git.backup_push` row is Confirmed and read-only Checker confirms Found=true.
	backupSEs, err := env.outbox.List(ctx, outbox.ListFilter{Kinds: []outbox.Kind{outbox.KindGitBackupPush}})
	if err != nil || len(backupSEs) != 1 || backupSEs[0].State != outbox.StateConfirmed {
		t.Fatalf("expected 1 Confirmed git.backup_push side_effect, got %+v err=%v", backupSEs, err)
	}
	chk, err := env.outbox.CheckSideEffect(ctx, backupSEs[0].ID)
	if err != nil || !chk.Found {
		t.Fatalf("CheckBackupPush = %+v err=%v, want Found=true", chk, err)
	}

	// 6. Audit event `git.backup_push` was recorded.
	sawBackupAudit := false
	for _, ev := range env.audSink.Events() {
		if ev.Action == "git.backup_push" && ev.Detail["backup_ref"] == "refs/guildhall/backup/thr_unpushed" {
			sawBackupAudit = true
		}
	}
	if !sawBackupAudit {
		t.Fatalf("missing git.backup_push audit event")
	}

	// 7. Worktree guard `IsCleanAndPushed` now recognizes thr_unpushed is safely backed up under refs/guildhall/backup/*.
	clean, why, err := env.svc.IsCleanAndPushed(ctx, wtUnpushed.Path)
	if err != nil || !clean {
		t.Fatalf("IsCleanAndPushed after backup ref push = (%v, %q, %v); want (true, \"\", nil)", clean, why, err)
	}

	// 8. Re-running on-demand PushUnpushedBackupRefs immediately is an idempotent no-op (Found=0).
	rep2, err := env.svc.PushUnpushedBackupRefs(ctx)
	if err != nil || rep2.Found != 0 || len(rep2.Pushed) != 0 {
		t.Fatalf("expected second PushUnpushedBackupRefs to be a no-op, got %+v err=%v", rep2, err)
	}

	// 9. Adding a new local unpushed commit on thr_unpushed updates refs/guildhall/backup/thr_unpushed on next run.
	writeWorktreeFile(t, wtUnpushed.Path, "wip3.txt", "wip 3\n")
	mustRunGit(t, wtUnpushed.Path, h2.Env(), "add", "wip3.txt")
	mustRunGit(t, wtUnpushed.Path, h2.Env(), "commit", "-m", "wip: part 3")
	unpushedHead2 := strings.TrimSpace(mustRunGit(t, wtUnpushed.Path, nil, "rev-parse", "HEAD"))

	rep3, err := env.svc.PushUnpushedBackupRefs(ctx)
	if err != nil || rep3.Found != 1 || len(rep3.Pushed) != 1 {
		t.Fatalf("expected 1 updated backup push after new commit, got %+v err=%v", rep3, err)
	}
	gotBackup2 := strings.TrimSpace(mustRunGit(t, bareRemote, nil, "rev-parse", "refs/guildhall/backup/thr_unpushed"))
	if gotBackup2 != unpushedHead2 {
		t.Fatalf("updated backup ref = %s, want %s", gotBackup2, unpushedHead2)
	}

	assertNoTokenLeaks(t, env, repo.BarePath)
}

func TestParseGitHubRepo(t *testing.T) {
	cases := []struct {
		in        string
		wantOwner string
		wantRepo  string
		wantOK    bool
	}{
		{"https://github.com/acme/webapp.git", "acme", "webapp", true},
		{"https://github.com/acme/webapp", "acme", "webapp", true},
		{"http://127.0.0.1:54321/acme/webapp.git", "acme", "webapp", true},
		{"git@github.com:acme/webapp.git", "acme", "webapp", true},
		{"ssh://git@github.com/acme/webapp.git", "acme", "webapp", true},
		{"acme/webapp", "acme", "webapp", true},
		{"/tmp/foo/origin.git", "", "", false},
		{"file:///tmp/origin.git", "", "", false},
		{"./origin.git", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range cases {
		o, r, ok := git.ParseGitHubRepo(tc.in)
		if ok != tc.wantOK || o != tc.wantOwner || r != tc.wantRepo {
			t.Errorf("ParseGitHubRepo(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.in, o, r, ok, tc.wantOwner, tc.wantRepo, tc.wantOK)
		}
	}
}

func TestSoloModeOnNewPROpen_AndTrailerOnlyExclusion(t *testing.T) {
	ctx := context.Background()
	env := newWP108Env(t, limits.For(limits.Lean, limits.DiskNormal), nil)

	bareRemote, _ := initBareRemote(t, nil)
	env.ghAPI.AttachBareRepo("acme/solo", bareRemote)

	seedMemberWithGitHub(t, env.store, "prj_solo", "thr_01SOLO", "shared", "Solo PR",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")
	seedMemberWithGitHub(t, env.store, "prj_solo", "", "shared", "",
		"mem_eva", "ou_eva_05", "Eva Sun", "eva@example.com", "eva-gh")
	seedMemberWithGitHub(t, env.store, "prj_solo", "", "shared", "",
		"mem_carol", "ou_carol_04", "Carol Lin", "carol@example.com", "carol-gh")

	// 1. Repository created with SoloMode: true -> opening a PR immediately posts `success`
	// with description `"Solo mode: no second reviewer"` and records it in `pr_record`.
	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_solo",
		ProjectID:    "prj_solo",
		ProjectSlug:  "solo",
		RemoteURL:    bareRemote,
		SoloMode:     true,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	if err := env.svc.SetGitHubRepo(repo.ID, "acme/solo"); err != nil {
		t.Fatalf("SetGitHubRepo: %v", err)
	}
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01SOLO",
		ProjectID:    "prj_solo",
		ProjectSlug:  "solo",
		ThreadSlug:   "solo-branch",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}
	headSHA := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))
	env.ghAPI.SetBranchSHA("acme/solo", wt.Branch, headSHA)

	var openSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		openSE, perr = env.svc.PlanOpenPR(ctx, w, git.PlanOpenPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       wt.ThreadID,
			Branch:         wt.Branch,
			Title:          "Solo mode initial PR",
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanOpenPR: %v", err)
	}
	if _, err := env.outbox.Execute(ctx, openSE.ID); err != nil {
		t.Fatalf("Execute open_pr: %v", err)
	}

	st, ok := env.ghAPI.LatestStatus(headSHA, git.StatusContextNonAuthorReview)
	if !ok || st.State != git.ReviewStateSuccess || st.Description != git.SoloModeDescription {
		t.Fatalf("solo PR initial status = %+v (ok=%v), want success / %q", st, ok, git.SoloModeDescription)
	}
	prRec, err := env.svc.GetPRRecord(ctx, repo.ID, 1)
	if err != nil || prRec.ReviewCheck != git.SoloModeDescription || prRec.ReviewState() != git.ReviewStateSuccess {
		t.Fatalf("solo pr_record = %+v err=%v", prRec, err)
	}

	// 2. Turn solo mode OFF and add a PR commit whose attribution exists ONLY in the Master Plan 9.2
	// `Guild-Hall-Initiated-By` trailer (no SQLite `commit_record` row) for Eva (@eva-gh):
	// Eva's approval MUST NOT satisfy the check, while Carol's (@carol-gh) DOES.
	if _, err := env.svc.SetSoloMode(ctx, repo.ID, "mem_admin", false); err != nil {
		t.Fatalf("SetSoloMode(false): %v", err)
	}
	trailerOnlySHA := "f222222222222222222222222222222222222222"
	env.ghAPI.AddPRCommit("acme/solo", 1, fakeGHCommit{
		SHA:         trailerOnlySHA,
		Message:     "feat: trailer-only commit\n\nGuild-Hall-Initiated-By: eva@example.com (feishu:ou_eva_05)\nGuild-Hall-Thread: solo-branch (thr_01SOLO)\nGuild-Hall-Turn: trn_01EVA\nGuild-Hall-Backend: hermes/coder model=claude-sonnet-4-6",
		AuthorName:  "Eva Sun",
		AuthorEmail: "eva@example.com",
	})
	env.ghAPI.AddPRReview("acme/solo", 1, "eva-gh", "APPROVED")

	res, err := env.svc.PollOpenPRReviews(ctx)
	if err != nil || len(res) != 1 || res[0].Decision.State != git.ReviewStatePending {
		t.Fatalf("trailer-only initiator @eva-gh approval MUST stay pending, got %+v err=%v", res, err)
	}

	env.ghAPI.AddPRReview("acme/solo", 1, "carol-gh", "APPROVED")
	res, err = env.svc.PollOpenPRReviews(ctx)
	if err != nil || len(res) != 1 || res[0].Decision.State != git.ReviewStateSuccess || res[0].Decision.ApprovedBy != "carol-gh" {
		t.Fatalf("non-author @carol-gh approval MUST flip to success, got %+v err=%v", res, err)
	}
}

func TestOutboxGitIntents_CrashRecoveryNeverAutoReplays_AndR10DevinfoIsolation(t *testing.T) {
	ctx := context.Background()
	env := newWP108Env(t, limits.For(limits.Lean, limits.DiskNormal), nil)

	bareRemote, _ := initBareRemote(t, nil)
	env.ghAPI.AttachBareRepo("acme/crash", bareRemote)

	seedMemberWithGitHub(t, env.store, "prj_crash", "thr_01CRASH", "shared", "Crash test",
		"mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com", "mia-gh")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_crash",
		ProjectID:    "prj_crash",
		ProjectSlug:  "crash",
		RemoteURL:    bareRemote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	if err := env.svc.SetGitHubRepo(repo.ID, "acme/crash"); err != nil {
		t.Fatalf("SetGitHubRepo: %v", err)
	}

	// 1. Simulate a crash between BeginExecute (Planned -> Executing) and Confirm on git.open_pr.
	var se outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		se, perr = env.svc.PlanOpenPR(ctx, w, git.PlanOpenPRRequest{
			RepositoryID:   repo.ID,
			ThreadID:       "thr_01CRASH",
			Branch:         "gh/crash/crashed-pr",
			Title:          "Should never auto-replay on restart",
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanOpenPR: %v", err)
	}
	if _, err := env.outbox.BeginExecute(ctx, se.ID); err != nil {
		t.Fatalf("BeginExecute: %v", err)
	}

	// Simulate fresh hub boot: RecoverExecuting moves Executing -> Uncertain, and Start() NEVER replays it.
	reg2 := outbox.DefaultRegistry()
	if err := env.svc.RegisterOutboxHandlers(reg2); err != nil {
		t.Fatalf("RegisterOutboxHandlers: %v", err)
	}
	ob2, err := outbox.New(env.store, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: reg2,
		Locks:    env.locks,
	})
	if err != nil {
		t.Fatalf("outbox.New(boot2): %v", err)
	}
	defer ob2.Stop()

	recovered, err := ob2.RecoverExecuting(ctx)
	if err != nil || len(recovered) != 1 || recovered[0].State != outbox.StateUncertain {
		t.Fatalf("RecoverExecuting = %+v err=%v; want 1 Uncertain row", recovered, err)
	}
	if err := ob2.Start(ctx); err != nil {
		t.Fatalf("ob2.Start: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	if count := env.ghAPI.RequestCount(http.MethodPost, "/repos/acme/crash/pulls"); count != 0 {
		t.Fatalf("CRASH INVARIANT VIOLATION: git.open_pr auto-replayed on boot (%d calls)", count)
	}

	// 2. R10 isolation: `guildhall-hub` MUST NOT be allowed to push to `guild-devinfo`.
	devinfoRemote, _ := initBareRemote(t, nil)
	devinfoRepo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_devinfo",
		ProjectID:    "prj_crash",
		ProjectSlug:  "crash",
		RepoSlug:     "guild-devinfo",
		RemoteURL:    devinfoRemote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror(devinfo): %v", err)
	}
	if err := env.svc.SetGitHubRepo(devinfoRepo.ID, "acme/guild-devinfo"); err != nil {
		t.Fatalf("SetGitHubRepo(devinfo): %v", err)
	}
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01CRASH",
		ProjectID:    "prj_crash",
		ProjectSlug:  "crash",
		ThreadSlug:   "devinfo-attempt",
		RepositoryID: devinfoRepo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree(devinfo): %v", err)
	}
	fTok, err := env.locks.Acquire(ctx, locks.BranchResource(devinfoRepo.ID, wt.Branch), locks.Holder{TurnID: "trn_01DEVINFO"})
	if err != nil {
		t.Fatalf("Acquire(devinfo): %v", err)
	}

	var devSE outbox.SideEffect
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		var perr error
		devSE, perr = env.svc.PlanPush(ctx, w, git.PlanPushRequest{
			RepositoryID:   devinfoRepo.ID,
			ThreadID:       wt.ThreadID,
			Branch:         wt.Branch,
			FencingToken:   fTok,
			InitiatorID:    "mem_mia",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("PlanPush(devinfo): %v", err)
	}
	devRes, devErr := env.outbox.Execute(ctx, devSE.ID)
	if !errors.Is(devErr, tokens.ErrRepoNotAllowed) || devRes.State != outbox.StateFailed {
		t.Fatalf("expected R10 ErrRepoNotAllowed pushing to guild-devinfo with guildhall-hub, got state=%s err=%v",
			devRes.State, devErr)
	}
}

func TestHTTPGitHubClient_CompatWithTestkitFakeGitHub(t *testing.T) {
	ctx := context.Background()
	fg := testkit.NewFakeGitHub(nil)
	t.Cleanup(fg.Close)
	fg.AddRepo("acme", "compat", "main", true)

	client, err := git.NewHTTPGitHubClient(git.GitHubClientConfig{APIBase: fg.URL()})
	if err != nil {
		t.Fatalf("NewHTTPGitHubClient: %v", err)
	}
	tok := secrets.NewSecret("ghs_compat_test_token")
	defer tok.Zero()

	created, err := client.CreatePR(ctx, tok, "acme", "compat", git.GitHubCreatePRInput{
		Title: "Compat PR",
		Body:  "Testing testkit.FakeGitHub compatibility",
		Head:  "gh/compat/branch-1",
		Base:  "main",
	})
	if err != nil || created.Number != 1 || created.HeadRef != "gh/compat/branch-1" {
		t.Fatalf("CreatePR against FakeGitHub = %+v err=%v", created, err)
	}

	open, err := client.ListOpenPRs(ctx, tok, "acme", "compat", "gh/compat/branch-1")
	if err != nil || len(open) != 1 || open[0].Number != 1 {
		t.Fatalf("ListOpenPRs against FakeGitHub = %+v err=%v", open, err)
	}

	if err := client.CreateCommitStatus(ctx, tok, "acme", "compat", "abc123", git.GitHubCommitStatusInput{
		State:       git.ReviewStateSuccess,
		Context:     git.StatusContextNonAuthorReview,
		Description: git.SoloModeDescription,
	}); err != nil {
		t.Fatalf("CreateCommitStatus against FakeGitHub: %v", err)
	}
	if statuses := fg.CommitStatuses(); len(statuses) != 1 || statuses[0].Description != git.SoloModeDescription {
		t.Fatalf("unexpected FakeGitHub statuses: %+v", statuses)
	}

	merged, err := client.MergePR(ctx, tok, "acme", "compat", 1, git.GitHubMergePRInput{MergeMethod: "squash"})
	if err != nil || !merged.Merged {
		t.Fatalf("MergePR against FakeGitHub = %+v err=%v", merged, err)
	}
}
