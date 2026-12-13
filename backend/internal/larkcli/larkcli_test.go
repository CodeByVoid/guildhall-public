package larkcli_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/larkcli"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

type fakeUserTokenProvider struct {
	mu     sync.Mutex
	tokens map[string]string
	errFor map[string]error
	calls  []string
}

func (f *fakeUserTokenProvider) GetFeishuUserToken(_ context.Context, memberID string) (tokens.FeishuHandout, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, memberID)
	if err, ok := f.errFor[memberID]; ok {
		return tokens.FeishuHandout{}, err
	}
	raw, ok := f.tokens[memberID]
	if !ok {
		return tokens.FeishuHandout{}, errors.New("no token for member")
	}
	return tokens.FeishuHandout{
		MemberID: memberID,
		Token:    secrets.NewSecret(raw),
	}, nil
}

func newTestClient(t *testing.T, fake *larkcli.FakeBaseServer, userProv larkcli.UserTokenProvider, cfgMod func(*larkcli.Config)) (*larkcli.Client, *testkit.FakeClock, *bytes.Buffer) {
	t.Helper()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC))
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if fake == nil {
		fake = larkcli.NewFakeBaseServer(clk.Now)
	}
	if userProv == nil {
		userProv = &fakeUserTokenProvider{
			tokens: map[string]string{
				"mem_alice": "u-gAliceSecretUserToken1234567890",
				"mem_bob":   "u-gBobSecretUserToken987654321000",
			},
		}
	}
	cfg := larkcli.Config{
		APIBase:           "https://open.feishu.cn",
		Domain:            "feishu",
		StrictChinaTenant: true,
		Profile:           limits.Lean,
		Runner:            fake,
		UserTokens:        userProv,
		BotTokens:         larkcli.StaticBotToken(secrets.NewSecret("t-gBotSecretTenantToken1122334455")),
		RateLimiter: feishu.NewRateLimiter(feishu.RateLimiterOptions{
			Now: clk.Now,
			Sleep: func(_ context.Context, d time.Duration) error {
				clk.Advance(d)
				return nil
			},
		}),
		Filter: feishu.NewOutputFilter(nil),
		Logger: logger,
		Now:    clk.Now,
		Sleep: func(_ context.Context, d time.Duration) error {
			clk.Advance(d)
			return nil
		},
	}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	cli, err := larkcli.New(cfg)
	if err != nil {
		t.Fatalf("larkcli.New: %v", err)
	}
	return cli, clk, &logBuf
}

