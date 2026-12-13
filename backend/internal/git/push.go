package git

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// RepoTarget returns the canonical per-repository outbox serialization target key (`repo:<id>`).
func RepoTarget(repoID string) string {
	return "repo:" + strings.TrimSpace(repoID)
}

// PushPayload is the JSON payload stored in an outbox `git.push` side_effect row.
type PushPayload struct {
	RepositoryID string `json:"repository_id"`
	ThreadID     string `json:"thread_id,omitempty"`
	TurnID       string `json:"turn_id,omitempty"`
	Branch       string `json:"branch"`
	RemoteName   string `json:"remote_name,omitempty"`
	FencingToken int64  `json:"fencing_token"`
	GitHubRepo   string `json:"github_repo,omitempty"`
	InitiatorID  string `json:"initiator_id,omitempty"`
}

// PlanPushRequest plans an outbox `git.push` side effect inside a caller's SQLite transaction.
type PlanPushRequest struct {
	OriginKind     string
	OriginID       string
	ThreadID       string
	InitiatorID    string
	RepositoryID   string
	TurnID         string
	Branch         string
	RemoteName     string
	FencingToken   int64
	GitHubRepo     string
	IdemKey        string
	ManualDispatch bool
}

// PlanPush writes a `git.push` side_effect row atomically inside w with the branch lock resource
// and fencing token attached (Master Plan 9.3, 11.2, C10, C19).
func (s *Service) PlanPush(ctx context.Context, w *store.Writer, req PlanPushRequest) (outbox.SideEffect, error) {
	eng := s.outboxEngine()
	if eng == nil {
		return outbox.SideEffect{}, fmt.Errorf("%w: outbox engine is not configured", ErrInvalidArgument)
	}
	repoID := strings.TrimSpace(req.RepositoryID)
	branch := strings.TrimSpace(req.Branch)
	if repoID == "" || branch == "" {
		return outbox.SideEffect{}, fmt.Errorf("%w: RepositoryID and Branch are required", ErrInvalidArgument)
	}

	payload := PushPayload{
		RepositoryID: repoID,
		ThreadID:     strings.TrimSpace(req.ThreadID),
		TurnID:       strings.TrimSpace(req.TurnID),
		Branch:       branch,
		RemoteName:   strings.TrimSpace(req.RemoteName),
		FencingToken: req.FencingToken,
		GitHubRepo:   strings.TrimSpace(req.GitHubRepo),
		InitiatorID:  strings.TrimSpace(req.InitiatorID),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("git: marshal git.push payload: %w", err)
	}

	originKind := strings.TrimSpace(req.OriginKind)
	if originKind == "" {
		originKind = "turn"
	}
	originID := strings.TrimSpace(req.OriginID)
	if originID == "" {
		originID = payload.TurnID
	}
	if originID == "" {
		originID = payload.Branch
	}
	initiator := payload.InitiatorID
	if initiator == "" {
		initiator = "guildhall-hub"
	}

	planReq := outbox.PlanRequest{
		OriginKind:     originKind,
		OriginID:       originID,
		ThreadID:       payload.ThreadID,
		InitiatorID:    initiator,
		Kind:           outbox.KindGitPush,
		Target:         RepoTarget(repoID),
		IdemKey:        req.IdemKey,
		Payload:        raw,
		LockResource:   locks.BranchResource(repoID, branch),
		FencingToken:   req.FencingToken,
		ManualDispatch: req.ManualDispatch,
	}
	return eng.Plan(ctx, w, planReq)
}

