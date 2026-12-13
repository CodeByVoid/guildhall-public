package providers

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// AuditSink records provider, organization, binding, and budget audit events.
// Details must never contain secret values (Dev Plan §16.11).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent is one audit row produced by providers.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditLogSink adapts *audit.Log to AuditSink so production and tests write directly into the
// hash-chained SQLite audit log and daily segment files.
func AuditLogSink(log *audit.Log) AuditSink {
	if log == nil {
		return nopAuditSink{}
	}
	return auditLogAdapter{log: log}
}

type auditLogAdapter struct {
	log *audit.Log
}

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// AlertSink raises operational alerts (e.g. provider_login_expired, budget_threshold).
// Only internal/alerts writes rows to the alert table (WP-182).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
}

// Alert is an alert request routed to the on-duty person.
type Alert struct {
	Kind      string // "provider_login_expired", "budget_threshold"
	Severity  string // "info" | "warning" | "critical"
	Subject   string
	DedupeKey string
	Detail    map[string]any
}

// Publisher broadcasts provider state and device-code login events to P19 (implemented by stream, WP-016).
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// AdminAuthorizer checks whether a session is permitted to invoke AdminService provider mutations/reads.
type AdminAuthorizer interface {
	RequireAdmin(ctx context.Context, sess identity.Session) error
}

// LoginRunner executes a vendor subscription login flow inside the per-org config directory and
// streams device code / verification URI events back to the caller (Master Plan 10.4, C8).
type LoginRunner interface {
	StartLogin(ctx context.Context, req LoginRequest) (LoginSession, error)
}

// AccountTestInput is passed to AccountTester.TestAccount. Secrets carries decrypted credentials
// strictly inside the redacted *secrets.Secrets type (Dev Plan §16.5).
type AccountTestInput struct {
	Account   ProviderAccount
	ConfigDir string
	HomeDir   string
	Env       map[string]string
	Secrets   *secrets.Secrets
}

// AccountTestOutput reports the outcome of testing one provider account.
type AccountTestOutput struct {
	Passed       bool
	LoginExpired bool
	// ExpiresAt optionally reports a known token/session expiry (ms UTC) for advance warnings (§16.5).
	ExpiresAt *int64
	Checks    []TestCheck
	Summary   string
}

// AccountTester probes a provider account (via HTTP or executor CLI) to verify connectivity and auth.
type AccountTester interface {
	TestAccount(ctx context.Context, in AccountTestInput) (AccountTestOutput, error)
}

// BudgetApprovalHook is invoked when SaveBudget raises an existing cap or clears a cap back to
// Unlimited (red-line category 1 per Master Plan C8). Return nil to allow or an error to block.
type BudgetApprovalHook interface {
	RequireBudgetRaiseApproval(ctx context.Context, actorID string, scope BudgetScope, oldCap, newCap *int64) error
}

// MetricsRecorder observes provider usage, budget ratios, and window exhaustions (Master Plan C8).
type MetricsRecorder interface {
	IncUsageTokens(orgID, accountID, model, dir string, n int64)
	AddUsageCostMicro(orgID string, micro int64)
	// SetBudgetRatio is called ONLY for scopes with an explicit non-null cap (R50 / C8).
	SetBudgetRatio(scope string, ratio float64)
	SetAccountWindowExhausted(accountID string, exhausted bool)
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopAlertSink struct{}

func (nopAlertSink) Raise(context.Context, Alert) error { return nil }

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, string, string, any) error { return nil }

type nopMetrics struct{}

func (nopMetrics) IncUsageTokens(string, string, string, string, int64) {}
func (nopMetrics) AddUsageCostMicro(string, int64)                      {}
func (nopMetrics) SetBudgetRatio(string, float64)                       {}
func (nopMetrics) SetAccountWindowExhausted(string, bool)               {}

// ExecLoginRunner is the default CLI-backed LoginRunner for subscription accounts on the hub.
// It runs the vendor CLI inside the account's dedicated 0700 config directory and HOME, parses
// verification URL and device code lines, and streams status events without logging credentials.
type ExecLoginRunner struct {
	// CommandFor maps vendor/executor to binary and args (defaults: claude setup-token,
	// codex login --device-auth, hermes auth login).
	CommandFor func(req LoginRequest) (bin string, args []string, err error)
	// LoginTTL controls how long the device-code flow remains valid before timing out.
	LoginTTL time.Duration
	Now      func() time.Time
}

var (
	deviceURLPattern  = regexp.MustCompile(`https://[^\s"'<>]+`)
	deviceCodePattern = regexp.MustCompile(`\b[A-Z0-9]{4,5}-[A-Z0-9]{4,5}\b`)
)

