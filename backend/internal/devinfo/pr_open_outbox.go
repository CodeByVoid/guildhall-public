//go:build cgo

package devinfo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// PROpenPayload matches internal/mcp.DevinfoPROpenPayload byte-for-byte on the wire
// (Master Plan Part 20.0 R10, Part 20 C6, Part 22.10).
type PROpenPayload struct {
	AppKey        string   `json:"app_key"`
	Path          string   `json:"path"`
	Branch        string   `json:"branch"`
	Title         string   `json:"title"`
	Reason        string   `json:"reason"`
	ContentYAML   string   `json:"content_yaml"`
	PinnedCommit  string   `json:"pinned_commit,omitempty"`
	ThreadID      string   `json:"thread_id,omitempty"`
	TurnID        string   `json:"turn_id,omitempty"`
	InitiatorID   string   `json:"initiator_id"`
	CosenderIDs   []string `json:"cosender_ids,omitempty"`
	GitHubApp     string   `json:"github_app"`
	GitHubPurpose string   `json:"github_purpose"`
	Labels        []string `json:"labels"`
}

var (
	reAllowedProposalPath   = regexp.MustCompile(`^registry/(apps/[a-z][a-z0-9-]{2,30}|devices/apple-devices|environments)\.yaml$`)
	reAllowedProposalBranch = regexp.MustCompile(`^proposals?/[A-Za-z0-9][A-Za-z0-9._/-]{0,120}$`)
)

// forbiddenProposalPrefixes enumerates directories that `devinfo.pr_open` NEVER touches (defense in depth).
var forbiddenProposalPrefixes = []string{
	"apple/",
	"android/",
	"android/keystores/",
	"windows/",
	"test-accounts/",
	"keys/",
	"schema/",
	"secrets/",
	"match/",
	".github/",
	"tools/",
}

// forbiddenProposalExactFiles enumerates protected root/registry files excluded from proposals.
var forbiddenProposalExactFiles = map[string]bool{
	".sops.yaml":                true,
	".gitattributes":            true,
	"codeowners":                true,
	"standard.md":               true,
	"readme.md":                 true,
	"registry/credentials.yaml": true,
	"registry/team.yaml":        true,
}

// forbiddenProposalSecretExtensions enumerates secret/key/keystore extensions refused anywhere in paths.
var forbiddenProposalSecretExtensions = []string{
	".p8", ".p12", ".pfx", ".jks", ".keystore", ".age", ".sops",
	".key", ".pem", ".cer", ".crt", ".der", ".mobileprovision",
	".provisionprofile", ".env", ".enc",
}

// proposalSecretRefFields enumerates secret-referencing fields inside registry/apps/<app>.yaml
// that agent proposals may NEVER introduce or mutate (Master Plan Part 22.10).
var proposalSecretRefFields = map[string]bool{
	"upload_keystore":       true,
	"upload_keystore_props": true,
	"apns_key":              true,
	"signing_cert":          true,
	"partner_center":        true,
	"test_accounts":         true,
	"firebase":              true,
}

// ValidateProposalPath enforces defense-in-depth path validation for `devinfo.pr_open`
// matching internal/mcp.ValidateDevinfoPath even when payloads are injected directly into outbox.
func ValidateProposalPath(rawPath, appKey string) (string, error) {
	if !ReAppKey.MatchString(appKey) {
		return "", fmt.Errorf("%w: invalid app_key %q", ErrProposalPathNotAllowed, appKey)
	}
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", fmt.Errorf("%w: target path is required", ErrProposalPathNotAllowed)
	}
	if strings.ContainsAny(p, "\\\x00\r\n") || strings.HasPrefix(p, "/") || strings.Contains(p, "..") {
		return "", fmt.Errorf("%w: path traversal or absolute path %q is refused", ErrProposalPathNotAllowed, rawPath)
	}
	cleaned := path.Clean(p)
	if cleaned != p && cleaned != strings.TrimPrefix(p, "./") {
		return "", fmt.Errorf("%w: non-canonical path %q is refused", ErrProposalPathNotAllowed, rawPath)
	}
	cleaned = strings.TrimPrefix(cleaned, "./")
	low := strings.ToLower(cleaned)

	for _, pref := range forbiddenProposalPrefixes {
		if strings.HasPrefix(low, pref) || low == strings.TrimSuffix(pref, "/") {
			return "", fmt.Errorf("%w: path %q touches protected/secret area %q", ErrProposalPathNotAllowed, cleaned, pref)
		}
	}
	if forbiddenProposalExactFiles[low] {
		return "", fmt.Errorf("%w: protected file %q cannot be modified via proposal", ErrProposalPathNotAllowed, cleaned)
	}
	for _, ext := range forbiddenProposalSecretExtensions {
		if strings.HasSuffix(low, ext) || strings.Contains(low, ext+".") {
			return "", fmt.Errorf("%w: path %q contains forbidden secret extension %q", ErrProposalPathNotAllowed, cleaned, ext)
		}
	}
	if !reAllowedProposalPath.MatchString(cleaned) {
		return "", fmt.Errorf("%w: path %q is outside allowed registry allowlist", ErrProposalPathNotAllowed, cleaned)
	}
	if strings.HasPrefix(cleaned, "registry/apps/") {
		expected := "registry/apps/" + appKey + ".yaml"
		if cleaned != expected {
			return "", fmt.Errorf("%w: path %q does not match app_key %q", ErrProposalPathNotAllowed, cleaned, appKey)
		}
	}
	return cleaned, nil
}

