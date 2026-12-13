package larkcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

const (
	// DefaultTimeout is Master Plan C25 `larkcli.timeout_s = 60`.
	DefaultTimeout = 60 * time.Second
	// DefaultMaxRetries is Master Plan C25 retry limit (up to 3 retries on 429 / idempotent 5xx).
	DefaultMaxRetries = 3
	// DefaultRateLimitRetryAfter is Master Plan C25 fallback backoff when Feishu omits Retry-After.
	DefaultRateLimitRetryAfter = 2 * time.Second

	// Environment variables passed exclusively to a single child `lark-cli` process (never logged,
	// never placed in argv).
	EnvBrand           = "LARK_CLI_BRAND"
	EnvAPIBase         = "FEISHU_API_BASE"
	EnvUserAccessToken = "LARK_CLI_USER_ACCESS_TOKEN"
	EnvBotAccessToken  = "LARK_CLI_BOT_ACCESS_TOKEN"
	EnvIdempotencyKey  = "LARK_CLI_IDEMPOTENCY_KEY"

	feishuCodeRateLimited      = 99991400
	feishuCodeRateLimitedBurst = 99991401
	feishuCodeTokenInvalid     = 99991663
	feishuCodeTenantExpire     = 99991668
)

// ConcurrencyForProfile returns Master Plan C25's `larkcli.concurrency` cap:
// 1 on lean (8 GB baseline), 2 on standard (16 GB), 2 on plus (24 GB+).
func ConcurrencyForProfile(p limits.Name) int {
	switch p {
	case limits.Standard, limits.Plus:
		return 2
	default:
		return 1
	}
}

// UserTokenProvider hands out short-lived per-member Feishu user access tokens (`*tokens.Broker`
// satisfies this interface directly; Master Plan C8, C25).
type UserTokenProvider interface {
	GetFeishuUserToken(ctx context.Context, memberID string) (tokens.FeishuHandout, error)
}

// BotTokenProvider provides the Guild Hall Feishu bot's tenant_access_token for `--as bot` calls.
type BotTokenProvider interface {
	GetFeishuBotToken(ctx context.Context) (secrets.Secret, error)
}

// BotTokenFunc adapts a function to BotTokenProvider.
type BotTokenFunc func(ctx context.Context) (secrets.Secret, error)

// GetFeishuBotToken calls f(ctx).
func (f BotTokenFunc) GetFeishuBotToken(ctx context.Context) (secrets.Secret, error) {
	return f(ctx)
}

// StaticBotToken returns a BotTokenProvider returning a fresh copy of tok (for tests and wiring).
func StaticBotToken(tok secrets.Secret) BotTokenProvider {
	return BotTokenFunc(func(context.Context) (secrets.Secret, error) {
		if tok.IsEmpty() {
			return secrets.Secret{}, ErrBotTokenUnavailable
		}
		return secrets.NewSecret(tok.Value()), nil
	})
}

// Config configures a larkcli.Client.
type Config struct {
	Binary string // default "lark-cli"
	// APIBase defaults to config.DefaultFeishuAPIBase ("https://open.feishu.cn", Q3).
	APIBase string
	// Domain optionally enforces C25's `feishu.domain` ("feishu" or ""). Any other value is refused.
	Domain string
	// StrictChinaTenant rejects international Lark domains (*.larksuite.com, *.larkoffice.com).
	StrictChinaTenant bool
	// Profile controls the maximum concurrency cap (1 lean, 2 standard/plus). Defaults to limits.Lean.
	Profile limits.Name
	// Concurrency optionally lowers concurrency below the profile cap; values above the profile cap
	// are clamped to the profile cap (AGENTS.md §3: config may lower a cap, never raise it).
	Concurrency int
	// Timeout caps each child invocation (default 60 s, C25 `larkcli.timeout_s`).
	Timeout time.Duration
	// MaxRetries caps 429 and idempotent-5xx retries (default 3, C25). Negative disables retries.
	MaxRetries int

	Runner      CommandRunner
	UserTokens  UserTokenProvider
	BotTokens   BotTokenProvider
	RateLimiter *feishu.RateLimiter
	Filter      *feishu.OutputFilter
	Metrics     Metrics
	Logger      *slog.Logger
	Now         func() time.Time
	Sleep       func(ctx context.Context, d time.Duration) error
}