// ExecutePush implements the outbox Executor for `git.push` (Master Plan 9.2–9.3, C10):
//  1. Runs VerifyBeforePush (fencing token + every unpushed commit recorded in `commit_record`
//     with untampered Master Plan 9.2 trailers).
//  2. Mints a narrowed single-repository `guildhall-hub` GitHub App installation token (`push`)
//     per R10 when a token broker is configured.
//  3. Runs `git push --no-verify` using ephemeral mode-0600/0700 credential-helper/askpass files
//     under $GH/run/ (never writing the token to .git/config, argv, env, or logs).
//  4. Marks pushed commits in `commit_record.pushed_at`, updates local remote-tracking ref,
//     records `git.push` audit, and increments `guildhall_git_push_total`.
func (s *Service) ExecutePush(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var payload PushPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		s.metrics.IncPush("invalid_payload")
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("git.push: decode payload: %w", err)}
	}
	payload.RepositoryID = strings.TrimSpace(payload.RepositoryID)
	payload.Branch = strings.TrimSpace(payload.Branch)
	if payload.RepositoryID == "" || payload.Branch == "" {
		s.metrics.IncPush("invalid_payload")
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("%w: repository_id and branch are required", ErrInvalidArgument)}
	}
	remoteName := strings.TrimSpace(payload.RemoteName)
	if remoteName == "" {
		remoteName = "origin"
	}

	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		s.metrics.IncPush("failed")
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}

	// Step 1: Server-side fencing token + commit_record + trailer gate (Master Plan 9.2, C10).
	verifyRes, err := s.VerifyBeforePush(ctx, VerifyPushRequest{
		RepositoryID: repo.ID,
		ThreadID:     payload.ThreadID,
		Branch:       payload.Branch,
		FencingToken: payload.FencingToken,
		RemoteName:   remoteName,
	})
	if err != nil {
		reason := Reason(err)
		if reason == "" {
			reason = "verify_failed"
		}
		s.metrics.IncPush(reason)
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}

	// Step 2: Mint narrowed single-repository installation token via `guildhall-hub` (R10).
	actor := strings.TrimSpace(payload.InitiatorID)
	if actor == "" {
		actor = strings.TrimSpace(req.SideEffect.InitiatorID)
	}
	if actor == "" {
		actor = "guildhall-hub"
	}

	var handout tokens.GitHubHandout
	owner, repoName, hasGH := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if s.tokens != nil && (hasGH || isHTTPRemote(repo.RemoteURL)) {
		if !hasGH {
			s.metrics.IncPush("auth_failed")
			return outbox.ExecResult{}, &outbox.PermanentError{
				Err: fmt.Errorf("%w: cannot resolve GitHub owner/repo for remote %q", ErrInvalidArgument, repo.RemoteURL),
			}
		}
		h, merr := s.mintGitHubToken(ctx, tokens.PurposePush, owner, repoName, actor)
		if merr != nil {
			s.metrics.IncPush("token_failed")
			return outbox.ExecResult{}, classifyTokenError(merr)
		}
		handout = h
		defer handout.Zero()
	}

	// Step 3: Push over authenticated remote without mutating .git/config or exposing the token.
	refspec := "refs/heads/" + payload.Branch + ":refs/heads/" + payload.Branch
	if err := s.runAuthenticatedGitPush(ctx, repo.BarePath, remoteName, repo.RemoteURL, refspec, handout.Token); err != nil {
		return outbox.ExecResult{}, err
	}

	// Step 4: Resolve head SHA, update local remote-tracking ref, mark commit_record.pushed_at.
	headOut, err := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "refs/heads/"+payload.Branch)
	if err != nil {
		return outbox.ExecResult{}, fmt.Errorf("git.push: resolve head sha: %w", err)
	}
	headSHA := strings.TrimSpace(headOut)
	if headSHA != "" {
		_, _ = s.runGitUnbounded(ctx, repo.BarePath, "update-ref", "refs/remotes/"+remoteName+"/"+payload.Branch, headSHA)
	}
	if err := s.MarkCommitsPushed(ctx, verifyRes.RangeSHAs, s.now()); err != nil {
		return outbox.ExecResult{}, fmt.Errorf("git.push: mark commits pushed: %w", err)
	}

	s.metrics.IncPush("ok")
	s.recordAudit(ctx, AuditEvent{
		Actor:      "guildhall-hub",
		OnBehalfOf: actor,
		Action:     "git.push",
		Target:     repo.ID,
		Detail: map[string]any{
			"repository_id": repo.ID,
			"thread_id":     payload.ThreadID,
			"turn_id":       payload.TurnID,
			"branch":        payload.Branch,
			"remote":        remoteName,
			"head_sha":      headSHA,
			"commit_count":  len(verifyRes.RangeSHAs),
			"fencing_token": payload.FencingToken,
		},
	})

	shortSHA := headSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	return outbox.ExecResult{
		Summary: fmt.Sprintf("pushed %s (%s, %d commits)", payload.Branch, shortSHA, len(verifyRes.RangeSHAs)),
	}, nil
}