// ValidateProposalBranch enforces that proposals push strictly to `proposal/*` or `proposals/*`
// (Master Plan Part 20.0 R10 & Part 22.10) — never `main`, `match/*`, or arbitrary refs.
func ValidateProposalBranch(rawBranch string) (string, error) {
	b := strings.TrimSpace(rawBranch)
	if !isSafeGitBranchName(b) || !reAllowedProposalBranch.MatchString(b) {
		return "", fmt.Errorf("%w: branch %q must match proposal/* or proposals/*", ErrProposalPathNotAllowed, rawBranch)
	}
	if strings.Contains(b, "//") || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".lock") {
		return "", fmt.Errorf("%w: malformed proposal branch %q", ErrProposalPathNotAllowed, rawBranch)
	}
	return b, nil
}

// PROpenExecutorConfig configures PROpenExecutor.
type PROpenExecutorConfig struct {
	Hub    *HubService
	TeamID string
	Now    func() time.Time
	Logger *slog.Logger
}

// PROpenExecutor implements both outbox.Executor and outbox.Checker for `outbox.KindDevinfoPROpen` (`devinfo.pr_open`).
type PROpenExecutor struct {
	hub    *HubService
	teamID string
	now    func() time.Time
	logger *slog.Logger
}

var (
	_ outbox.Executor = (*PROpenExecutor)(nil)
	_ outbox.Checker  = (*PROpenExecutor)(nil)
)

// NewPROpenExecutor constructs a PROpenExecutor backed by HubService.
func NewPROpenExecutor(cfg PROpenExecutorConfig) *PROpenExecutor {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &PROpenExecutor{
		hub:    cfg.Hub,
		teamID: normalizeTeamID(cfg.TeamID),
		now:    nowFn,
		logger: logger,
	}
}