// Invocation describes a single allowlisted `lark-cli` call.
type Invocation struct {
	// Args starts with the allowlisted subcommand tokens followed by allowlisted flags (excluding
	// `--as`, `--brand`, `--format`, `--idempotency-key` which Client appends itself).
	Args []string
	// Mode selects `--as user` (member token) or `--as bot` (bot tenant token).
	Mode IdentityMode
	// MemberID is REQUIRED when Mode == IdentityUser and MUST be empty (or ignored) for IdentityBot.
	MemberID string
	// IdempotencyKey is propagated via `--idempotency-key` and `LARK_CLI_IDEMPOTENCY_KEY` on writes.
	IdempotencyKey string
	// Stdin optionally carries JSON payload bytes (scrubbed via OutputFilter before invocation).
	Stdin []byte
}

// CLIResponse is the structured JSON stdout envelope returned by `lark-cli --format json`.
type CLIResponse struct {
	Code         int             `json:"code"`
	Msg          string          `json:"msg,omitempty"`
	HTTPStatus   int             `json:"http_status,omitempty"`
	RetryAfterMs int64           `json:"retry_after_ms,omitempty"`
	Data         json.RawMessage `json:"data,omitempty"`
}

// Client wraps the `lark-cli` binary with strict allowlisting, identity routing, concurrency caps,
// rate limiting, retries, structured JSON parsing, and output-filter secret scrubbing.
type Client struct {
	binary      string
	apiBase     string
	profileCap  int
	concurrency int
	timeout     time.Duration
	maxRetries  int

	runner     CommandRunner
	userTokens UserTokenProvider
	botTokens  BotTokenProvider
	limiter    *feishu.RateLimiter
	filter     *feishu.OutputFilter
	metrics    Metrics
	logger     *slog.Logger
	now        func() time.Time
	sleep      func(ctx context.Context, d time.Duration) error

	sem chan struct{}
}