// CheckPush implements the strictly read-only outbox Checker for `git.push`.
func (s *Service) CheckPush(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	var payload PushPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("git.push check: decode payload: %w", err)
	}
	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	remoteName := strings.TrimSpace(payload.RemoteName)
	if remoteName == "" {
		remoteName = "origin"
	}

	localOut, err := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "refs/heads/"+payload.Branch)
	if err != nil {
		return outbox.CheckResult{}, fmt.Errorf("git.push check: resolve local branch %s: %w", payload.Branch, err)
	}
	localSHA := strings.TrimSpace(localOut)

	var handout tokens.GitHubHandout
	owner, repoName, hasGH := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if s.tokens != nil && hasGH && isHTTPRemote(repo.RemoteURL) {
		h, merr := s.mintGitHubToken(ctx, tokens.PurposePush, owner, repoName, "guildhall-hub")
		if merr != nil {
			return outbox.CheckResult{}, merr
		}
		handout = h
		defer handout.Zero()
	}

	remoteSHA, err := s.lsRemoteRef(ctx, repo.BarePath, remoteName, repo.RemoteURL, "refs/heads/"+payload.Branch, handout.Token)
	if err != nil {
		return outbox.CheckResult{}, err
	}

	found := remoteSHA != "" && remoteSHA == localSHA
	summary := fmt.Sprintf("remote %s/%s not at %s (remote=%q)", remoteName, payload.Branch, shortHash(localSHA), shortHash(remoteSHA))
	if found {
		summary = fmt.Sprintf("remote %s/%s confirmed at %s", remoteName, payload.Branch, shortHash(localSHA))
	}
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        found,
		Summary:      summary,
		CheckedAt:    s.now().UnixMilli(),
	}, nil
}

func (s *Service) mintGitHubToken(ctx context.Context, purpose tokens.GitHubPurpose, owner, repoName, actor string) (tokens.GitHubHandout, error) {
	if s.tokens == nil {
		return tokens.GitHubHandout{}, nil
	}
	if strings.TrimSpace(actor) == "" {
		actor = "guildhall-hub"
	}
	return s.tokens.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
		App:     tokens.GitHubAppHub,
		Purpose: purpose,
		Repo:    owner + "/" + repoName,
		Actor:   actor,
	})
}

func classifyTokenError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, tokens.ErrGitHubUnavailable) {
		return &outbox.RetryableError{Err: err, NoEffect: true}
	}
	return &outbox.PermanentError{Err: err}
}

// ephemeralGitAuth manages a mode-0700 directory under $GH/run/ holding a mode-0600 token file
// and mode-0700 POSIX credential-helper + GIT_ASKPASS scripts. The token NEVER appears in
// .git/config, command argv, process environment, or logs.
type ephemeralGitAuth struct {
	dir        string
	tokenPath  string
	helperPath string
	askPath    string
}