// Execute runs a `devinfo.pr_open` outbox side effect:
//  1. Performs defense-in-depth validation of path, branch, GitHub app/purpose, plaintext secrets,
//     and secret-reference immutability.
//  2. Fetches `main` into the bare mirror, applies `content_yaml` in an isolated detached worktree,
//     and verifies the resulting tree passes `devinfo.Verify` BEFORE pushing.
//  3. Checks remote idempotently (existing open PR or existing head branch), commits with Master Plan 9.2
//     trailers, pushes using ephemeral askpass/SSH auth (never in `.git/config`), opens PR with labels,
//     and records `devinfo.pr_opened` audit.
//  4. Leaves ambiguous 5xx / timeout outcomes unclassified/Uncertain so outbox never auto-replays.
func (e *PROpenExecutor) Execute(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	if e.hub == nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: errors.New("devinfo.pr_open: HubService is required")}
	}

	var payload PROpenPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: decode payload: %w", err)}
	}

	// 1. Defense-in-depth validation BEFORE any fetch, push, or API call.
	targetPath, err := ValidateProposalPath(payload.Path, payload.AppKey)
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	branch, err := ValidateProposalBranch(payload.Branch)
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	if strings.TrimSpace(payload.ContentYAML) == "" {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: errors.New("devinfo.pr_open: content_yaml is required")}
	}
	if payload.GitHubApp != "" && payload.GitHubApp != string(tokens.GitHubAppDevinfo) {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("devinfo.pr_open: invalid github_app %q (requires %q)", payload.GitHubApp, tokens.GitHubAppDevinfo),
		}
	}
	if payload.GitHubPurpose != "" && payload.GitHubPurpose != string(tokens.PurposeDevinfoPROpen) {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("devinfo.pr_open: invalid github_purpose %q (requires %q)", payload.GitHubPurpose, tokens.PurposeDevinfoPROpen),
		}
	}
	if pt := DetectPlaintextSecrets(targetPath, []byte(payload.ContentYAML)); len(pt) > 0 {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("%w: plaintext secret material detected in proposal for %s", ErrProposalSecretDetected, targetPath),
		}
	}
	var proposedDoc any
	if err := yaml.Unmarshal([]byte(payload.ContentYAML), &proposedDoc); err != nil || proposedDoc == nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: invalid YAML content: %w", err)}
	}

	// 2. Load configured V6 devinfo remote.
	remote, err := e.hub.GetRemote(ctx, e.teamID)
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	mainBranch := remote.EffectiveMainBranch()
	actor := strings.TrimSpace(payload.InitiatorID)
	if actor == "" {
		actor = strings.TrimSpace(req.SideEffect.InitiatorID)
	}
	if actor == "" {
		actor = "guildhall-hub"
	}

	// 3. Resolve write auth (guildhall-devinfo `contents:write,pull_requests:write` on GitHub,
	//    or `WriteSecretRef` on non-GitHub hosts).
	writeAuth, err := e.hub.resolveWriteAuth(ctx, remote, actor)
	if err != nil {
		return outbox.ExecResult{}, classifyTokenErr(err)
	}
	defer writeAuth.Zero()

	isGitHub := remote.EffectiveHostKind() == RemoteHostGitHub && e.hub.github != nil
	var ghOwner, ghRepo string
	if isGitHub {
		var ok bool
		ghOwner, ghRepo, ok = remote.GitHubCoords()
		if !ok {
			return outbox.ExecResult{}, &outbox.PermanentError{
				Err: fmt.Errorf("%w: cannot resolve GitHub owner/repo for devinfo.pr_open", ErrInvalidRemoteURL),
			}
		}
		// Idempotency check #1: if an open PR already exists for this exact proposal branch, confirm cleanly!
		existingPRs, lerr := e.hub.github.ListOpenPRs(ctx, writeAuth.Secret, ghOwner, ghRepo, branch)
		if lerr != nil {
			return outbox.ExecResult{}, lerr
		}
		if len(existingPRs) > 0 {
			existing := existingPRs[0]
			e.ensurePRLabelsBestEffort(ctx, writeAuth.Secret, ghOwner, ghRepo, existing.Number, payload.Labels)
			return outbox.ExecResult{
				Summary: formatPRSummary(existing),
			}, nil
		}
	}

	// 4. Fetch latest `main` into bare mirror using read auth.
	readAuth, err := e.hub.resolveReadAuth(ctx, remote, actor)
	if err != nil {
		return outbox.ExecResult{}, classifyTokenErr(err)
	}
	defer readAuth.Zero()

	mainSHA, _, err := e.hub.mirror.FetchMainAndMatch(ctx, remote, readAuth)
	if err != nil {
		return outbox.ExecResult{}, classifyFetchErr(ctx, err)
	}

	// Defense-in-depth: for registry/apps/<app>.yaml, ensure secret-referencing fields are unchanged from main.
	if strings.HasPrefix(targetPath, "registry/apps/") {
		baseRaw, found, rerr := e.hub.mirror.ReadFileAtCommit(ctx, mainSHA, targetPath)
		if rerr != nil {
			return outbox.ExecResult{}, &outbox.PermanentError{Err: rerr}
		}
		var baseDoc any
		if found && len(baseRaw) > 0 {
			if uerr := yaml.Unmarshal(baseRaw, &baseDoc); uerr != nil {
				return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: parse base %s: %w", targetPath, uerr)}
			}
		}
		if err := guardProposalSecretRefs(baseDoc, proposedDoc); err != nil {
			return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
		}
	}

	// 5. Apply change in isolated temp worktree, verify with real `devinfo.Verify`, commit, and push idempotently.
	var commitSHA string
	var remoteBranchSHA string
	remoteBranchSHA, err = e.hub.mirror.LSRemoteRef(ctx, remote, readAuth, "refs/heads/"+branch)
	if err != nil {
		return outbox.ExecResult{}, classifyFetchErr(ctx, err)
	}

	if err := e.hub.mirror.WithTempWorktree(ctx, mainSHA, func(wtDir string) error {
		dst := filepath.Join(wtDir, filepath.FromSlash(targetPath))
		if werr := writeFileAtomic(dst, []byte(payload.ContentYAML), 0o644); werr != nil {
			return &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: write %s: %w", targetPath, werr)}
		}

		// Mandatory pre-push `devinfo.Verify` gate!
		winProv := e.hub.resolveWindowsProvider(ctx)
		verifyRep, verr := Verify(ctx, VerifyOptions{
			RepoDir:         wtDir,
			WindowsProvider: winProv,
			Strict:          e.hub.strictVerify,
			Now:             e.now().UTC(),
		})
		if verr != nil {
			return &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: devinfo verify error: %s", sanitizeErrorForLog(verr))}
		}
		if verifyRep == nil || !verifyRep.OK {
			return &outbox.PermanentError{
				Err: fmt.Errorf("%w: proposed change to %s failed devinfo verify (%s)",
					ErrVerifyFailed, targetPath, formatVerifySummary(verifyRep, nil)),
			}
		}

		// Idempotency check #2: if the remote branch was already pushed on an earlier interrupted attempt,
		// do not fail with non-fast-forward; reuse the remote branch to create the PR.
		if remoteBranchSHA != "" {
			commitSHA = remoteBranchSHA
			return nil
		}

		// Stage ONLY targetPath.
		if _, aerr := e.hub.mirror.runGit(ctx, wtDir, nil, nil, "add", "--", targetPath); aerr != nil {
			return &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: git add %s: %w", targetPath, aerr)}
		}

		// Refuse empty diff if nothing changed vs main.
		if _, derr := e.hub.mirror.runGit(ctx, wtDir, nil, nil, "diff", "--cached", "--quiet", "--", targetPath); derr == nil {
			return &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: proposed %s has no changes relative to %s", targetPath, mainBranch)}
		}

		// Build Master Plan 9.2 commit author/committer + trailers.
		commitEnv, commitMsg := e.buildProposalCommit(ctx, payload, targetPath, actor)
		if _, cerr := e.hub.mirror.runGit(ctx, wtDir, commitEnv, nil, "commit", "--no-verify", "-m", commitMsg); cerr != nil {
			return &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: git commit: %w", cerr)}
		}
		shaOut, serr := e.hub.mirror.runGit(ctx, wtDir, nil, nil, "rev-parse", "HEAD")
		if serr != nil {
			return &outbox.PermanentError{Err: fmt.Errorf("devinfo.pr_open: rev-parse HEAD: %w", serr)}
		}
		commitSHA = strings.TrimSpace(shaOut)

		// Push branch using ephemeral credentials (NEVER in .git/config).
		return e.hub.mirror.PushWorktreeHEAD(ctx, remote, writeAuth, wtDir, branch)
	}); err != nil {
		return outbox.ExecResult{}, err
	}

	// 6. Open Pull Request on GitHub (or conclude branch push on non-GitHub hosts).
	if !isGitHub {
		e.auditPROpened(ctx, actor, payload, targetPath, branch, commitSHA, 0, "", req.SideEffect.ID)
		return outbox.ExecResult{
			Summary: fmt.Sprintf("pushed %s (%s)", branch, shortSHA(commitSHA)),
		}, nil
	}

	prTitle := strings.TrimSpace(payload.Title)
	if prTitle == "" {
		prTitle = fmt.Sprintf("[proposal] Update %s", targetPath)
	}
	prBody := e.renderProposalPRBody(ctx, payload, targetPath, actor)

	pr, perr := e.hub.github.CreatePR(ctx, writeAuth.Secret, ghOwner, ghRepo, CreatePRInput{
		Title: prTitle,
		Body:  prBody,
		Head:  branch,
		Base:  mainBranch,
	})
	if perr != nil {
		// Handle GitHub HTTP 422 duplicate PR race idempotently.
		var httpErr *outbox.HTTPStatusError
		if errors.As(perr, &httpErr) && httpErr.StatusCode == 422 {
			if existingPRs, lerr := e.hub.github.ListOpenPRs(ctx, writeAuth.Secret, ghOwner, ghRepo, branch); lerr == nil && len(existingPRs) > 0 {
				existing := existingPRs[0]
				e.ensurePRLabelsBestEffort(ctx, writeAuth.Secret, ghOwner, ghRepo, existing.Number, payload.Labels)
				e.auditPROpened(ctx, actor, payload, targetPath, branch, commitSHA, existing.Number, existing.HTMLURL, req.SideEffect.ID)
				return outbox.ExecResult{Summary: formatPRSummary(existing)}, nil
			}
		}
		// HTTP 5xx, timeouts, and 429/4xx propagate directly to outbox.Engine's C19 classifier:
		// 5xx & timeouts -> StateUncertain (never auto-replayed!); 4xx -> StateFailed; 429/dial -> retry.
		return outbox.ExecResult{}, perr
	}

	labels := payload.Labels
	if len(labels) == 0 {
		labels = []string{"guild-hall", "agent-proposal"}
	}
	e.ensurePRLabelsBestEffort(ctx, writeAuth.Secret, ghOwner, ghRepo, pr.Number, labels)
	e.auditPROpened(ctx, actor, payload, targetPath, branch, commitSHA, pr.Number, pr.HTMLURL, req.SideEffect.ID)

	return outbox.ExecResult{
		Summary: formatPRSummary(pr),
	}, nil
}