// New constructs a validated larkcli.Client.
func New(cfg Config) (*Client, error) {
	if dom := strings.TrimSpace(strings.ToLower(cfg.Domain)); dom != "" && dom != "feishu" {
		return nil, newError(connect.CodeFailedPrecondition, ReasonDomainUnsupported, ErrDomainUnsupported,
			"", fmt.Sprintf("feishu domain %q is not supported; use \"feishu\"", cfg.Domain), nil)
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = config.DefaultFeishuAPIBase
	}
	if cfg.StrictChinaTenant {
		if err := feishu.ValidateChinaTenant(base); err != nil {
			return nil, newError(connect.CodeFailedPrecondition, ReasonDomainUnsupported, ErrDomainUnsupported,
				"", err.Error(), err)
		}
	}

	bin := strings.TrimSpace(cfg.Binary)
	if bin == "" {
		bin = DefaultBinary
	}
	prof := cfg.Profile
	if prof == "" {
		prof = limits.Lean
	}
	profCap := ConcurrencyForProfile(prof)
	conc := profCap
	if cfg.Concurrency > 0 && cfg.Concurrency < profCap {
		conc = cfg.Concurrency
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxRetries := cfg.MaxRetries
	if maxRetries == 0 {
		maxRetries = DefaultMaxRetries
	} else if maxRetries < 0 {
		maxRetries = 0
	}

	runner := cfg.Runner
	if runner == nil {
		runner = &ExecRunner{}
	}
	flt := cfg.Filter
	if flt == nil {
		flt = feishu.NewOutputFilter(nil)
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
		lim = feishu.NewRateLimiter(feishu.RateLimiterOptions{Now: nowFn, Sleep: sleepFn})
	}
	met := cfg.Metrics
	if met == nil {
		met = nopMetrics{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &Client{
		binary:      bin,
		apiBase:     base,
		profileCap:  profCap,
		concurrency: conc,
		timeout:     timeout,
		maxRetries:  maxRetries,
		runner:      runner,
		userTokens:  cfg.UserTokens,
		botTokens:   cfg.BotTokens,
		limiter:     lim,
		filter:      flt,
		metrics:     met,
		logger:      logger,
		now:         nowFn,
		sleep:       sleepFn,
		sem:         make(chan struct{}, conc),
	}, nil
}

// Concurrency returns the effective concurrency cap (bounded by the hub profile).
func (c *Client) Concurrency() int { return c.concurrency }

// ProfileCap returns the profile's maximum concurrency cap (1 lean, 2 standard/plus).
func (c *Client) ProfileCap() int { return c.profileCap }

// Invoke validates, scrubs, authorizes, rate-limits, and executes an allowlisted `lark-cli` call.
func (c *Client) Invoke(ctx context.Context, inv Invocation) (CLIResponse, error) {
	cmd, tail, err := MatchSubcommand(inv.Args)
	if err != nil {
		return CLIResponse{}, err
	}
	if !inv.Mode.Valid() || !cmd.SupportsMode(inv.Mode) {
		return CLIResponse{}, newError(connect.CodePermissionDenied, "", ErrIdentityMismatch, cmd.Name,
			fmt.Sprintf("identity mode %q is not permitted for %s", inv.Mode, cmd.Name), nil)
	}
	if err := ValidateArgs(cmd, tail); err != nil {
		return CLIResponse{}, err
	}
	idemKey := strings.TrimSpace(inv.IdempotencyKey)
	if idemKey != "" {
		if err := checkSafeIdentifier("idempotency_key", idemKey); err != nil {
			return CLIResponse{}, err
		}
	}

	// Scrub outbound JSON flags and stdin through feishu.OutputFilter before leaving the hub.
	scrubbedTail, err := c.scrubTailFlags(cmd, tail)
	if err != nil {
		return CLIResponse{}, err
	}
	var scrubbedStdin []byte
	if len(inv.Stdin) > 0 {
		scrubbedStdin, _, err = c.filter.FilterJSON(inv.Stdin)
		if err != nil {
			return CLIResponse{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, cmd.Name,
				"failed to scrub outbound JSON stdin", err)
		}
	}

	// Resolve scoped credential for `--as user` vs `--as bot` (strict separation; zeroed on return).
	tokenEnvKey, tokenSec, err := c.acquireToken(ctx, cmd.Name, inv.Mode, inv.MemberID)
	if err != nil {
		return CLIResponse{}, err
	}
	defer tokenSec.Zero()
	rawToken := tokenSec.Value()

	// Construct final argv strictly controlled by the wrapper (never includes token material).
	argv := make([]string, 0, len(cmd.Subcommand)+len(scrubbedTail)+8)
	argv = append(argv, cmd.Subcommand...)
	argv = append(argv, scrubbedTail...)
	argv = append(argv, "--as", string(inv.Mode), "--brand", "feishu", "--format", "json")
	if idemKey != "" {
		argv = append(argv, "--idempotency-key", idemKey)
	}

	// Build minimal isolated child environment with only the scoped token for this invocation.
	env := c.buildChildEnv(tokenEnvKey, rawToken, idemKey)

	spec := CommandSpec{
		Binary: c.binary,
		Args:   argv,
		Env:    env,
		Stdin:  scrubbedStdin,
	}

	// Acquire hub concurrency semaphore (`larkcli.concurrency` = 1 / 2 / 2).
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return CLIResponse{}, ctx.Err()
	}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := c.limiter.Wait(ctx, cmd.Family); err != nil {
			return CLIResponse{}, err
		}

		start := c.now()
		callCtx, cancel := context.WithTimeout(ctx, c.timeout)
		out, runErr := c.runner.Run(callCtx, spec)
		callCtxErr := callCtx.Err()
		cancel()
		elapsed := c.now().Sub(start)
		if elapsed < 0 {
			elapsed = 0
		}

		// Timeout / cancellation handling (C25: hung lark-cli -> kill, Uncertain).
		if errors.Is(callCtxErr, context.DeadlineExceeded) && ctx.Err() == nil {
			c.metrics.ObserveCommand(cmd.Name, inv.Mode, "timeout", elapsed)
			c.logger.Warn("lark-cli timed out", "cmd", cmd.Name, "mode", string(inv.Mode), "timeout", c.timeout.String())
			e := newError(connect.CodeDeadlineExceeded, "", ErrTimeout, cmd.Name,
				fmt.Sprintf("lark-cli %s timed out after %s", cmd.Name, c.timeout), context.DeadlineExceeded)
			e.Uncertain = true
			return CLIResponse{}, e
		}
		if ctx.Err() != nil {
			c.metrics.ObserveCommand(cmd.Name, inv.Mode, "canceled", elapsed)
			return CLIResponse{}, ctx.Err()
		}

		resp, parseErr := parseCLIResponse(out.Stdout)

		// Success path.
		if runErr == nil && out.ExitCode == 0 && parseErr == nil && resp.Code == 0 &&
			(resp.HTTPStatus == 0 || (resp.HTTPStatus >= 200 && resp.HTTPStatus < 300)) {
			c.metrics.ObserveCommand(cmd.Name, inv.Mode, "ok", elapsed)
			return resp, nil
		}

		// Classify rate-limit errors (HTTP 429 or Feishu rate-limit codes 99991400/99991401).
		if parseErr == nil && isRateLimited(resp) {
			wait := retryAfterDuration(resp.RetryAfterMs)
			c.limiter.Penalize(cmd.Family, wait)
			c.metrics.ObserveCommand(cmd.Name, inv.Mode, "rate_limited", elapsed)
			msg := c.scrubText(firstNonEmpty(resp.Msg, string(out.Stderr), "Feishu rate limit reached"), rawToken)
			rlErr := newError(connect.CodeResourceExhausted, ReasonRateLimit, ErrRateLimited, cmd.Name, msg, nil)
			rlErr.HTTPStatus = 429
			rlErr.FeishuCode = resp.Code
			rlErr.ExitCode = out.ExitCode
			rlErr.RetryAfter = wait
			rlErr.Retryable = true
			lastErr = rlErr

			if attempt < c.maxRetries {
				c.logger.Warn("lark-cli rate limited; backing off",
					"cmd", cmd.Name, "attempt", attempt+1, "wait_ms", wait.Milliseconds())
				if serr := c.sleep(ctx, wait); serr != nil {
					return CLIResponse{}, serr
				}
				continue
			}
			return CLIResponse{}, rlErr
		}

		// Classify 5xx server failures: C25 allows retry ONLY when an idempotency key is set.
		if parseErr == nil && resp.HTTPStatus >= 500 && resp.HTTPStatus <= 599 {
			c.metrics.ObserveCommand(cmd.Name, inv.Mode, "server_error", elapsed)
			msg := c.scrubText(firstNonEmpty(resp.Msg, string(out.Stderr), fmt.Sprintf("Feishu HTTP %d", resp.HTTPStatus)), rawToken)
			srvErr := newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrUnreachable, cmd.Name, msg, nil)
			srvErr.HTTPStatus = resp.HTTPStatus
			srvErr.FeishuCode = resp.Code
			srvErr.ExitCode = out.ExitCode
			srvErr.Uncertain = cmd.Mutating
			lastErr = srvErr

			if idemKey != "" && attempt < c.maxRetries {
				wait := time.Duration(200<<attempt) * time.Millisecond
				if serr := c.sleep(ctx, wait); serr != nil {
					return CLIResponse{}, serr
				}
				continue
			}
			return CLIResponse{}, srvErr
		}

		// Auth token expiry / invalidation errors from Feishu (C25 Failure Modes).
		if parseErr == nil && (resp.Code == feishuCodeTokenInvalid || resp.Code == feishuCodeTenantExpire || resp.HTTPStatus == 401) {
			c.metrics.ObserveCommand(cmd.Name, inv.Mode, "unauthorized", elapsed)
			msg := c.scrubText(firstNonEmpty(resp.Msg, string(out.Stderr), "Feishu token rejected"), rawToken)
			sentinel := ErrBotTokenUnavailable
			if inv.Mode == IdentityUser {
				sentinel = ErrUserTokenUnavailable
			}
			authErr := newError(connect.CodeUnauthenticated, "", sentinel, cmd.Name, msg, nil)
			authErr.HTTPStatus = resp.HTTPStatus
			authErr.FeishuCode = resp.Code
			authErr.ExitCode = out.ExitCode
			return CLIResponse{}, authErr
		}

		// Structured Feishu API failure or CLI non-zero exit.
		if parseErr == nil && (resp.Code != 0 || resp.HTTPStatus >= 400 || runErr != nil || out.ExitCode != 0) {
			c.metrics.ObserveCommand(cmd.Name, inv.Mode, "error", elapsed)
			msg := c.scrubText(firstNonEmpty(resp.Msg, string(out.Stderr), errString(runErr), "lark-cli failed"), rawToken)
			cliErr := newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrCLIError, cmd.Name, msg, nil)
			if resp.HTTPStatus >= 400 && resp.HTTPStatus < 500 {
				cliErr.Code = connect.CodeInvalidArgument
				cliErr.Reason = ""
			}
			cliErr.HTTPStatus = resp.HTTPStatus
			cliErr.FeishuCode = resp.Code
			cliErr.ExitCode = out.ExitCode
			return CLIResponse{}, cliErr
		}

		// Unparseable stdout (non-JSON output from lark-cli or binary spawn error).
		c.metrics.ObserveCommand(cmd.Name, inv.Mode, "invalid_output", elapsed)
		detail := c.scrubText(firstNonEmpty(string(out.Stderr), string(out.Stdout), errString(runErr)), rawToken)
		if len(detail) > 256 {
			detail = detail[:256] + "..."
		}
		sentinel := ErrInvalidOutput
		if runErr != nil && len(out.Stdout) == 0 {
			sentinel = ErrCLIError
		}
		e := newError(connect.CodeUnavailable, ReasonFeishuUnreachable, sentinel, cmd.Name,
			fmt.Sprintf("unexpected lark-cli output: %s", detail), nil)
		e.ExitCode = out.ExitCode
		return CLIResponse{}, e
	}

	return CLIResponse{}, lastErr
}