func (s *Service) prepareEphemeralGitAuth(token secrets.Secret) (*ephemeralGitAuth, error) {
	runDir := filepath.Join(s.hubRoot, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, fmt.Errorf("git: ensure run dir: %w", err)
	}
	var rnd [12]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("git: generate auth dir nonce: %w", err)
	}
	dir := filepath.Join(runDir, "git-auth-"+hex.EncodeToString(rnd[:]))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("git: create auth dir: %w", err)
	}
	// Explicitly enforce 0700 regardless of umask.
	_ = os.Chmod(dir, 0o700)

	auth := &ephemeralGitAuth{
		dir:        dir,
		tokenPath:  filepath.Join(dir, "token"),
		helperPath: filepath.Join(dir, "credential-helper"),
		askPath:    filepath.Join(dir, "askpass"),
	}

	tokBytes := token.Bytes()
	defer secrets.ZeroBytes(tokBytes)

	if err := os.WriteFile(auth.tokenPath, tokBytes, 0o600); err != nil {
		auth.Cleanup()
		return nil, fmt.Errorf("git: write ephemeral token file: %w", err)
	}
	_ = os.Chmod(auth.tokenPath, 0o600)

	quotedTok := posixShellQuote(auth.tokenPath)
	helperScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "get" ]; then
  printf 'username=x-access-token\n'
  printf 'password=%%s\n' "$(cat %s)"
fi
`, quotedTok)
	if err := os.WriteFile(auth.helperPath, []byte(helperScript), 0o700); err != nil {
		auth.Cleanup()
		return nil, fmt.Errorf("git: write ephemeral credential helper: %w", err)
	}
	_ = os.Chmod(auth.helperPath, 0o700)

	askScript := fmt.Sprintf(`#!/bin/sh
case "$1" in
  *[Uu]sername*) printf 'x-access-token\n' ;;
  *) cat %s; printf '\n' ;;