// Check implements the strictly read-only outbox.Checker for `devinfo.pr_open` (Master Plan C19 CheckSideEffect).
func (e *PROpenExecutor) Check(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	checkedAt := e.now().UTC().UnixMilli()
	if e.hub == nil {
		return outbox.CheckResult{}, errors.New("devinfo.pr_open check: HubService is required")
	}
	var payload PROpenPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("devinfo.pr_open check: decode payload: %w", err)
	}
	branch, err := ValidateProposalBranch(payload.Branch)
	if err != nil {
		return outbox.CheckResult{}, err
	}

	remote, err := e.hub.GetRemote(ctx, e.teamID)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	readAuth, err := e.hub.resolveReadAuth(ctx, remote, "guildhall-hub")
	if err != nil {
		return outbox.CheckResult{}, err
	}
	defer readAuth.Zero()

	if remote.EffectiveHostKind() == RemoteHostGitHub && e.hub.github != nil {
		owner, repo, ok := remote.GitHubCoords()
		if !ok {
			return outbox.CheckResult{}, ErrInvalidRemoteURL
		}
		prs, err := e.hub.github.ListOpenPRs(ctx, readAuth.Secret, owner, repo, branch)
		if err != nil {
			return outbox.CheckResult{}, err
		}
		if len(prs) > 0 {
			pr := prs[0]
			return outbox.CheckResult{
				SideEffectID: req.SideEffect.ID,
				Found:        true,
				Summary:      fmt.Sprintf("PR #%d open for %s (%s)", pr.Number, branch, pr.HTMLURL),
				CheckedAt:    checkedAt,
			}, nil
		}
	}

	sha, err := e.hub.mirror.LSRemoteRef(ctx, remote, readAuth, "refs/heads/"+branch)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	if sha != "" {
		if remote.EffectiveHostKind() != RemoteHostGitHub {
			return outbox.CheckResult{
				SideEffectID: req.SideEffect.ID,
				Found:        true,
				Summary:      fmt.Sprintf("branch %s present on remote at %s", branch, shortSHA(sha)),
				CheckedAt:    checkedAt,
			}, nil
		}
		return outbox.CheckResult{
			SideEffectID: req.SideEffect.ID,
			Found:        false,
			Summary:      fmt.Sprintf("branch %s pushed (%s), no open PR found", branch, shortSHA(sha)),
			CheckedAt:    checkedAt,
		}, nil
	}
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        false,
		Summary:      fmt.Sprintf("no branch or PR found for %s", branch),
		CheckedAt:    checkedAt,
	}, nil
}