func (c *Client) acquireToken(ctx context.Context, cmdName string, mode IdentityMode, memberID string) (string, secrets.Secret, error) {
	switch mode {
	case IdentityUser:
		mid := strings.TrimSpace(memberID)
		if mid == "" || mid == "system" {
			return "", secrets.Secret{}, newError(connect.CodePermissionDenied, "", ErrIdentityMismatch, cmdName,
				"--as user requires a non-system member ID", nil)
		}
		if c.userTokens == nil {
			return "", secrets.Secret{}, newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrUserTokenUnavailable, cmdName,
				"user token broker not configured", nil)
		}
		handout, err := c.userTokens.GetFeishuUserToken(ctx, mid)
		if err != nil {
			return "", secrets.Secret{}, newError(connect.CodeUnauthenticated, "", ErrUserTokenUnavailable, cmdName,
				c.filter.FilterText(err.Error()), err)
		}
		if handout.Token.IsEmpty() {
			handout.Zero()
			return "", secrets.Secret{}, newError(connect.CodeUnauthenticated, "", ErrUserTokenUnavailable, cmdName,
				"empty Feishu user access token", nil)
		}
		// Copy into a dedicated Secret and zero the handout container immediately.
		tokCopy := secrets.NewSecret(handout.Token.Value())
		handout.Zero()
		return EnvUserAccessToken, tokCopy, nil

	case IdentityBot:
		if c.botTokens == nil {
			return "", secrets.Secret{}, newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrBotTokenUnavailable, cmdName,
				"bot tenant token provider not configured", nil)
		}
		tok, err := c.botTokens.GetFeishuBotToken(ctx)
		if err != nil {
			return "", secrets.Secret{}, newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrBotTokenUnavailable, cmdName,
				c.filter.FilterText(err.Error()), err)
		}
		if tok.IsEmpty() {
			return "", secrets.Secret{}, newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrBotTokenUnavailable, cmdName,
				"empty Feishu bot tenant token", nil)
		}
		return EnvBotAccessToken, tok, nil

	default:
		return "", secrets.Secret{}, newError(connect.CodeInvalidArgument, "", ErrIdentityMismatch, cmdName,
			fmt.Sprintf("unsupported identity mode %q", mode), nil)
	}
}

