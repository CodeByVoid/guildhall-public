package feishu_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

func TestOutboxExecutorWiring_MessageNoticeApprovalAndRetries(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clock := testkit.NewClock(time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC))
	srv := newFeishuTestServer(t, clock)

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:        filepath.Join(t.TempDir(), "guild.db"),
		BatchWindow: 2 * time.Millisecond,
		Now:         clock.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	reg := metrics.NewRegistry(metrics.Options{})
	met, err := feishu.NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("NewRegistryMetrics: %v", err)
	}

	conn, err := feishu.NewConnector(feishu.ConnectorConfig{
		APIBase:   srv.URL(),
		AppID:     srv.base.AppID(),
		AppSecret: secrets.NewSecret(srv.base.AppSecret()),
		Now:       clock.Now,
		Sleep:     func(_ context.Context, _ time.Duration) error { return nil },
	}, feishu.ConnectorDeps{
		Approvers: &stubApproverDir{
			byRole: map[string][]string{"executive": {"ou_chairman"}},
		},
		Metrics: met,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	outboxReg := outbox.DefaultRegistry()
	if err := conn.RegisterOutboxExecutors(outboxReg); err != nil {
		t.Fatalf("RegisterOutboxExecutors: %v", err)
	}
	eng, err := outbox.New(st, outbox.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		Registry:      outboxReg,
		Now:           clock.Now,
		RetryBackoffs: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("outbox.Start: %v", err)
	}
	defer eng.Stop()

	// Inject transient HTTP 429 (with Retry-After) + 503 on message sends: client retries cleanly with uuid!
	srv.InjectFault("/open-apis/im/v1/messages", http.StatusTooManyRequests, 1, "1")

	// 0. Create an Uncertain non-notice intent on target "user:ou_lin" to verify V6 notice=1
	//    alert cards bypass Uncertain blockers on the same target (C19, WP-109, WP-110).
	var blockingSE outbox.SideEffect
	if err := st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		blockingSE, perr = eng.Plan(ctx, w, outbox.PlanRequest{
			OriginKind:     "turn",
			OriginID:       "trn_blk",
			InitiatorID:    "mem_dev",
			Kind:           outbox.KindFeishuMessagePost,
			Target:         "user:ou_lin",
			IdemKey:        "blk:trn_blk",
			Payload:        []byte(`{"receive_id_type":"open_id","receive_id":"ou_lin","msg_type":"text","text":"blocked"}`),
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("Plan blocking intent: %v", err)
	}
	if _, err := eng.BeginExecute(ctx, blockingSE.ID); err != nil {
		t.Fatalf("BeginExecute: %v", err)
	}
	if _, err := eng.MarkUncertain(ctx, blockingSE.ID, "simulated crash while executing"); err != nil {
		t.Fatalf("MarkUncertain: %v", err)
	}

	// 1. Plan & execute a V6 notice=1 alert card intent through the real outbox engine.
	alertCard := feishu.RenderAlertCard(feishu.LocaleEN, conn.Links, feishu.AlertCardData{
		AlertID:      "alr_outbox_1",
		Kind:         "backup_failed",
		Severity:     "warning",
		Subject:      "Target unreachable with leaked key ghp_1234567890abcdefghij123456",
		Source:       "backup",
		FirstSeen:    clock.Now(),
		LastSeen:     clock.Now(),
		Count:        1,
		RoutedToName: "Lin",
	})
	var noticeSE outbox.SideEffect
	if err := st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		noticeSE, perr = feishu.PlanNoticeCardIntent(ctx, eng, w,
			"alert", "alr_outbox_1", "system", "ou_lin", "alr_outbox_1",
			feishu.LocaleEN, alertCard, "notice:alr_outbox_1:ou_lin")
		return perr
	}); err != nil {
		t.Fatalf("PlanNoticeCardIntent: %v", err)
	}

	confirmed := waitOutboxState(t, eng, noticeSE.ID, outbox.StateConfirmed)
	if !confirmed.Notice || !strings.HasPrefix(confirmed.Result, "message_id:om_fake_") {
		t.Fatalf("unexpected confirmed notice side_effect: %+v", confirmed)
	}
	msgID := strings.TrimPrefix(confirmed.Result, "message_id:")

	// Verify OutputFilter scrubbed ghp_ token before hitting FakeFeishu AND alert card is tracked!
	sent := srv.base.SentCards()
	if len(sent) != 1 {
		t.Fatalf("expected 1 card in FakeFeishu, got %d", len(sent))
	}
	if strings.Contains(sent[0].Content, "ghp_1234567890abcdefghij123456") {
		t.Fatalf("outbox feishu.message.post leaked ghp_ token!")
	}
	if tracked := conn.Throttler.TrackedAlertCards("alr_outbox_1"); len(tracked) != 1 || tracked[0].MessageID != msgID {
		t.Fatalf("expected alert card auto-tracked on outbox send, got %+v", tracked)
	}

	// Inject a transient HTTP 503 on card update: PATCH is idempotent so client retries cleanly.
	srv.InjectFault("/open-apis/im/v1/messages/", http.StatusServiceUnavailable, 1, "")

	// 2. Plan & execute feishu.card.update through outbox.
	updatedCard := feishu.RenderAlertCard(feishu.LocaleEN, conn.Links, feishu.AlertCardData{
		AlertID:    "alr_outbox_1",
		Kind:       "backup_failed",
		Severity:   "warning",
		Subject:    "Target recovered",
		Source:     "backup",
		FirstSeen:  clock.Now(),
		LastSeen:   clock.Now(),
		Count:      1,
		ResolvedBy: "system",
		ResolvedAt: clock.Now(),
	})
	var updSE outbox.SideEffect
	if err := st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		updSE, perr = feishu.PlanCardUpdateIntent(ctx, eng, w,
			"alert", "alr_outbox_1", "", "system", msgID, updatedCard, true, true, "upd:alr_outbox_1")
		return perr
	}); err != nil {
		t.Fatalf("PlanCardUpdateIntent: %v", err)
	}
	_ = waitOutboxState(t, eng, updSE.ID, outbox.StateConfirmed)
	if cards := srv.base.SentCards(); cards[0].UpdatedCount < 1 || !strings.Contains(cards[0].Content, "Resolved by system") {
		t.Fatalf("expected card updated via outbox, got %+v", cards[0])
	}

	// 3. Plan & execute feishu.approval.request using internal/relay's exact payload shape!
	relayAprPayload, _ := json.Marshal(map[string]any{
		"approval_id": "apr_from_relay",
		"category":    "billing_change",
		"thread_id":   "thr_1",
		"message_id":  "msg_1",
		"deadline":    clock.Now().Add(24 * time.Hour).UnixMilli(),
	})
	var aprSE outbox.SideEffect
	if err := st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		aprSE, perr = eng.Plan(ctx, w, outbox.PlanRequest{
			OriginKind:  "message",
			OriginID:    "msg_1",
			ThreadID:    "thr_1",
			InitiatorID: "mem_dev",
			Kind:        outbox.KindFeishuApprovalRequest,
			Target:      "feishu:approval:apr_from_relay",
			IdemKey:     "redline:msg_1",
			Payload:     relayAprPayload,
		})
		return perr
	}); err != nil {
		t.Fatalf("Plan approval intent: %v", err)
	}
	aprDone := waitOutboxState(t, eng, aprSE.ID, outbox.StateConfirmed)
	if !strings.HasPrefix(aprDone.Result, "instance_code:fapr_") {
		t.Fatalf("unexpected approval outbox result: %+v", aprDone)
	}

	// Verify Prometheus metrics output renders all C25 metric families cleanly.
	var metBuf stringsBuilderWriter
	if err := reg.WriteText(&metBuf); err != nil {
		t.Fatalf("metrics WriteText: %v", err)
	}
	for _, name := range []string{
		"guild_feishu_calls_total",
		"guild_feishu_rate_wait_seconds",
		"guild_feishu_conn_up",
		"guild_feishu_card_updates_coalesced_total",
		"guild_feishu_redactions_total",
	} {
		if !strings.Contains(metBuf.String(), name) {
			t.Errorf("missing expected metric %q in scrape output", name)
		}
	}
}