esac
`, quotedTok)
	if err := os.WriteFile(auth.askPath, []byte(askScript), 0o700); err != nil {
		auth.Cleanup()
		return nil, fmt.Errorf("git: write ephemeral askpass script: %w", err)
	}
	_ = os.Chmod(auth.askPath, 0o700)

	return auth, nil
}

// Cleanup zeroes the ephemeral token file and removes each file + empty directory with os.Remove
// (never os.RemoveAll).
func (a *ephemeralGitAuth) Cleanup() {
	if a == nil {
		return
	}
	if a.tokenPath != "" {
		if info, err := os.Stat(a.tokenPath); err == nil && info.Size() > 0 {
			zeros := make([]byte, info.Size())
			_ = os.WriteFile(a.tokenPath, zeros, 0o600)
		}
		_ = os.Remove(a.tokenPath)
	}
	if a.helperPath != "" {
		_ = os.Remove(a.helperPath)
	}
	if a.askPath != "" {
		_ = os.Remove(a.askPath)
	}
	if a.dir != "" {
		_ = os.Remove(a.dir)
	}
}

func (a *ephemeralGitAuth) gitConfigArgs() []string {
	if a == nil {
		return nil
	}
	return []string{
		"-c", "credential.helper=",
		"-c", "credential.helper=!" + posixShellQuote(a.helperPath),
		"-c", "core.askPass=" + a.askPath,
	}
}

func (a *ephemeralGitAuth) extraEnv() []string {
	if a == nil {
		return nil
	}
	return []string{
		"GIT_ASKPASS=" + a.askPath,
	}
}

func (s *Service) runAuthenticatedGitPush(ctx context.Context, barePath, remoteName, remoteURL, refspec string, token secrets.Secret) error {
	if err := s.acquireProcSlot(ctx); err != nil {
		return &outbox.RetryableError{Err: fmt.Errorf("git push: waiting for proc slot: %w", err), NoEffect: true}
	}
	defer s.releaseProcSlot()

	var auth *ephemeralGitAuth
	if !token.IsEmpty() && isHTTPRemote(remoteURL) {
		var err error
		auth, err = s.prepareEphemeralGitAuth(token)
		if err != nil {
			return &outbox.PermanentError{Err: err}
		}
		defer auth.Cleanup()
	}

	args := make([]string, 0, 12)
	args = append(args, auth.gitConfigArgs()...)
	// `--no-verify` bypasses our local worktree `pre-push` blocker ("push through Guild Hall")
	// after guildd has already enforced VerifyBeforePush server-side.
	args = append(args, "push", "--no-verify", remoteName, refspec)

	cmd := exec.CommandContext(ctx, s.gitBin, args...)
	cmd.Dir = barePath
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	env = append(env, auth.extraEnv()...)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}

	errText := strings.TrimSpace(stderr.String())
	if errText == "" {
		errText = strings.TrimSpace(stdout.String())
	}
	if !token.IsEmpty() {
		errText = secrets.ScrubString(errText, token)
	}
	return s.classifyGitPushError(ctx, refspec, err, errText)
}

func (s *Service) classifyGitPushError(ctx context.Context, refspec string, runErr error, errText string) error {
	baseErr := fmt.Errorf("git push %s failed: %s", refspec, errText)
	if errText == "" {
		baseErr = fmt.Errorf("git push %s failed: %w", refspec, runErr)
	}

	// Context timeout or cancellation during network push leaves remote outcome unknown -> Uncertain!
	if ctx.Err() != nil {
		s.metrics.IncPush("uncertain")
		return &outbox.UncertainError{Err: baseErr}
	}

	lower := strings.ToLower(errText)
	// Proven pre-send failures: DNS resolution or TCP connect refused before transfer started.
	if strings.Contains(lower, "could not resolve host") ||
		strings.Contains(lower, "failed to connect") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "temporary failure in name resolution") {
		s.metrics.IncPush("retry")
		return &outbox.RetryableError{Err: baseErr, NoEffect: true}
	}

	// Deterministic permanent rejections: auth failure, non-fast-forward, missing repo, hook refusal.
	if strings.Contains(lower, "authentication failed") ||
		strings.Contains(lower, "invalid username or password") ||
		strings.Contains(lower, "returned error: 401") ||
		strings.Contains(lower, "returned error: 403") ||
		strings.Contains(lower, "returned error: 404") ||
		strings.Contains(lower, "repository not found") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "non-fast-forward") ||
		strings.Contains(lower, "[rejected]") ||
		strings.Contains(lower, "[remote rejected]") ||
		strings.Contains(lower, "src refspec") {
		s.metrics.IncPush("failed")
		return &outbox.PermanentError{Err: baseErr}
	}

	// Any other transport interruption during push (e.g. HTTP 5xx, reset mid-pack) -> Uncertain
	// so outbox never auto-replays a potentially applied push (§0.2 item 10).
	s.metrics.IncPush("uncertain")
	return &outbox.UncertainError{Err: baseErr}
}

func (s *Service) lsRemoteRef(ctx context.Context, barePath, remoteName, remoteURL, ref string, token secrets.Secret) (string, error) {
	if err := s.acquireProcSlot(ctx); err != nil {
		return "", fmt.Errorf("git ls-remote: waiting for proc slot: %w", err)
	}
	defer s.releaseProcSlot()

	var auth *ephemeralGitAuth
	if !token.IsEmpty() && isHTTPRemote(remoteURL) {
		var err error
		auth, err = s.prepareEphemeralGitAuth(token)
		if err != nil {
			return "", err
		}
		defer auth.Cleanup()
	}

	args := make([]string, 0, 10)
	args = append(args, auth.gitConfigArgs()...)
	args = append(args, "ls-remote", remoteName, ref)

	cmd := exec.CommandContext(ctx, s.gitBin, args...)
	cmd.Dir = barePath
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	env = append(env, auth.extraEnv()...)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if !token.IsEmpty() {
			errText = secrets.ScrubString(errText, token)
		}
		return "", fmt.Errorf("git ls-remote %s %s: %w (%s)", remoteName, ref, err, errText)
	}
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == ref {
			return fields[0], nil
		}
	}
	return "", nil
}

func isHTTPRemote(rawURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func posixShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func shortHash(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