func (c *Client) buildChildEnv(tokenEnvKey, rawToken, idemKey string) []string {
	env := make([]string, 0, 6)
	if path := os.Getenv("PATH"); path != "" {
		env = append(env, "PATH="+path)
	}
	env = append(env,
		EnvBrand+"=feishu",
		EnvAPIBase+"="+c.apiBase,
		tokenEnvKey+"="+rawToken,
	)
	if idemKey != "" {
		env = append(env, EnvIdempotencyKey+"="+idemKey)
	}
	return env
}

func (c *Client) scrubTailFlags(cmd AllowedCommand, tail []string) ([]string, error) {
	if len(tail) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(tail))
	for i := 0; i < len(tail); i++ {
		tok := tail[i]
		if eq := strings.IndexByte(tok, '='); eq >= 0 {
			flagName := tok[:eq]
			val := tok[eq+1:]
			if cmd.JSONFlags[flagName] {
				clean, _, err := c.filter.FilterJSON([]byte(val))
				if err != nil {
					return nil, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, cmd.Name,
						fmt.Sprintf("scrub %s failed", flagName), err)
				}
				val = string(clean)
			}
			out = append(out, flagName+"="+val)
			continue
		}
		out = append(out, tok)
		if i+1 < len(tail) {
			i++
			val := tail[i]
			if cmd.JSONFlags[tok] {
				clean, _, err := c.filter.FilterJSON([]byte(val))
				if err != nil {
					return nil, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, cmd.Name,
						fmt.Sprintf("scrub %s failed", tok), err)
				}
				val = string(clean)
			}
			out = append(out, val)
		}
	}
	return out, nil
}