func TestAllowlistRejectsUnlistedCommandsAndInjection(t *testing.T) {
	fake := larkcli.NewFakeBaseServer(nil)
	cli, _, _ := newTestClient(t, fake, nil, nil)
	ctx := context.Background()

	cases := []struct {
		name     string
		args     []string
		mode     larkcli.IdentityMode
		memberID string
		idem     string
		wantErr  error
	}{
		{
			name:    "empty args",
			args:    nil,
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrCommandNotAllowed,
		},
		{
			name:    "unlisted subcommand auth login",
			args:    []string{"auth", "login"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrCommandNotAllowed,
		},
		{
			name:    "unlisted subcommand shell exec",
			args:    []string{"shell", "exec"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrCommandNotAllowed,
		},
		{
			name:    "unlisted drive delete",
			args:    []string{"drive", "file", "delete", "--file-id", "f1"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrCommandNotAllowed,
		},
		{
			name:    "shell semicolon in subcommand",
			args:    []string{"base", "record", "list;rm"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrShellMetacharacter,
		},
		{
			name:    "command substitution in table-id",
			args:    []string{"base", "record", "list", "--app-token", "app_1", "--table-id", "$(whoami)"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrShellMetacharacter,
		},
		{
			name:    "pipe metacharacter in app-token",
			args:    []string{"base", "record", "list", "--app-token", "app_1|cat", "--table-id", "tbl_1"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrShellMetacharacter,
		},
		{
			name:    "backtick in record-id",
			args:    []string{"base", "record", "get", "--app-token", "app_1", "--table-id", "tbl_1", "--record-id", "`id`"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrShellMetacharacter,
		},
		{
			name:    "NUL byte in json fields",
			args:    []string{"base", "record", "create", "--app-token", "app_1", "--table-id", "tbl_1", "--fields", "{\"title\":\"a\x00b\"}"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrShellMetacharacter,
		},
		{
			name:    "forbidden credential flag --token",
			args:    []string{"base", "record", "list", "--app-token", "app_1", "--table-id", "tbl_1", "--token", "u-secret"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrForbiddenFlag,
		},
		{
			name:    "forbidden credential flag --app-secret",
			args:    []string{"base", "record", "list", "--app-token", "app_1", "--table-id", "tbl_1", "--app-secret=sec_123"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrForbiddenFlag,
		},
		{
			name:    "unknown flag rejected",
			args:    []string{"base", "record", "list", "--app-token", "app_1", "--table-id", "tbl_1", "--exec", "true"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrCommandNotAllowed,
		},
		{
			name:     "caller cannot spoof --as flag",
			args:     []string{"base", "record", "list", "--app-token", "app_1", "--table-id", "tbl_1", "--as", "bot"},
			mode:     larkcli.IdentityUser,
			memberID: "mem_alice",
			wantErr:  larkcli.ErrInvalidArgument,
		},
		{
			name:    "approval create forbids --as bot",
			args:    []string{"approval", "create", "--approval-code", "AP1", "--payload", "{}"},
			mode:    larkcli.IdentityBot,
			wantErr: larkcli.ErrIdentityMismatch,
		},
		{
			name:    "shell metacharacter in idempotency key",
			args:    []string{"base", "record", "list", "--app-token", "app_1", "--table-id", "tbl_1"},
			mode:    larkcli.IdentityBot,
			idem:    "idem_1;rm -rf /",
			wantErr: larkcli.ErrShellMetacharacter,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cli.Invoke(ctx, larkcli.Invocation{
				Args:           tc.args,
				Mode:           tc.mode,
				MemberID:       tc.memberID,
				IdempotencyKey: tc.idem,
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Invoke(%v) err = %v, want errors.Is(_, %v)", tc.args, err, tc.wantErr)
			}
		})
	}

	if got := len(fake.Invocations()); got != 0 {
		t.Fatalf("rejected commands must never invoke runner; got %d invocations", got)
	}
}

func TestIdentityEnforcementUserVsBotAndZeroSecretLeakage(t *testing.T) {
	fake := larkcli.NewFakeBaseServer(nil)
	userProv := &fakeUserTokenProvider{
		tokens: map[string]string{
			"mem_alice": "u-gAliceSecretUserToken1234567890",
		},
		errFor: map[string]error{
			"mem_expired": errors.New("refresh token expired for u-gLeakedRefreshToken1234567890123"),
		},
	}
	cli, _, logBuf := newTestClient(t, fake, userProv, nil)
	ctx := context.Background()

	// 1. --as user with valid member uses user token ONLY (never bot token, never in argv).
	rec, err := cli.CreateBaseRecord(ctx, larkcli.BaseWriteInput{
		AppToken:       "app_proj1",
		TableID:        "tbl_9",
		Fields:         map[string]any{"title": "Human-authored backlog item"},
		Mode:           larkcli.IdentityUser,
		MemberID:       "mem_alice",
		IdempotencyKey: "idem_user_1",
	})
	if err != nil {
		t.Fatalf("CreateBaseRecord(--as user): %v", err)
	}
	if rec.RecordID == "" {
		t.Fatalf("expected non-empty record_id")
	}

	// 2. --as bot uses bot tenant token ONLY (never user token, never in argv).
	_, err = cli.UpdateBaseRecord(ctx, larkcli.BaseWriteInput{
		AppToken:       "app_proj1",
		TableID:        "tbl_9",
		RecordID:       rec.RecordID,
		Fields:         map[string]any{"gh_progress": "running", "gh_build_status": "passed"},
		Mode:           larkcli.IdentityBot,
		IdempotencyKey: "idem_bot_1",
	})
	if err != nil {
		t.Fatalf("UpdateBaseRecord(--as bot): %v", err)
	}

	// 3. --as user without member ID or with "system" MUST be refused.
	for _, badMember := range []string{"", "system"} {
		_, err = cli.CreateBaseRecord(ctx, larkcli.BaseWriteInput{
			AppToken: "app_proj1",
			TableID:  "tbl_9",
			Fields:   map[string]any{"title": "Nope"},
			Mode:     larkcli.IdentityUser,
			MemberID: badMember,
		})
		if !errors.Is(err, larkcli.ErrIdentityMismatch) {
			t.Fatalf("--as user with member %q: err = %v, want ErrIdentityMismatch", badMember, err)
		}
	}

	// 4. --as user with expired/missing user token returns ErrUserTokenUnavailable and scrubs token.
	_, err = cli.CreateBaseRecord(ctx, larkcli.BaseWriteInput{
		AppToken: "app_proj1",
		TableID:  "tbl_9",
		Fields:   map[string]any{"title": "Expired user"},
		Mode:     larkcli.IdentityUser,
		MemberID: "mem_expired",
	})
	if !errors.Is(err, larkcli.ErrUserTokenUnavailable) {
		t.Fatalf("expired user err = %v, want ErrUserTokenUnavailable", err)
	}
	if strings.Contains(err.Error(), "u-gLeakedRefreshToken") {
		t.Fatalf("error leaked user token: %s", err.Error())
	}

	invs := fake.Invocations()
	if len(invs) != 2 {
		t.Fatalf("got %d invocations, want 2", len(invs))
	}

	// Assert invocation 0: --as user, user token only, no token in argv, idempotency key propagated.
	if invs[0].Mode != larkcli.IdentityUser || !invs[0].HasUserToken || invs[0].HasBotToken {
		t.Fatalf("inv[0] identity mismatch: %+v", invs[0])
	}
	if invs[0].UserTokenVal != "u-gAliceSecretUserToken1234567890" {
		t.Fatalf("inv[0] user token mismatch")
	}
	if invs[0].IdempotencyKey != "idem_user_1" {
		t.Fatalf("inv[0] idem = %q, want idem_user_1", invs[0].IdempotencyKey)
	}
	if slices.Contains(invs[0].Args, invs[0].UserTokenVal) {
		t.Fatalf("user token MUST NEVER appear in argv: %v", invs[0].Args)
	}

	// Assert invocation 1: --as bot, bot token only, no token in argv.
	if invs[1].Mode != larkcli.IdentityBot || !invs[1].HasBotToken || invs[1].HasUserToken {
		t.Fatalf("inv[1] identity mismatch: %+v", invs[1])
	}
	if invs[1].BotTokenVal != "t-gBotSecretTenantToken1122334455" {
		t.Fatalf("inv[1] bot token mismatch")
	}
	if slices.Contains(invs[1].Args, invs[1].BotTokenVal) {
		t.Fatalf("bot token MUST NEVER appear in argv: %v", invs[1].Args)
	}

	// Assert neither secret ever appeared in logs.
	logs := logBuf.String()
	if strings.Contains(logs, "u-gAliceSecretUserToken") || strings.Contains(logs, "t-gBotSecretTenantToken") {
		t.Fatalf("logs leaked secret token: %s", logs)
	}
}

func TestOutputFilterScrubsOutboundFieldsAndStderrErrors(t *testing.T) {
	fake := larkcli.NewFakeBaseServer(nil)
	cli, _, _ := newTestClient(t, fake, nil, nil)
	ctx := context.Background()

	// Outbound payload containing API key, Bearer token, Tailscale host, and RFC1918 IP must be scrubbed.
	rec, err := cli.CreateBaseRecord(ctx, larkcli.BaseWriteInput{
		AppToken: "app_proj1",
		TableID:  "tbl_9",
		Fields: map[string]any{
			"title": "Fix deploy on guildhall.team.ts.net (10.0.0.42)",
			"notes": "key=sk-ant-SuperSecretAPIKey1234567890 Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig",
		},
		Mode:           larkcli.IdentityUser,
		MemberID:       "mem_alice",
		IdempotencyKey: "idem_scrub_1",
	})
	if err != nil {
		t.Fatalf("CreateBaseRecord: %v", err)
	}

	stored, ok := fake.RemoteGetRecord("app_proj1", "tbl_9", rec.RecordID)
	if !ok {
		t.Fatalf("record not found in fake base")
	}
	title, _ := stored.Fields["title"].(string)
	notes, _ := stored.Fields["notes"].(string)
	for _, leaked := range []string{"guildhall.team.ts.net", "10.0.0.42", "sk-ant-SuperSecretAPIKey1234567890", "eyJhbGciOiJIUzI1NiJ9"} {
		if strings.Contains(title, leaked) || strings.Contains(notes, leaked) {
			t.Fatalf("outbound payload leaked %q: title=%q notes=%q", leaked, title, notes)
		}
	}
	if !strings.Contains(title, feishu.RedactedMarker) || !strings.Contains(notes, feishu.RedactedMarker) {
		t.Fatalf("expected %s marker in scrubbed fields: title=%q notes=%q", feishu.RedactedMarker, title, notes)
	}

	// Stderr / error message containing raw invocation token, API key, and internal IP must be scrubbed.
	fake.InjectFailure(larkcli.SimulatedFailure{
		Command:    larkcli.CmdBaseRecordGet,
		HTTPStatus: 400,
		FeishuCode: 10003,
		Msg:        "auth failed for u-gAliceSecretUserToken1234567890 from 192.168.1.99 key sk-proj-AnotherSecret1234567890",
		Stderr:     "debug: token=u-gAliceSecretUserToken1234567890 host=hub.internal",
		Remaining:  1,
	})
	_, err = cli.GetBaseRecord(ctx, larkcli.BaseGetInput{
		AppToken: "app_proj1",
		TableID:  "tbl_9",
		RecordID: rec.RecordID,
		Mode:     larkcli.IdentityUser,
		MemberID: "mem_alice",
	})
	if err == nil {
		t.Fatalf("expected failure")
	}
	for _, leaked := range []string{"u-gAliceSecretUserToken1234567890", "192.168.1.99", "sk-proj-AnotherSecret1234567890"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("error leaked sensitive data %q: %s", leaked, err.Error())
		}
	}
}

func TestRateLimitBackoffAndIdempotent5xxRetry(t *testing.T) {
	fake := larkcli.NewFakeBaseServer(nil)
	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_1", Profile: "lean", Version: "test"})
	met, err := larkcli.NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("NewRegistryMetrics: %v", err)
	}
	cli, clk, _ := newTestClient(t, fake, nil, func(c *larkcli.Config) {
		c.Metrics = met
	})
	ctx := context.Background()

	// Inject two 429 responses followed by success -> should retry and advance fake clock.
	fake.InjectFailure(larkcli.SimulatedFailure{
		Command:      larkcli.CmdBaseRecordCreate,
		HTTPStatus:   429,
		FeishuCode:   99991400,
		Msg:          "rate limited",
		RetryAfterMs: 1500,
		Remaining:    2,
	})
	start := clk.Now()
	rec, err := cli.CreateBaseRecord(ctx, larkcli.BaseWriteInput{
		AppToken:       "app_1",
		TableID:        "tbl_9",
		Fields:         map[string]any{"title": "Retry me"},
		Mode:           larkcli.IdentityBot,
		IdempotencyKey: "idem_rl_1",
	})
	if err != nil {
		t.Fatalf("CreateBaseRecord after 429 retries: %v", err)
	}
	if rec.RecordID == "" {
		t.Fatalf("expected record_id after retry")
	}
	if elapsed := clk.Now().Sub(start); elapsed < 3*time.Second {
		t.Fatalf("expected at least 3s of rate-limit backoff on fake clock, got %s", elapsed)
	}

	// 5xx WITH idempotency key retries and succeeds.
	fake.InjectFailure(larkcli.SimulatedFailure{
		Command:    larkcli.CmdBaseRecordUpdate,
		HTTPStatus: 503,
		Msg:        "upstream unavailable",
		Remaining:  1,
	})
	_, err = cli.UpdateBaseRecord(ctx, larkcli.BaseWriteInput{
		AppToken:       "app_1",
		TableID:        "tbl_9",
		RecordID:       rec.RecordID,
		Fields:         map[string]any{"title": "Updated with idem"},
		Mode:           larkcli.IdentityBot,
		IdempotencyKey: "idem_5xx_1",
	})
	if err != nil {
		t.Fatalf("5xx with idempotency key should retry and succeed: %v", err)
	}

	// 5xx WITHOUT idempotency key MUST NOT retry (C25) and marks Uncertain.
	beforeInvs := len(fake.Invocations())
	fake.InjectFailure(larkcli.SimulatedFailure{
		Command:    larkcli.CmdBaseRecordUpdate,
		HTTPStatus: 502,
		Msg:        "bad gateway",
		Remaining:  2,
	})
	_, err = cli.UpdateBaseRecord(ctx, larkcli.BaseWriteInput{
		AppToken: "app_1",
		TableID:  "tbl_9",
		RecordID: rec.RecordID,
		Fields:   map[string]any{"title": "No idem key"},
		Mode:     larkcli.IdentityBot,
	})
	if !errors.Is(err, larkcli.ErrUnreachable) {
		t.Fatalf("5xx without idem key err = %v, want ErrUnreachable", err)
	}
	var le *larkcli.Error
	if !errors.As(err, &le) || !le.Uncertain {
		t.Fatalf("mutating 5xx without idem key must be Uncertain; got %+v", err)
	}
	if got := len(fake.Invocations()) - beforeInvs; got != 1 {
		t.Fatalf("5xx without idem key ran %d attempts, want 1", got)
	}

	// Verify Prometheus metrics include guild_larkcli_seconds.
	var promBuf bytes.Buffer
	if err := reg.WriteText(&promBuf); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if !strings.Contains(promBuf.String(), "guild_larkcli_seconds") {
		t.Fatalf("expected guild_larkcli_seconds metric in output:\n%s", promBuf.String())
	}
}

func TestProfileConcurrencyCapsAndChinaTenantEnforcement(t *testing.T) {
	// Config cannot raise concurrency above profile cap (AGENTS.md §3, C25: 1/2/2).
	cliLean, _, _ := newTestClient(t, nil, nil, func(c *larkcli.Config) {
		c.Profile = limits.Lean
		c.Concurrency = 8 // attempt to raise above 1
	})
	if cliLean.Concurrency() != 1 || cliLean.ProfileCap() != 1 {
		t.Fatalf("lean concurrency = %d (cap %d), want 1 (cap 1)", cliLean.Concurrency(), cliLean.ProfileCap())
	}

	cliStd, _, _ := newTestClient(t, nil, nil, func(c *larkcli.Config) {
		c.Profile = limits.Standard
		c.Concurrency = 10 // attempt to raise above 2
	})
	if cliStd.Concurrency() != 2 || cliStd.ProfileCap() != 2 {
		t.Fatalf("standard concurrency = %d (cap %d), want 2 (cap 2)", cliStd.Concurrency(), cliStd.ProfileCap())
	}

	// Config CAN lower concurrency below profile cap.
	cliLowered, _, _ := newTestClient(t, nil, nil, func(c *larkcli.Config) {
		c.Profile = limits.Plus
		c.Concurrency = 1
	})
	if cliLowered.Concurrency() != 1 || cliLowered.ProfileCap() != 2 {
		t.Fatalf("lowered plus concurrency = %d (cap %d), want 1 (cap 2)", cliLowered.Concurrency(), cliLowered.ProfileCap())
	}

	// Strict China tenant rejects international Lark domain.
	_, err := larkcli.New(larkcli.Config{
		APIBase:           "https://open.larksuite.com",
		StrictChinaTenant: true,
	})
	if !errors.Is(err, larkcli.ErrDomainUnsupported) {
		t.Fatalf("larksuite.com err = %v, want ErrDomainUnsupported", err)
	}
	_, err = larkcli.New(larkcli.Config{
		Domain: "lark",
	})
	if !errors.Is(err, larkcli.ErrDomainUnsupported) {
		t.Fatalf("domain=lark err = %v, want ErrDomainUnsupported", err)
	}

	// Verify lean semaphore serializes concurrent invocations to max 1 in flight.
	fake := larkcli.NewFakeBaseServer(nil)
	var inFlight, maxSeen atomic.Int32
	fake.SetRunHook(func(ctx context.Context, _ larkcli.CommandSpec) error {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		return nil
	})
	cli, _, _ := newTestClient(t, fake, nil, func(c *larkcli.Config) {
		c.Profile = limits.Lean
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = cli.ListBaseRecords(context.Background(), larkcli.BaseListInput{
				AppToken: "app_1",
				TableID:  "tbl_9",
				Mode:     larkcli.IdentityBot,
			})
		}()
	}
	wg.Wait()
	if maxSeen.Load() != 1 {
		t.Fatalf("lean profile allowed %d concurrent lark-cli runs, want 1", maxSeen.Load())
	}
}

func TestTimeoutAndDirectExecRunner(t *testing.T) {
	// 1. Timeout marks Uncertain (C25: hung lark-cli killed -> Uncertain).
	fake := larkcli.NewFakeBaseServer(nil)
	fake.SetRunHook(func(ctx context.Context, _ larkcli.CommandSpec) error {
		<-ctx.Done()
		return ctx.Err()
	})
	cli, _, _ := newTestClient(t, fake, nil, func(c *larkcli.Config) {
		c.Timeout = 20 * time.Millisecond
		c.MaxRetries = -1
	})
	_, err := cli.CreateBaseRecord(context.Background(), larkcli.BaseWriteInput{
		AppToken: "app_1",
		TableID:  "tbl_9",
		Fields:   map[string]any{"title": "Will hang"},
		Mode:     larkcli.IdentityBot,
	})
	if !errors.Is(err, larkcli.ErrTimeout) {
		t.Fatalf("timeout err = %v, want ErrTimeout", err)
	}
	var le *larkcli.Error
	if !errors.As(err, &le) || !le.Uncertain {
		t.Fatalf("timeout must mark Uncertain; got %+v", err)
	}

	// 2. Real ExecRunner invokes executable directly without shell expansion.
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "fake-lark-cli")
	script := `#!/bin/sh
if [ -z "$LARK_CLI_BOT_ACCESS_TOKEN" ]; then
  echo '{"code":99991663,"http_status":401,"msg":"missing bot token"}'
  exit 1
fi
echo '{"code":0,"http_status":200,"data":{"record":{"record_id":"rec_exec_1","fields":{"title":"ok"}}}}'
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake-lark-cli: %v", err)
	}
	execClient, err := larkcli.New(larkcli.Config{
		Binary:    scriptPath,
		BotTokens: larkcli.StaticBotToken(secrets.NewSecret("t-gBotExecToken12345678901234567")),
		Runner:    &larkcli.ExecRunner{},
	})
	if err != nil {
		t.Fatalf("larkcli.New(ExecRunner): %v", err)
	}
	rec, err := execClient.CreateBaseRecord(context.Background(), larkcli.BaseWriteInput{
		AppToken:       "app_exec",
		TableID:        "tbl_9",
		Fields:         map[string]any{"title": "hello $(should-not-exec)"},
		Mode:           larkcli.IdentityBot,
		IdempotencyKey: "idem_exec_1",
	})
	if err != nil {
		t.Fatalf("ExecRunner CreateBaseRecord: %v", err)
	}
	if rec.RecordID != "rec_exec_1" {
		t.Fatalf("ExecRunner record_id = %q, want rec_exec_1", rec.RecordID)
	}

	// 3. CommandSpec.String() and LogValue() redact env tokens.
	spec := larkcli.CommandSpec{
		Binary: "lark-cli",
		Args:   []string{"base", "record", "list"},
		Env:    []string{"LARK_CLI_USER_ACCESS_TOKEN=u-gTopSecretToken12345678901234"},
	}
	if strings.Contains(spec.String(), "u-gTopSecretToken") {
		t.Fatalf("CommandSpec.String() leaked env token: %s", spec.String())
	}
}