func TestClient_ChinaTenantDefaultsContactsTokensBrokerAndInviteResend(t *testing.T) {
	t.Parallel()

	// 1. Default APIBase is China tenant https://open.feishu.cn (Q3).
	defaultClient, err := feishu.NewClient(feishu.ClientConfig{})
	if err != nil {
		t.Fatalf("NewClient default: %v", err)
	}
	if defaultClient.APIBase() != config.DefaultFeishuAPIBase {
		t.Fatalf("default APIBase = %q, want %q", defaultClient.APIBase(), config.DefaultFeishuAPIBase)
	}

	// 2. Strict China tenant mode rejects international Lark domains (C25) while allowing feishu.cn.
	if _, err := feishu.NewClient(feishu.ClientConfig{
		APIBase:           "https://open.larksuite.com",
		StrictChinaTenant: true,
	}); !errors.Is(err, feishu.ErrDomainUnsupported) {
		t.Fatalf("expected ErrDomainUnsupported for Lark in strict mode, got %v", err)
	}
	if _, err := feishu.NewClient(feishu.ClientConfig{
		Domain: "lark",
	}); !errors.Is(err, feishu.ErrDomainUnsupported) {
		t.Fatalf("expected ErrDomainUnsupported for Domain=lark, got %v", err)
	}
	// Non-strict mode switches base URL with zero code changes.
	larkClient, err := feishu.NewClient(feishu.ClientConfig{
		APIBase: "https://open.larksuite.com/",
	})
	if err != nil || larkClient.APIBase() != "https://open.larksuite.com" {
		t.Fatalf("expected configurable APIBase without code changes, got %v %q", err, larkClient.APIBase())
	}

	// 3. Contacts search (tenant & user token via WP-019 tokens.Broker) and Invite 60-min resend limit.
	ctx := context.Background()
	clock := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	srv := newFeishuTestServer(t, clock)
	srv.base.AddUser(testkit.FeishuUser{
		OpenID:         "ou_alice",
		UnionID:        "on_alice",
		Name:           "Alice Zhang",
		Email:          "alice@example.com",
		DepartmentID:   "od_eng",
		DepartmentName: "Engineering",
	})

	// Mint a real user token through FakeFeishu PKCE OAuth and store in WP-019 tokens.Broker.
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(t.TempDir(), "secrets"),
		Keychain: secrets.NewMemoryKeychainProvider(make([]byte, 32)),
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	refresher, err := tokens.NewHTTPFeishuRefresher(tokens.FeishuHTTPConfig{
		APIBase:   srv.URL(),
		AppID:     srv.base.AppID(),
		AppSecret: secrets.NewSecret(srv.base.AppSecret()),
		Now:       clock.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPFeishuRefresher: %v", err)
	}
	broker, err := tokens.New(secStore, tokens.Config{}, tokens.Deps{
		FeishuRefresher: refresher,
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatalf("tokens.New: %v", err)
	}
	idClient, err := identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
		APIBase:   srv.URL(),
		AppID:     srv.base.AppID(),
		AppSecret: srv.base.AppSecret(),
		Now:       clock.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPFeishuClient: %v", err)
	}
	verifier, challenge, err := identity.GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE: %v", err)
	}
	code := srv.base.IssueAuthCode("ou_alice", "http://127.0.0.1/cb", challenge)
	userTok, err := idClient.ExchangeCode(ctx, code, verifier, "http://127.0.0.1/cb")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if err := broker.StoreFeishuUserToken(ctx, "mem_alice", userTok); err != nil {
		t.Fatalf("StoreFeishuUserToken: %v", err)
	}

	conn, err := feishu.NewConnector(feishu.ConnectorConfig{
		APIBase:   srv.URL(),
		AppID:     srv.base.AppID(),
		AppSecret: secrets.NewSecret(srv.base.AppSecret()),
		Now:       clock.Now,
	}, feishu.ConnectorDeps{
		UserTokens: broker,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// Tenant-scoped Contacts search returns open_id and union_id.
	found, err := conn.Client.SearchContacts(ctx, "alice@example.com")
	if err != nil || len(found) != 1 || found[0].OpenID != "ou_alice" || found[0].UnionID != "on_alice" {
		t.Fatalf("SearchContacts = (%+v, %v), want ou_alice/on_alice", found, err)
	}

	// User-scoped Contacts search via WP-019 tokens.Broker succeeds without exposing tokens.
	foundAsUser, err := conn.Client.SearchContactsAsUser(ctx, "mem_alice", "Alice")
	if err != nil || len(foundAsUser) != 1 || foundAsUser[0].OpenID != "ou_alice" {
		t.Fatalf("SearchContactsAsUser = (%+v, %v), want ou_alice", foundAsUser, err)
	}

	// Invite card + once-per-hour resend guard (C25) + old card updated to "Invite resent" (§13).
	firstInv, err := conn.SendInviteCard(ctx, "mem_new", "ou_alice", feishu.LocaleEN, feishu.InviteCardData{
		AdminName: "Taylor",
		Roles:     []string{"member", "developer"},
		Projects:  []string{"ShopApp"},
	}, "inv-1")
	if err != nil || firstInv.MessageID == "" {
		t.Fatalf("SendInviteCard: %v %+v", err, firstInv)
	}
	if _, err := conn.ResendInviteCard(ctx, "mem_new", "ou_alice", feishu.LocaleEN, feishu.InviteCardData{AdminName: "Taylor"}, "inv-2"); !errors.Is(err, feishu.ErrInviteResendTooSoon) {
		t.Fatalf("expected ErrInviteResendTooSoon before 60 min, got %v", err)
	}
	clock.Advance(61 * time.Minute)
	secondInv, err := conn.ResendInviteCard(ctx, "mem_new", "ou_alice", feishu.LocaleEN, feishu.InviteCardData{AdminName: "Taylor"}, "inv-2")
	if err != nil || secondInv.MessageID == "" || secondInv.MessageID == firstInv.MessageID {
		t.Fatalf("ResendInviteCard after 61 min failed: %v %+v", err, secondInv)
	}
	cards := srv.base.SentCards()
	if len(cards) != 2 || !strings.Contains(cards[0].Content, "Invite resent") {
		t.Fatalf("expected first invite card updated to 'Invite resent', got %+v", cards)
	}
}

func waitOutboxState(t *testing.T, eng *outbox.Engine, id string, want outbox.State) outbox.SideEffect {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		se, err := eng.Get(context.Background(), id)
		if err == nil && se.State == want {
			return se
		}
		time.Sleep(10 * time.Millisecond)
	}
	se, _ := eng.Get(context.Background(), id)
	t.Fatalf("timed out waiting for side_effect %s state %s (last=%+v)", id, want, se)
	return outbox.SideEffect{}
}