// scrubText removes any literal occurrence of the active invocation's secret token first and then
// applies feishu.OutputFilter to mask keys, tokens, internal hostnames, and internal IPs.
func (c *Client) scrubText(s, rawToken string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if rawToken != "" && len(rawToken) >= 4 {
		s = strings.ReplaceAll(s, rawToken, feishu.RedactedMarker)
	}
	return c.filter.FilterText(s)
}

func parseCLIResponse(stdout []byte) (CLIResponse, error) {
	trimmed := strings.TrimSpace(string(stdout))
	if trimmed == "" {
		return CLIResponse{}, errors.New("empty stdout")
	}
	var resp CLIResponse
	if err := json.Unmarshal([]byte(trimmed), &resp); err != nil {
		return CLIResponse{}, err
	}
	return resp, nil
}

func isRateLimited(resp CLIResponse) bool {
	return resp.HTTPStatus == 429 ||
		resp.Code == feishuCodeRateLimited ||
		resp.Code == feishuCodeRateLimitedBurst
}

func retryAfterDuration(ms int64) time.Duration {
	if ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return DefaultRateLimitRetryAfter
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ---------- High-level typed Feishu Base / Task / Doc / Approval sync methods ----------

// BaseRecord represents one record in a Feishu Base (Bitable) table.
type BaseRecord struct {
	RecordID  string         `json:"record_id"`
	Fields    map[string]any `json:"fields"`
	Revision  int64          `json:"revision,omitempty"`
	UpdatedAt int64          `json:"updated_at,omitempty"`
}

// BaseListInput configures ListBaseRecords.
type BaseListInput struct {
	AppToken  string
	TableID   string
	ViewID    string
	Filter    string
	PageToken string
	PageSize  int
	Mode      IdentityMode
	MemberID  string
}

// BaseListResult holds one page of Feishu Base records.
type BaseListResult struct {
	Records       []BaseRecord `json:"items"`
	HasMore       bool         `json:"has_more"`
	NextPageToken string       `json:"page_token,omitempty"`
}

// BaseGetInput configures GetBaseRecord.
type BaseGetInput struct {
	AppToken string
	TableID  string
	RecordID string
	Mode     IdentityMode
	MemberID string
}

// BaseWriteInput configures CreateBaseRecord and UpdateBaseRecord.
type BaseWriteInput struct {
	AppToken       string
	TableID        string
	RecordID       string // required for UpdateBaseRecord and DeleteBaseRecord
	Fields         map[string]any
	Mode           IdentityMode
	MemberID       string
	IdempotencyKey string
}

// ListBaseRecords invokes `lark-cli base record list`.
func (c *Client) ListBaseRecords(ctx context.Context, in BaseListInput) (BaseListResult, error) {
	if strings.TrimSpace(in.AppToken) == "" || strings.TrimSpace(in.TableID) == "" {
		return BaseListResult{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdBaseRecordList,
			"app_token and table_id are required", nil)
	}
	mode := in.Mode
	if mode == "" {
		mode = IdentityBot
	}
	args := []string{"base", "record", "list", "--app-token", in.AppToken, "--table-id", in.TableID}
	if in.ViewID != "" {
		args = append(args, "--view-id", in.ViewID)
	}
	if in.Filter != "" {
		args = append(args, "--filter", in.Filter)
	}
	if in.PageToken != "" {
		args = append(args, "--page-token", in.PageToken)
	}
	if in.PageSize > 0 {
		args = append(args, "--page-size", strconv.Itoa(in.PageSize))
	}
	resp, err := c.Invoke(ctx, Invocation{
		Args:     args,
		Mode:     mode,
		MemberID: in.MemberID,
	})
	if err != nil {
		return BaseListResult{}, err
	}
	var out BaseListResult
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &out); err != nil {
			return BaseListResult{}, newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrInvalidOutput,
				CmdBaseRecordList, "decode base record list data", err)
		}
	}
	return out, nil
}