func (e *PROpenExecutor) ensurePRLabelsBestEffort(ctx context.Context, tok secrets.Secret, owner, repo string, number int, labels []string) {
	if len(labels) == 0 || e.hub.github == nil {
		return
	}
	if err := e.hub.github.AddLabels(ctx, tok, owner, repo, number, labels); err != nil {
		e.logger.Warn("devinfo.pr_open: add labels failed (PR already created)",
			"pr", number, "repo", owner+"/"+repo, "err", err)
	}
}

func (e *PROpenExecutor) buildProposalCommit(ctx context.Context, payload PROpenPayload, targetPath, actor string) ([]string, string) {
	ident, _ := e.hub.members.LookupMember(ctx, actor)
	authorName := strings.TrimSpace(ident.GitName)
	if authorName == "" {
		authorName = strings.TrimSpace(ident.Name)
	}
	if authorName == "" {
		authorName = actor
	}
	authorEmail := strings.TrimSpace(ident.GitEmail)
	if authorEmail == "" {
		authorEmail = sanitizeEmailLocal(actor) + "@guildhall.invalid"
	}

	env := []string{
		"GIT_AUTHOR_NAME=" + authorName,
		"GIT_AUTHOR_EMAIL=" + authorEmail,
		"GIT_COMMITTER_NAME=" + HubCommitterName,
		"GIT_COMMITTER_EMAIL=" + HubCommitterEmail,
	}

	subject := strings.TrimSpace(payload.Title)
	if subject == "" {
		subject = fmt.Sprintf("Update %s", targetPath)
	}
	subject = strings.ReplaceAll(strings.ReplaceAll(subject, "\r", " "), "\n", " ")

	var b strings.Builder
	b.WriteString(subject)
	b.WriteString("\n\n")
	if reason := strings.TrimSpace(payload.Reason); reason != "" {
		b.WriteString(reason)
		b.WriteString("\n\n")
	}

	// Master Plan 9.2 trailers.
	seenCo := map[string]bool{actor: true}
	for _, cid := range payload.CosenderIDs {
		cid = strings.TrimSpace(cid)
		if cid == "" || seenCo[cid] {
			continue
		}
		seenCo[cid] = true
		ci, _ := e.hub.members.LookupMember(ctx, cid)
		cName := strings.TrimSpace(ci.GitName)
		if cName == "" {
			cName = strings.TrimSpace(ci.Name)
		}
		if cName == "" {
			cName = cid
		}
		cEmail := strings.TrimSpace(ci.GitEmail)
		if cEmail == "" {
			cEmail = sanitizeEmailLocal(cid) + "@guildhall.invalid"
		}
		fmt.Fprintf(&b, "Co-authored-by: %s <%s>\n", cName, cEmail)
	}

	initBy := authorEmail
	if ident.FeishuOpenID != "" {
		initBy = fmt.Sprintf("%s (feishu:%s)", authorEmail, ident.FeishuOpenID)
	}
	fmt.Fprintf(&b, "Guild-Hall-Initiated-By: %s\n", initBy)
	if tid := strings.TrimSpace(payload.ThreadID); tid != "" {
		fmt.Fprintf(&b, "Guild-Hall-Thread: %s\n", tid)
	}
	if turnID := strings.TrimSpace(payload.TurnID); turnID != "" {
		fmt.Fprintf(&b, "Guild-Hall-Turn: %s\n", turnID)
	}
	b.WriteString("Guild-Hall-Backend: devinfo-proposal\n")

	return env, b.String()
}

