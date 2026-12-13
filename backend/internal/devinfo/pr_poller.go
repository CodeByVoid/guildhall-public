//go:build cgo

package devinfo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// PRPollerConfig configures PRPoller.
type PRPollerConfig struct {
	Hub          *HubService
	TeamID       string
	PollInterval time.Duration // defaults to DefaultPRPollInterval (60 s)
	Now          func() time.Time
	Logger       *slog.Logger
}

// PRCheckOutcome describes the verification and status-check result for one open PR during PollOnce.
type PRCheckOutcome struct {
	PRNumber     int
	HeadRef      string
	HeadSHA      string
	Skipped      bool // true when HeadSHA was already verified and published on an earlier poll
	Passed       bool
	VerifyJobID  string
	StatusPosted bool
	AlertRaised  bool
	Summary      string
	Findings     []Finding
	Err          error
}

// PollReport summarizes one execution of PRPoller.PollOnce.
type PollReport struct {
	PolledAt time.Time
	Checked  []PRCheckOutcome
}

// PRPoller polls open pull requests on guild-devinfo every 60 s, executes `devinfo_verify` as a
// hub light job on each unverified or force-pushed head commit, and publishes the required
// `devinfo-verify` GitHub commit status using an installation token requested strictly with
// `statuses: write` only (WP-119 step 2 [DC], Master Plan Part 20.0 R10).
type PRPoller struct {
	hub      *HubService
	teamID   string
	interval time.Duration
	now      func() time.Time
	logger   *slog.Logger

	mu            sync.Mutex
	verifiedHeads map[int]string // pr number -> last verified & status-published head SHA
}

// NewPRPoller constructs a PRPoller backed by HubService.
func NewPRPoller(cfg PRPollerConfig) *PRPoller {
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = DefaultPRPollInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &PRPoller{
		hub:           cfg.Hub,
		teamID:        normalizeTeamID(cfg.TeamID),
		interval:      interval,
		now:           nowFn,
		logger:        logger,
		verifiedHeads: make(map[int]string),
	}
}

// Interval returns the configured poll interval (default 60 s).
func (p *PRPoller) Interval() time.Duration { return p.interval }

// Run executes PollOnce immediately and then on every PollInterval tick until ctx is cancelled.
func (p *PRPoller) Run(ctx context.Context) error {
	if _, err := p.PollOnce(ctx); err != nil && ctx.Err() == nil {
		p.logger.Warn("devinfo: initial PR poll failed", "err", err)
	}
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := p.PollOnce(ctx); err != nil && ctx.Err() == nil {
				p.logger.Warn("devinfo: periodic PR poll failed", "err", err)
			}
		}
	}
}

// PollOnce performs one deterministic poll pass over open PRs of guild-devinfo:
//  1. Resolves the configured V6 devinfo remote and mints a read-only token (`contents: read`).
//  2. Lists open PRs; skips any PR whose head SHA was already verified (re-runs on force-push).
//  3. Fetches the PR head (and base) into the bare mirror, runs a `devinfo_verify` light job
//     (with `--scan-range <base>..<head>` when base is present, or `--match-branch` for `match/*`).
//  4. Publishes GitHub commit status `devinfo-verify` via a dedicated token minted STRICTLY with
//     `statuses: write` only (`tokens.PurposeDevinfoStatus`, R10).
//  5. Raises `devinfo_verify_failed` alert on verification failure; never leaks secret bytes.
func (p *PRPoller) PollOnce(ctx context.Context) (PollReport, error) {
	rep := PollReport{PolledAt: p.now().UTC()}
	if p.hub == nil {
		return rep, errors.New("devinfo: HubService is required for PRPoller")
	}
	if p.hub.github == nil {
		return rep, errors.New("devinfo: GitHub client is not configured for PRPoller")
	}

	remote, err := p.hub.GetRemote(ctx, p.teamID)
	if err != nil {
		return rep, err
	}
	if remote.EffectiveHostKind() != RemoteHostGitHub {
		// Non-GitHub hosts run CI natively; hub pin gate remains authoritative (Dev Plan §21.6).
		return rep, nil
	}
	owner, repo, ok := remote.GitHubCoords()
	if !ok {
		return rep, fmt.Errorf("%w: cannot resolve GitHub owner/repo for PR poller", ErrInvalidRemoteURL)
	}

	readAuth, err := p.hub.resolveReadAuth(ctx, remote, "guildhall-hub")
	if err != nil {
		return rep, fmt.Errorf("devinfo: resolve read auth for PR poll: %w", err)
	}
	defer readAuth.Zero()

	prs, err := p.hub.github.ListOpenPRs(ctx, readAuth.Secret, owner, repo, "")
	if err != nil {
		return rep, fmt.Errorf("devinfo: list open PRs on %s/%s: %w", owner, repo, err)
	}

	openSet := make(map[int]struct{}, len(prs))
	for _, pr := range prs {
		openSet[pr.Number] = struct{}{}
		outcome := p.processPR(ctx, remote, readAuth, pr)
		rep.Checked = append(rep.Checked, outcome)
	}

	// Prune closed/merged PRs from cache so memory remains bounded.
	p.mu.Lock()
	for num := range p.verifiedHeads {
		if _, stillOpen := openSet[num]; !stillOpen {
			delete(p.verifiedHeads, num)
		}
	}
	p.mu.Unlock()

	return rep, nil
}