// GetBaseRecord invokes `lark-cli base record get`.
func (c *Client) GetBaseRecord(ctx context.Context, in BaseGetInput) (BaseRecord, error) {
	if strings.TrimSpace(in.AppToken) == "" || strings.TrimSpace(in.TableID) == "" || strings.TrimSpace(in.RecordID) == "" {
		return BaseRecord{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdBaseRecordGet,
			"app_token, table_id, and record_id are required", nil)
	}
	mode := in.Mode
	if mode == "" {
		mode = IdentityBot
	}
	resp, err := c.Invoke(ctx, Invocation{
		Args:     []string{"base", "record", "get", "--app-token", in.AppToken, "--table-id", in.TableID, "--record-id", in.RecordID},
		Mode:     mode,
		MemberID: in.MemberID,
	})
	if err != nil {
		return BaseRecord{}, err
	}
	return decodeBaseRecordData(CmdBaseRecordGet, resp.Data)
}

// CreateBaseRecord invokes `lark-cli base record create` with output-filtered fields and idempotency key.
func (c *Client) CreateBaseRecord(ctx context.Context, in BaseWriteInput) (BaseRecord, error) {
	if strings.TrimSpace(in.AppToken) == "" || strings.TrimSpace(in.TableID) == "" {
		return BaseRecord{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdBaseRecordCreate,
			"app_token and table_id are required", nil)
	}
	rawFields, err := json.Marshal(nonNilMap(in.Fields))
	if err != nil {
		return BaseRecord{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdBaseRecordCreate,
			"marshal base record fields", err)
	}
	resp, err := c.Invoke(ctx, Invocation{
		Args: []string{
			"base", "record", "create",
			"--app-token", in.AppToken,
			"--table-id", in.TableID,
			"--fields", string(rawFields),
		},
		Mode:           in.Mode,
		MemberID:       in.MemberID,
		IdempotencyKey: in.IdempotencyKey,
	})
	if err != nil {
		return BaseRecord{}, err
	}
	return decodeBaseRecordData(CmdBaseRecordCreate, resp.Data)
}