func (e *PROpenExecutor) renderProposalPRBody(ctx context.Context, payload PROpenPayload, targetPath, actor string) string {
	ident, _ := e.hub.members.LookupMember(ctx, actor)
	initLabel := actor
	if ident.GitHubLogin != "" && ident.Name != "" {
		initLabel = fmt.Sprintf("@%s (%s)", strings.TrimPrefix(ident.GitHubLogin, "@"), ident.Name)
	} else if ident.GitHubLogin != "" {
		initLabel = "@" + strings.TrimPrefix(ident.GitHubLogin, "@")
	} else if ident.Name != "" {
		initLabel = ident.Name
	}

	var b strings.Builder
	if reason := strings.TrimSpace(payload.Reason); reason != "" {
		b.WriteString(reason)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "- **App key:** `%s`\n", payload.AppKey)
	fmt.Fprintf(&b, "- **Registry path:** `%s`\n", targetPath)
	b.WriteString("\n---\n")
	fmt.Fprintf(&b, "Initiated by: %s via Guild Hall\n", initLabel)
	if tid := strings.TrimSpace(payload.ThreadID); tid != "" {
		fmt.Fprintf(&b, "Thread: %s", tid)
		if turnID := strings.TrimSpace(payload.TurnID); turnID != "" {
			fmt.Fprintf(&b, " · Turn: %s", turnID)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (e *PROpenExecutor) auditPROpened(ctx context.Context, actor string, payload PROpenPayload, targetPath, branch, commitSHA string, prNum int, prURL, intentID string) {
	if e.hub.audit == nil {
		return
	}
	details := map[string]any{
		"app_key":    payload.AppKey,
		"path":       targetPath,
		"branch":     branch,
		"commit_sha": commitSHA,
		"initiator":  actor,
		"intent_id":  intentID,
	}
	if prNum > 0 {
		details["pr_number"] = prNum
	}
	if prURL != "" {
		details["pr_url"] = prURL
	}
	if err := e.hub.audit.Append(ctx, AuditEvent{
		Actor:      "guildhall-hub",
		OnBehalfOf: actor,
		Action:     AuditActionPROpened,
		Target:     targetPath,
		Details:    details,
	}); err != nil {
		e.logger.Warn("devinfo.pr_open: audit devinfo.pr_opened failed", "path", targetPath, "err", err)
	}
}

func guardProposalSecretRefs(baseDoc, proposedDoc any) error {
	propMap, ok := proposedDoc.(map[string]any)
	if !ok {
		return nil
	}
	baseMap, _ := baseDoc.(map[string]any)
	return checkProposalSecretFields(baseMap, propMap, "")
}

func checkProposalSecretFields(base, prop map[string]any, prefix string) error {
	for k, v := range prop {
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		var baseVal any
		if base != nil {
			baseVal = base[k]
		}
		if proposalSecretRefFields[k] {
			if !reflect.DeepEqual(baseVal, v) {
				return fmt.Errorf("%w: proposal may not add or modify secret field %q", ErrProposalPathNotAllowed, fullKey)
			}
			continue
		}
		if strVal, ok := v.(string); ok {
			if looksLikeProposalSecretRef(strVal) && !reflect.DeepEqual(baseVal, v) {
				return fmt.Errorf("%w: field %q references forbidden secret path %q", ErrProposalPathNotAllowed, fullKey, strVal)
			}
		}
		if subProp, ok := v.(map[string]any); ok {
			var subBase map[string]any
			if base != nil {
				subBase, _ = base[k].(map[string]any)
			}
			if err := checkProposalSecretFields(subBase, subProp, fullKey); err != nil {
				return err
			}
		}
		if subSlice, ok := v.([]any); ok {
			for i, elem := range subSlice {
				elemKey := fmt.Sprintf("%s[%d]", fullKey, i)
				if s, ok := elem.(string); ok && looksLikeProposalSecretRef(s) {
					return fmt.Errorf("%w: field %q references forbidden secret path %q", ErrProposalPathNotAllowed, elemKey, s)
				}
				if em, ok := elem.(map[string]any); ok {
					if err := checkProposalSecretFields(nil, em, elemKey); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func looksLikeProposalSecretRef(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	for _, pref := range forbiddenProposalPrefixes {
		if strings.HasPrefix(low, pref) {
			return true
		}
	}
	for _, ext := range forbiddenProposalSecretExtensions {
		if strings.HasSuffix(low, ext) || strings.Contains(low, ext+".") {
			return true
		}
	}
	return false
}

func classifyTokenErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, tokens.ErrGitHubUnavailable) {
		return &outbox.RetryableError{Err: err, NoEffect: true}
	}
	return &outbox.PermanentError{Err: err}
}

func classifyFetchErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return &outbox.RetryableError{Err: err, NoEffect: true}
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "could not resolve host") ||
		strings.Contains(low, "failed to connect") ||
		strings.Contains(low, "connection refused") ||
		strings.Contains(low, "temporary failure") {
		return &outbox.RetryableError{Err: err, NoEffect: true}
	}
	return &outbox.PermanentError{Err: err}
}

func formatPRSummary(pr PullRequest) string {
	if pr.HTMLURL != "" {
		return fmt.Sprintf("pr #%d (%s)", pr.Number, pr.HTMLURL)
	}
	return fmt.Sprintf("pr #%d", pr.Number)
}

func sanitizeEmailLocal(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "guildhall-hub"
	}
	return b.String()
}