func (p *PRPoller) processPR(ctx context.Context, remote RemoteConfig, readAuth GitAuthMaterial, pr PullRequest) PRCheckOutcome {
	out := PRCheckOutcome{
		PRNumber: pr.Number,
		HeadRef:  pr.HeadRef,
		HeadSHA:  strings.TrimSpace(pr.HeadSHA),
	}

	// Fast path: skip already-verified unchanged SHA without spawning git fetch;
	// force-push changes HeadSHA and triggers a fresh fetch + verify.
	if out.HeadSHA != "" {
		p.mu.Lock()
		prevSHA := p.verifiedHeads[pr.Number]
		p.mu.Unlock()
		if prevSHA == out.HeadSHA {
			out.Skipped = true
			return out
		}
	}

	if err := p.hub.mirror.FetchPRCommit(ctx, remote, readAuth, pr); err != nil {
		out.Err = err
		out.Summary = truncateStatusDescription("devinfo-verify error: " + sanitizeErrorForLog(err))
		return out
	}
	if out.HeadSHA == "" {
		if shaOut, rerr := p.hub.mirror.runGit(ctx, p.hub.mirror.BarePath(), nil, nil,
			"rev-parse", "--verify", fmt.Sprintf("refs/devinfo-pr/%d/head^{commit}", pr.Number)); rerr == nil {
			out.HeadSHA = strings.TrimSpace(shaOut)
		}
	}
	if out.HeadSHA == "" {
		out.Err = fmt.Errorf("devinfo: PR #%d has empty head SHA", pr.Number)
		return out
	}

	// Re-check cache after resolving HeadSHA from mirror (when server omitted head.sha).
	p.mu.Lock()
	prevSHA := p.verifiedHeads[pr.Number]
	p.mu.Unlock()
	if prevSHA != "" && prevSHA == out.HeadSHA {
		out.Skipped = true
		return out
	}

	matchBranch := ""
	if strings.HasPrefix(pr.HeadRef, remote.EffectiveMatchPrefix()) {
		matchBranch = fmt.Sprintf("refs/devinfo-pr/%d/head", pr.Number)
	}

	baseSHA := strings.TrimSpace(pr.BaseSHA)
	if baseSHA == "" && strings.TrimSpace(pr.BaseRef) != "" && isSafeGitBranchName(pr.BaseRef) {
		if bOut, berr := p.hub.mirror.runGit(ctx, p.hub.mirror.BarePath(), nil, nil,
			"rev-parse", "--verify", "refs/heads/"+pr.BaseRef+"^{commit}"); berr == nil {
			baseSHA = strings.TrimSpace(bOut)
		}
	}

	jobRes, runErr := p.hub.verifyRunner.RunVerifyJob(ctx, VerifyJobRequest{
		TeamID:          p.teamID,
		CommitSHA:       out.HeadSHA,
		BaseSHA:         baseSHA,
		MatchBranch:     matchBranch,
		InitiatorID:     "system",
		Strict:          p.hub.strictVerify,
		WindowsProvider: p.hub.resolveWindowsProvider(ctx),
		Purpose:         "pr_poll",
		PRNumber:        pr.Number,
	})

	out.VerifyJobID = jobRes.JobID
	out.Summary = jobRes.Summary
	if out.Summary == "" {
		out.Summary = formatVerifySummary(jobRes.Report, runErr)
	}
	if jobRes.Report != nil {
		out.Findings = append([]Finding(nil), jobRes.Report.Findings...)
	}
	out.Passed = runErr == nil && jobRes.Report != nil && jobRes.Report.OK

	// Publish `devinfo-verify` commit status using strictly `statuses: write`-only token (R10).
	if serr := p.hub.publishCommitStatus(ctx, remote, out.HeadSHA, out.Passed, out.Summary, "guildhall-hub"); serr != nil {
		out.Err = serr
		p.logger.Warn("devinfo: publish PR devinfo-verify status failed",
			"pr", pr.Number, "sha", shortSHA(out.HeadSHA), "err", serr)
	} else {
		out.StatusPosted = true
		// Mark SHA verified ONLY after status check has been published successfully.
		p.mu.Lock()
		p.verifiedHeads[pr.Number] = out.HeadSHA
		p.mu.Unlock()
	}

	// Raise `devinfo_verify_failed` alert when PR fails verification; clear when PR becomes clean.
	dedupeKey := fmt.Sprintf("devinfo_verify_failed:pr:%d", pr.Number)
	if !out.Passed {
		p.hub.raiseVerifyFailedAlert(ctx, verifyAlertInput{
			SubjectRef: fmt.Sprintf("devinfo:pr:%d", pr.Number),
			DedupeKey:  dedupeKey,
			TeamID:     p.teamID,
			PRNumber:   pr.Number,
			Branch:     pr.HeadRef,
			CommitSHA:  out.HeadSHA,
			JobID:      out.VerifyJobID,
			Purpose:    "pr_poll",
			Report:     jobRes.Report,
			ExecErr:    runErr,
		})
		out.AlertRaised = true
	} else {
		p.hub.resolveVerifyAlert(ctx, dedupeKey, fmt.Sprintf("PR #%d devinfo-verify passed at %s", pr.Number, shortSHA(out.HeadSHA)))
	}

	if runErr != nil && out.Err == nil {
		out.Err = runErr
	}
	return out
}