// UpdateBaseRecord invokes `lark-cli base record update` with output-filtered fields and idempotency key.
func (c *Client) UpdateBaseRecord(ctx context.Context, in BaseWriteInput) (BaseRecord, error) {
	if strings.TrimSpace(in.AppToken) == "" || strings.TrimSpace(in.TableID) == "" || strings.TrimSpace(in.RecordID) == "" {
		return BaseRecord{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdBaseRecordUpdate,
			"app_token, table_id, and record_id are required", nil)
	}
	rawFields, err := json.Marshal(nonNilMap(in.Fields))
	if err != nil {
		return BaseRecord{}, newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdBaseRecordUpdate,
			"marshal base record fields", err)
	}
	resp, err := c.Invoke(ctx, Invocation{
		Args: []string{
			"base", "record", "update",
			"--app-token", in.AppToken,
			"--table-id", in.TableID,
			"--record-id", in.RecordID,
			"--fields", string(rawFields),
		},
		Mode:           in.Mode,
		MemberID:       in.MemberID,
		IdempotencyKey: in.IdempotencyKey,
	})
	if err != nil {
		return BaseRecord{}, err
	}
	return decodeBaseRecordData(CmdBaseRecordUpdate, resp.Data)
}

// DeleteBaseRecord invokes `lark-cli base record delete`.
func (c *Client) DeleteBaseRecord(ctx context.Context, in BaseWriteInput) error {
	if strings.TrimSpace(in.AppToken) == "" || strings.TrimSpace(in.TableID) == "" || strings.TrimSpace(in.RecordID) == "" {
		return newError(connect.CodeInvalidArgument, "", ErrInvalidArgument, CmdBaseRecordDelete,
			"app_token, table_id, and record_id are required", nil)
	}
	_, err := c.Invoke(ctx, Invocation{
		Args: []string{
			"base", "record", "delete",
			"--app-token", in.AppToken,
			"--table-id", in.TableID,
			"--record-id", in.RecordID,
		},
		Mode:           in.Mode,
		MemberID:       in.MemberID,
		IdempotencyKey: in.IdempotencyKey,
	})
	return err
}

func decodeBaseRecordData(cmdName string, data json.RawMessage) (BaseRecord, error) {
	if len(data) == 0 {
		return BaseRecord{}, newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrInvalidOutput,
			cmdName, "empty record data in lark-cli response", nil)
	}
	var env struct {
		Record *BaseRecord `json:"record"`
		BaseRecord
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return BaseRecord{}, newError(connect.CodeUnavailable, ReasonFeishuUnreachable, ErrInvalidOutput,
			cmdName, "decode base record data", err)
	}
	if env.Record != nil {
		if env.Record.Fields == nil {
			env.Record.Fields = map[string]any{}
		}
		return *env.Record, nil
	}
	if env.Fields == nil {
		env.Fields = map[string]any{}
	}
	return env.BaseRecord, nil
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