// StartLogin spawns the vendor CLI in req.ConfigDir with dedicated HOME and extracts the
// verification URI and user code.
func (r *ExecLoginRunner) StartLogin(ctx context.Context, req LoginRequest) (LoginSession, error) {
	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ttl := r.LoginTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	cmdFor := r.CommandFor
	if cmdFor == nil {
		cmdFor = defaultLoginCommand
	}
	bin, args, err := cmdFor(req)
	if err != nil {
		return LoginSession{}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, ttl)
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Dir = req.ConfigDir
	cmd.Env = mapToEnvSlice(req.Env)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return LoginSession{}, fmt.Errorf("providers: login stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return LoginSession{}, fmt.Errorf("providers: login stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return LoginSession{}, fmt.Errorf("providers: start vendor login CLI %q: %w", bin, err)
	}

	expiresAt := nowFn().UTC().Add(ttl).UnixMilli()
	events := make(chan LoginEvent, 8)
	first := make(chan LoginEvent, 1)

	go func() {
		defer cancel()
		defer close(events)

		lines := make(chan string, 16)
		scan := func(rd io.Reader) {
			sc := bufio.NewScanner(rd)
			for sc.Scan() {
				lines <- sc.Text()
			}
		}
		doneRead := make(chan struct{}, 2)
		go func() { scan(stdout); doneRead <- struct{}{} }()
		go func() { scan(stderr); doneRead <- struct{}{} }()
		go func() {
			<-doneRead
			<-doneRead
			close(lines)
		}()

		var foundURL, foundCode string
		sentFirst := false
		for line := range lines {
			if foundURL == "" {
				if u := deviceURLPattern.FindString(line); u != "" {
					foundURL = u
				}
			}
			if foundCode == "" {
				if c := deviceCodePattern.FindString(line); c != "" {
					foundCode = c
				}
			}
			if !sentFirst && (foundURL != "" || foundCode != "") {
				ev := LoginEvent{
					AccountID: req.AccountID,
					LoginURL:  foundURL,
					UserCode:  foundCode,
					ExpiresAt: expiresAt,
					State:     "pending",
					Message:   "device login started",
				}
				sentFirst = true
				select {
				case first <- ev:
				default:
				}
				events <- ev
			}
		}

		waitErr := cmd.Wait()
		if !sentFirst {
			select {
			case first <- LoginEvent{
				AccountID: req.AccountID,
				LoginURL:  foundURL,
				UserCode:  foundCode,
				ExpiresAt: expiresAt,
				State:     "pending",
			}:
			default:
			}
		}
		if waitErr != nil {
			state := "failed"
			if runCtx.Err() == context.DeadlineExceeded {
				state = "expired"
			}
			events <- LoginEvent{
				AccountID: req.AccountID,
				LoginURL:  foundURL,
				UserCode:  foundCode,
				ExpiresAt: expiresAt,
				State:     state,
				Err:       "vendor login process did not complete",
			}
			return
		}
		events <- LoginEvent{
			AccountID: req.AccountID,
			LoginURL:  foundURL,
			UserCode:  foundCode,
			ExpiresAt: expiresAt,
			State:     "completed",
			Message:   "vendor login completed",
		}
	}()

	select {
	case ev := <-first:
		return LoginSession{
			LoginURL:  ev.LoginURL,
			UserCode:  ev.UserCode,
			ExpiresAt: ev.ExpiresAt,
			Events:    events,
		}, nil
	case <-time.After(10 * time.Second):
		return LoginSession{
			ExpiresAt: expiresAt,
			Events:    events,
		}, nil
	case <-ctx.Done():
		cancel()
		return LoginSession{}, ctx.Err()
	}
}

func defaultLoginCommand(req LoginRequest) (string, []string, error) {
	switch strings.ToLower(strings.TrimSpace(req.Vendor)) {
	case "anthropic", "claude", "claude_code":
		return "claude", []string{"setup-token"}, nil
	case "openai", "codex", "chatgpt":
		return "codex", []string{"login", "--device-auth"}, nil
	default:
		return "hermes", []string{"auth", "login", "--provider", req.Vendor}, nil
	}
}

// HTTPAccountTester is a minimal default AccountTester that probes vendor API endpoints for
// api_key accounts or verifies config directory readiness for subscription accounts.
type HTTPAccountTester struct {
	Client *http.Client
	// EndpointFor overrides the probe URL and headers per vendor (useful for custom gateways/tests).
	EndpointFor func(vendor string) (url string, authHeader string, authPrefix string, extraHeaders map[string]string, ok bool)
	Now         func() time.Time
}

