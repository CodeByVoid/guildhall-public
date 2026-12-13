package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// controlledTestAdapter is a deterministic in-process executor adapter for real-daemon E2E tests.
// It verifies that guildd's relay -> turns.Scheduler -> ClaimQueuedBatch -> adapter -> reply lifecycle
// runs end-to-end without making external model calls.
type controlledTestAdapter struct {
	kind string

	mu      sync.Mutex
	prompts []string
	chans   map[string]chan adapters.AdapterEvent
	gate    chan struct{} // when non-nil, StartTurn waits on gate before completing
	started chan string   // receives turnID when adapter begins executing

	callCount atomic.Int32
}

var _ adapters.Adapter = (*controlledTestAdapter)(nil)

func (a *controlledTestAdapter) Kind() string { return a.kind }

func (a *controlledTestAdapter) Capabilities() adapters.Caps {
	return adapters.Caps{Steer: true, Resume: true, RunsPerProcess: 4, ProcessScope: adapters.ProcessScopeProfileOrg}
}

func (a *controlledTestAdapter) EnsureSession(_ context.Context, spec adapters.SessionSpec) (adapters.SessionRef, error) {
	return adapters.SessionRef{
		ID:       "sess_" + spec.ThreadID,
		ThreadID: spec.ThreadID,
		OrgID:    spec.OrgID,
		Profile:  spec.Profile,
	}, nil
}

func (a *controlledTestAdapter) StartTurn(ctx context.Context, ref adapters.SessionRef, input adapters.TurnInput) (adapters.TurnHandle, error) {
	a.callCount.Add(1)
	ch := make(chan adapters.AdapterEvent, 8)
	a.mu.Lock()
	if a.chans == nil {
		a.chans = make(map[string]chan adapters.AdapterEvent)
	}
	a.prompts = append(a.prompts, input.Text)
	a.chans[input.TurnID] = ch
	gate := a.gate
	started := a.started
	a.mu.Unlock()

	handle := adapters.TurnHandle{TurnID: input.TurnID, Session: ref}

	go func() {
		defer close(ch)
		if started != nil {
			select {
			case started <- input.TurnID:
			default:
			}
		}
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				return
			}
		}
		ch <- adapters.AdapterEvent{
			Kind: "agent.text.delta",
			Payload: &v1.AgentText{
				TurnId: input.TurnID,
				ItemId: "item_1",
				Text:   "ACK: " + input.Text,
			},
		}
		ch <- adapters.AdapterEvent{
			Kind: "agent.text.final",
			Payload: &v1.AgentText{
				TurnId: input.TurnID,
				ItemId: "item_1",
				Text:   "ACK: " + input.Text,
			},
		}
		ch <- adapters.AdapterEvent{
			Kind: "turn.ended",
			Outcome: &adapters.TurnOutcome{
				State: "completed",
			},
		}
	}()
	return handle, nil
}

func (a *controlledTestAdapter) Events(h adapters.TurnHandle) <-chan adapters.AdapterEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.chans[h.TurnID]
}

func (a *controlledTestAdapter) Steer(_ context.Context, _ adapters.TurnHandle, _ string) error {
	return nil
}

func (a *controlledTestAdapter) Interrupt(_ context.Context, _ adapters.TurnHandle) error {
	return nil
}

func (a *controlledTestAdapter) Hibernate(_ context.Context, _ adapters.SessionRef) error {
	return nil
}

func (a *controlledTestAdapter) Close(_ context.Context, _ adapters.SessionRef) error {
	return nil
}

func (a *controlledTestAdapter) StopIdle(_ context.Context, _ time.Duration) int {
	return 0
}