// TestAccount checks credential presence and makes one minimal read-only probe call for api_key accounts.
func (t *HTTPAccountTester) TestAccount(ctx context.Context, in AccountTestInput) (AccountTestOutput, error) {
	nowFn := t.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn()
	if in.Account.Mode == ModeSubscription {
		check := TestCheck{
			Key:        "config_dir",
			State:      CheckStatePass,
			DurationMs: nowFn().Sub(start).Milliseconds(),
		}
		if in.ConfigDir == "" {
			check.State = CheckStateFail
			check.ErrorText = "subscription config directory not initialized"
			return AccountTestOutput{
				Passed:  false,
				Checks:  []TestCheck{check},
				Summary: "subscription config directory missing",
			}, nil
		}
		return AccountTestOutput{
			Passed:  true,
			Checks:  []TestCheck{check},
			Summary: "subscription configuration ready",
		}, nil
	}

	if in.Secrets == nil || in.Secrets.Len() == 0 {
		return AccountTestOutput{
			Passed: false,
			Checks: []TestCheck{{
				Key:       "credentials",
				State:     CheckStateFail,
				ErrorText: "no credential stored for account",
			}},
			Summary: "missing credentials",
		}, nil
	}

	endpointFn := t.EndpointFor
	if endpointFn == nil {
		endpointFn = defaultVendorEndpoint
	}
	probeURL, authHeader, authPrefix, extraHeaders, ok := endpointFn(in.Account.Vendor)
	if !ok {
		return AccountTestOutput{
			Passed: true,
			Checks: []TestCheck{{
				Key:        "credentials",
				State:      CheckStatePass,
				DurationMs: nowFn().Sub(start).Milliseconds(),
			}},
			Summary: "credentials decrypted and validated locally",
		}, nil
	}

	var apiKey secrets.Secret
	for _, k := range in.Secrets.Keys() {
		if v, exists := in.Secrets.Get(k); exists && !v.IsEmpty() {
			apiKey = v
			break
		}
	}
	defer apiKey.Zero()

	hc := t.Client
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return AccountTestOutput{
			Passed: false,
			Checks: []TestCheck{{
				Key:        "auth",
				State:      CheckStateFail,
				ErrorText:  "failed to construct probe request",
				DurationMs: nowFn().Sub(start).Milliseconds(),
			}},
			Summary: "probe request invalid",
		}, nil
	}
	if authHeader != "" {
		req.Header.Set(authHeader, authPrefix+apiKey.Value())
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	dur := nowFn().Sub(start).Milliseconds()
	if err != nil {
		return AccountTestOutput{
			Passed: false,
			Checks: []TestCheck{{
				Key:        "connect",
				State:      CheckStateFail,
				ErrorText:  in.Secrets.Scrub(err.Error()),
				DurationMs: dur,
			}},
			Summary: "provider unreachable",
		}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return AccountTestOutput{
			Passed:       false,
			LoginExpired: true,
			Checks: []TestCheck{{
				Key:        "auth",
				State:      CheckStateFail,
				ErrorText:  fmt.Sprintf("provider rejected credentials (HTTP %d)", resp.StatusCode),
				DurationMs: dur,
			}},
			Summary: fmt.Sprintf("authentication failed (HTTP %d)", resp.StatusCode),
		}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return AccountTestOutput{
			Passed: false,
			Checks: []TestCheck{{
				Key:        "auth",
				State:      CheckStateFail,
				ErrorText:  fmt.Sprintf("provider returned HTTP %d", resp.StatusCode),
				DurationMs: dur,
			}},
			Summary: fmt.Sprintf("provider check failed (HTTP %d)", resp.StatusCode),
		}, nil
	}
	return AccountTestOutput{
		Passed: true,
		Checks: []TestCheck{{
			Key:        "auth",
			State:      CheckStatePass,
			DurationMs: dur,
		}},
		Summary: "provider account verified",
	}, nil
}

func defaultVendorEndpoint(vendor string) (string, string, string, map[string]string, bool) {
	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "anthropic":
		return "https://api.anthropic.com/v1/models", "x-api-key", "", map[string]string{"anthropic-version": "2023-06-01"}, true
	case "openai":
		return "https://api.openai.com/v1/models", "Authorization", "Bearer ", nil, true
	case "google", "gemini":
		return "https://generativelanguage.googleapis.com/v1beta/models", "x-goog-api-key", "", nil, true
	case "openrouter":
		return "https://openrouter.ai/api/v1/models", "Authorization", "Bearer ", nil, true
	default:
		return "", "", "", nil, false
	}
}