// TestP0_1_MessageDeliveryRetryAndCrashRecovery verifies P0 #1 end-to-end against real guildd:
//  1. SendMessage commits a queued message -> turns.Scheduler claims batch -> executor runs ->
//     produces reply text and marks turn Completed and message Committed/Delivered.
//  2. Retrying SendMessage with the same client_msg_id returns already_exists/client_msg_id and
//     never executes the adapter twice.
//  3. After a crash leaving a live Running turn in SQLite, restart marks the turn and thread
//     Interrupted, holds new SendMessage prompts in Queued state without auto-running, and executes
//     only after a human explicitly calls ThreadService.Continue.
func TestP0_1_MessageDeliveryRetryAndCrashRecovery(t *testing.T) {
	hubRoot := t.TempDir()
	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	masterKey := newRandomMasterKey(t)
	sharedSessionKey := make([]byte, 32)
	copy(sharedSessionKey, masterKey)

	adp := &controlledTestAdapter{
		kind:    adapters.KindHermes,
		started: make(chan string, 8),
	}
	adpMap := turns.AdapterMap{
		adapters.KindHermes:     adp,
		adapters.KindClaudeCode: adp,
		"claude_code":           adp,
	}

	fakeFeishu := &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-p01-tok",
			RefreshToken:     "u-p01-ref",
			ExpiresAt:        time.Now().Add(2 * time.Hour),
			RefreshExpiresAt: time.Now().Add(24 * time.Hour),
		},
	}

	bootDaemon := func(adapterLookup turns.AdapterLookup) (*daemon, string, context.CancelFunc, <-chan error) {
		t.Helper()
		d := newDaemon(cfg, slog.New(slog.DiscardHandler))
		d.configPath = cfgPath
		d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
		d.keychain = secrets.NewMemoryKeychainProvider(masterKey)
		d.feishuClient = fakeFeishu
		d.sessionKey = sharedSessionKey
		d.turnAdapters = adapterLookup
		d.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
		d.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 420e9, UsedBytes: 92e9}}

		addrCh := make(chan string, 1)
		d.onListen = func(a net.Addr) { addrCh <- a.String() }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- d.Run(ctx) }()

		select {
		case addr := <-addrCh:
			return d, addr, cancel, done
		case derr := <-done:
			cancel()
			t.Fatalf("daemon exited before listening: %v", derr)
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("daemon listen timeout")
		}
		return nil, "", nil, nil
	}

	d1, addr1, cancel1, done1 := bootDaemon(adpMap)
	ctx := context.Background()
	nowMs := time.Now().UTC().UnixMilli()

	// Seed org, project, admin member, and shared thread.
	if err := d1.store.Tx(ctx, func(w *store.Writer) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_p01', 'P01 Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_p01', 'ou_p01', 'P01 Admin', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_p01', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_p01', 'super_admin', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_p01', 'member', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_p01', 'org_p01', 'P01 Project', 'active', 'hermes', ?)`, []any{nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_p01', 'mem_p01')`, nil},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_p01', 'prj_p01', 'shared', 'mem_p01', 'P01 Delivery Thread', 'idle', ?, ?)`, []any{nowMs, nowMs}},
		} {
			if _, err := w.ExecContext(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	hc := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Authenticate admin via real OAuth flow.
	fakeFeishu.SetUser(identity.FeishuUserInfo{OpenID: "ou_p01", Name: "P01 Admin"})
	authCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, "http://"+addr1, ""))
	startRes, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		LoopbackPort: 22001,
	})
	if err != nil {
		t.Fatalf("StartFeishuLogin: %v", err)
	}
	cbResp, err := hc.Get("http://" + addr1 + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	_ = cbResp.Body.Close()
	loc, _ := url.Parse(cbResp.Header.Get("Location"))
	loginRes, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: loc.Query().Get("code"),
		DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
	})
	if err != nil {
		t.Fatalf("CompleteLogin: %v", err)
	}
	tok := loginRes.GetAccessToken()

	// 1. SendMessage triggers real turn execution from queued -> running -> completed with reply.
	threadCli1 := guildhallv1connect.NewThreadServiceClient(newConnectClient(tr, "http://"+addr1, tok))
	sendRes, err := threadCli1.SendMessage(ctx, &v1.SendMessageRequest{
		Thread:      "thr_p01",
		ClientMsgId: "p01-msg-1",
		Text:        "Summarize today's release plan",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if sendRes.GetMessage().GetId() == "" {
		t.Fatalf("SendMessage returned empty message id: %+v", sendRes)
	}

	// Poll SQLite until the turn finishes and assistant reply is persisted.
	deadline := time.Now().Add(5 * time.Second)
	var turnState, promptState, replyText string
	for time.Now().Before(deadline) {
		_ = d1.store.Read(ctx, func(r *store.Reader) error {
			_ = r.QueryRowContext(ctx, `SELECT state FROM turn WHERE thread_id = 'thr_p01' ORDER BY started_at DESC LIMIT 1`).Scan(&turnState)
			_ = r.QueryRowContext(ctx, `SELECT state FROM message WHERE id = ?`, sendRes.GetMessage().GetId()).Scan(&promptState)
			_ = r.QueryRowContext(ctx, `SELECT text FROM message WHERE thread_id = 'thr_p01' AND kind = 'agent' ORDER BY seq DESC LIMIT 1`).Scan(&replyText)
			return nil
		})
		if strings.EqualFold(turnState, "completed") && strings.Contains(replyText, "ACK: Summarize today's release plan") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.EqualFold(turnState, "completed") || !strings.Contains(replyText, "ACK: Summarize today's release plan") {
		t.Fatalf("turn did not complete with expected reply: state=%q promptState=%q reply=%q calls=%d", turnState, promptState, replyText, adp.callCount.Load())
	}
	if strings.EqualFold(promptState, "queued") {
		t.Fatalf("prompt message remained queued after turn completion: state=%q", promptState)
	}
	histRes, err := threadCli1.GetHistory(ctx, &v1.GetHistoryRequest{Thread: "thr_p01", Limit: 10})
	if err != nil || len(histRes.GetMessages()) < 2 {
		t.Fatalf("GetHistory after completion = %+v err=%v", histRes, err)
	}
	if adp.callCount.Load() != 1 {
		t.Fatalf("expected exactly 1 adapter execution, got %d", adp.callCount.Load())
	}

	// 2. Retrying SendMessage with the same client_msg_id must NOT re-execute the adapter.
	_, dupErr := threadCli1.SendMessage(ctx, &v1.SendMessageRequest{
		Thread:      "thr_p01",
		ClientMsgId: "p01-msg-1",
		Text:        "Summarize today's release plan",
	})
	if dupErr == nil {
		t.Fatal("expected already_exists error on duplicate client_msg_id retry")
	}
	var ce *connect.Error
	if !errors.As(dupErr, &ce) || ce.Code() != connect.CodeAlreadyExists {
		t.Fatalf("duplicate SendMessage error = %v, want already_exists", dupErr)
	}
	time.Sleep(80 * time.Millisecond)
	if adp.callCount.Load() != 1 {
		t.Fatalf("duplicate client_msg_id re-executed adapter! calls=%d", adp.callCount.Load())
	}

	// Shutdown daemon 1 cleanly, then simulate a crashed live turn from a previous boot in SQLite.
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("daemon 1 shutdown: %v", err)
	}

	// Seed an orphaned Running turn (as if daemon crashed mid-turn) before daemon 2 boots.
	stRaw, err := store.Open(ctx, store.Options{Path: cfg.Store.Path}.WithSizes(store.ProfileSizes{
		CacheSizeBytes: int64(d1.caps.SQLiteCacheBytes()),
		MmapSizeBytes:  int64(d1.caps.SQLiteMmapBytes()),
	}))
	if err != nil {
		t.Fatalf("reopen store to simulate crash: %v", err)
	}
	crashMs := time.Now().UTC().UnixMilli()
	if err := stRaw.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `UPDATE thread SET status = 'running', updated_at = ? WHERE id = 'thr_p01'`, crashMs); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO turn (id, thread_id, initiator_id, state, backend, started_at)
			VALUES ('trn_crashed_p01', 'thr_p01', 'mem_p01', 'Running', 'hermes', ?)`, crashMs)
		return err
	}); err != nil {
		_ = stRaw.Close()
		t.Fatalf("seed crashed turn: %v", err)
	}
	if err := stRaw.Close(); err != nil {
		t.Fatalf("close raw store: %v", err)
	}

	// 3. Boot daemon 2 on the same DB: recovery marks turn & thread Interrupted; NO auto-replay!
	adp2 := &controlledTestAdapter{
		kind:    adapters.KindHermes,
		started: make(chan string, 8),
	}
	adpMap2 := turns.AdapterMap{
		adapters.KindHermes:     adp2,
		adapters.KindClaudeCode: adp2,
		"claude_code":           adp2,
	}
	d2, addr2, cancel2, done2 := bootDaemon(adpMap2)
	defer func() {
		cancel2()
		if err := <-done2; err != nil {
			t.Fatalf("daemon 2 shutdown: %v", err)
		}
	}()

	var crashedTurnState, recoveredThreadStatus string
	if err := d2.store.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx, `SELECT state FROM turn WHERE id = 'trn_crashed_p01'`).Scan(&crashedTurnState); err != nil {
			return err
		}
		return r.QueryRowContext(ctx, `SELECT status FROM thread WHERE id = 'thr_p01'`).Scan(&recoveredThreadStatus)
	}); err != nil {
		t.Fatalf("query recovered state: %v", err)
	}
	if !strings.EqualFold(crashedTurnState, "interrupted") || !strings.EqualFold(recoveredThreadStatus, "interrupted") {
		t.Fatalf("expected crashed turn and thread to be Interrupted, got turn=%q thread=%q", crashedTurnState, recoveredThreadStatus)
	}

	// Sending a message while thread is Interrupted MUST hold it in Queued state and NOT run executor.
	threadCli2 := guildhallv1connect.NewThreadServiceClient(newConnectClient(tr, "http://"+addr2, tok))
	heldRes, err := threadCli2.SendMessage(ctx, &v1.SendMessageRequest{
		Thread:      "thr_p01",
		ClientMsgId: "p01-msg-after-crash",
		Text:        "Continue after manual review",
	})
	if err != nil {
		t.Fatalf("SendMessage on interrupted thread: %v", err)
	}
	if heldRes.GetQueuePosition() < 1 || heldRes.GetMessage().GetState() != v1.MessageState_MESSAGE_STATE_QUEUED {
		t.Fatalf("expected message held in queue on interrupted thread, got pos=%d state=%v", heldRes.GetQueuePosition(), heldRes.GetMessage().GetState())
	}
	time.Sleep(150 * time.Millisecond)
	if adp2.callCount.Load() != 0 {
		t.Fatalf("interrupted thread auto-ran executor without human Continue/Restart! calls=%d", adp2.callCount.Load())
	}

	// Human calls ThreadService.Continue -> now scheduler claims the held message and runs the turn!
	if _, err := threadCli2.Continue(ctx, &v1.ContinueRequest{
		Thread: "thr_p01",
		Note:   proto.String("Reviewed side effects, resume"),
	}); err != nil {
		t.Fatalf("ThreadService.Continue: %v", err)
	}

	deadline = time.Now().Add(5 * time.Second)
	var resumedReply string
	for time.Now().Before(deadline) {
		_ = d2.store.Read(ctx, func(r *store.Reader) error {
			_ = r.QueryRowContext(ctx, `SELECT text FROM message WHERE thread_id = 'thr_p01' AND kind = 'agent' ORDER BY seq DESC LIMIT 1`).Scan(&resumedReply)
			return nil
		})
		if strings.Contains(resumedReply, "ACK: Continue after manual review") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(resumedReply, "ACK: Continue after manual review") || adp2.callCount.Load() != 1 {
		t.Fatalf("resumed turn did not run after Continue: reply=%q calls=%d", resumedReply, adp2.callCount.Load())
	}
}
