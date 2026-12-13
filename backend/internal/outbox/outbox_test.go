package outbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func openTestStoreAt(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:        dbPath,
		BatchWindow: 2 * time.Millisecond,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return st
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st := openTestStoreAt(t, filepath.Join(t.TempDir(), "guild.db"))
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func planTx(t *testing.T, st *store.Store, eng *outbox.Engine, req outbox.PlanRequest) outbox.SideEffect {
	t.Helper()
	var se outbox.SideEffect
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		var perr error
		se, perr = eng.Plan(context.Background(), w, req)
		return perr
	})
	if err != nil {
		t.Fatalf("Plan(%s, %s): %v", req.Kind, req.Target, err)
	}
	return se
}

func waitForState(t *testing.T, eng *outbox.Engine, id string, want outbox.State, timeout time.Duration) outbox.SideEffect {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		se, err := eng.Get(context.Background(), id)
		if err == nil && se.State == want {
			return se
		}
		time.Sleep(5 * time.Millisecond)
	}
	se, err := eng.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("waitForState(%s, %s): Get failed: %v", id, want, err)
	}
	t.Fatalf("waitForState(%s): got state %s, want %s (result=%q)", id, se.State, want, se.Result)
	return outbox.SideEffect{}
}

func TestStateMachineTransitionsAndInvalidTransitions(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	eng, err := outbox.New(st, outbox.Config{
		Caps: limits.For(limits.Lean, limits.DiskNormal),
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	// 1. Planned -> Executing -> Confirmed
	se1 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindGitPush,
		Target:         "repo:app",
		OriginKind:     "turn",
		OriginID:       "trn_1",
		ThreadID:       "thr_1",
		InitiatorID:    "mem_alice",
		Payload:        []byte(`{"ref":"refs/heads/feat"}`),
		ManualDispatch: true,
	})
	if se1.State != outbox.StatePlanned || !strings.HasPrefix(se1.ID, "sfx_") {
		t.Fatalf("planned = %+v", se1)
	}

	// Direct Confirm/Fail/MarkUncertain from Planned must be refused.
	if _, err := eng.Confirm(ctx, se1.ID, "ok"); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("Confirm(Planned) err = %v, want ErrInvalidTransition", err)
	}
	if _, err := eng.Fail(ctx, se1.ID, "nope"); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("Fail(Planned) err = %v, want ErrInvalidTransition", err)
	}
	if _, err := eng.MarkUncertain(ctx, se1.ID, "timeout"); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("MarkUncertain(Planned) err = %v, want ErrInvalidTransition", err)
	}

	exec1, err := eng.BeginExecute(ctx, se1.ID)
	if err != nil {
		t.Fatalf("BeginExecute: %v", err)
	}
	if exec1.State != outbox.StateExecuting || exec1.Attempts != 1 {
		t.Fatalf("after BeginExecute = %+v", exec1)
	}

	// ResolveSideEffect on Executing must be refused.
	if _, err := eng.ResolveSideEffect(ctx, se1.ID, outbox.ActionDiscard, "mem_alice", ""); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("ResolveSideEffect(Executing) err = %v, want ErrInvalidTransition", err)
	}

	conf1, err := eng.Confirm(ctx, se1.ID, "pushed abc123")
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if conf1.State != outbox.StateConfirmed || conf1.Result != "pushed abc123" {
		t.Fatalf("after Confirm = %+v", conf1)
	}

	// Confirmed is terminal: no further transitions or resolutions allowed.
	if _, err := eng.BeginExecute(ctx, se1.ID); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("BeginExecute(Confirmed) err = %v, want ErrInvalidTransition", err)
	}
	if _, err := eng.Fail(ctx, se1.ID, "late"); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("Fail(Confirmed) err = %v, want ErrInvalidTransition", err)
	}
	if _, err := eng.ResolveSideEffect(ctx, se1.ID, outbox.ActionRunAgain, "mem_alice", ""); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("ResolveSideEffect(Confirmed) err = %v, want ErrInvalidTransition", err)
	}

	// 2. Planned -> Executing -> Failed (e.g. duplicate store upload) -> CheckAndMarkDone -> Confirmed
	se2 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindStoreUploadAppStore,
		Target:         "asc:app_1:214",
		Payload:        []byte(`{"build":214}`),
		ManualDispatch: true,
	})
	if _, err := eng.BeginExecute(ctx, se2.ID); err != nil {
		t.Fatalf("BeginExecute(se2): %v", err)
	}
	failed2, err := eng.Fail(ctx, se2.ID, "already uploaded")
	if err != nil || failed2.State != outbox.StateFailed {
		t.Fatalf("Fail(se2) = %+v, err=%v", failed2, err)
	}
	res2, err := eng.ResolveSideEffect(ctx, se2.ID, outbox.ActionCheckAndMarkDone, "mem_rm", "build 214 exists in ASC")
	if err != nil {
		t.Fatalf("ResolveSideEffect(Failed, CheckAndMarkDone): %v", err)
	}
	if res2.SideEffect.State != outbox.StateConfirmed || res2.SideEffect.ResolvedBy != "mem_rm" {
		t.Fatalf("resolved se2 = %+v", res2.SideEffect)
	}

	// 3. Planned -> Executing -> Uncertain -> Discard (terminal)
	se3 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindFeishuMessagePost,
		Target:         "chat:oc_1",
		Payload:        []byte(`{"text":"hello"}`),
		ManualDispatch: true,
	})
	if _, err := eng.BeginExecute(ctx, se3.ID); err != nil {
		t.Fatalf("BeginExecute(se3): %v", err)
	}
	unc3, err := eng.MarkUncertain(ctx, se3.ID, "timeout after send")
	if err != nil || unc3.State != outbox.StateUncertain {
		t.Fatalf("MarkUncertain(se3) = %+v, err=%v", unc3, err)
	}
	disc3, err := eng.ResolveSideEffect(ctx, se3.ID, outbox.ActionDiscard, "mem_alice", "no longer needed")
	if err != nil || disc3.SideEffect.State != outbox.StateDiscarded {
		t.Fatalf("ResolveSideEffect(Discard) = %+v, err=%v", disc3, err)
	}
	// Discarded is terminal.
	if _, err := eng.ResolveSideEffect(ctx, se3.ID, outbox.ActionRunAgain, "mem_alice", ""); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("ResolveSideEffect(Discarded) err = %v, want ErrInvalidTransition", err)
	}

	// Proto round-trip checks.
	for _, s := range []outbox.State{
		outbox.StatePlanned, outbox.StateExecuting, outbox.StateConfirmed,
		outbox.StateFailed, outbox.StateUncertain, outbox.StateDiscarded,
	} {
		got, err := outbox.StateFromProto(outbox.StateToProto(s))
		if err != nil || got != s {
			t.Fatalf("State proto roundtrip(%s) = (%s, %v)", s, got, err)
		}
	}
	for _, a := range []outbox.Action{
		outbox.ActionCheckAndMarkDone, outbox.ActionRunAgain, outbox.ActionDiscard,
	} {
		got, err := outbox.ActionFromProto(outbox.ActionToProto(a))
		if err != nil || got != a {
			t.Fatalf("Action proto roundtrip(%s) = (%s, %v)", a, got, err)
		}
	}
}

func TestPlanAtomicRollbackOnCallerTxFailure(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	bs, err := blob.Open(st, blob.Config{Root: filepath.Join(t.TempDir(), "blobs")})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}

	var execCalls atomic.Int32
	reg := outbox.DefaultRegistry()
	if err := reg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			execCalls.Add(1)
			return outbox.ExecResult{Summary: "sent"}, nil
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Registry:  reg,
		BlobStore: bs,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	digest, err := eng.PreparePayload(ctx, []byte(`{"chat":"oc_rb","text":"should roll back"}`))
	if err != nil {
		t.Fatalf("PreparePayload: %v", err)
	}

	// Simulate caller domain failure inside the SAME store.Tx after Plan succeeds.
	var plannedID string
	sentinelErr := errors.New("caller domain write failed")
	txErr := st.Tx(ctx, func(w *store.Writer) error {
		se, err := eng.Plan(ctx, w, outbox.PlanRequest{
			Kind:        outbox.KindFeishuMessagePost,
			Target:      "chat:oc_rb",
			ThreadID:    "thr_rb",
			OriginKind:  "turn",
			OriginID:    "trn_rb",
			PayloadBlob: digest,
		})
		if err != nil {
			return err
		}
		plannedID = se.ID
		return sentinelErr
	})
	if !errors.Is(txErr, sentinelErr) {
		t.Fatalf("Tx err = %v, want %v", txErr, sentinelErr)
	}

	// Wait briefly to confirm AfterCommit NEVER fired and worker pool NEVER ran.
	time.Sleep(50 * time.Millisecond)
	if got := execCalls.Load(); got != 0 {
		t.Fatalf("executor called %d times after rolled-back Tx, want 0", got)
	}
	if _, err := eng.Get(ctx, plannedID); !errors.Is(err, outbox.ErrNotFound) {
		t.Fatalf("rolled-back side_effect %s lookup err = %v, want ErrNotFound", plannedID, err)
	}

	// Verify no side_effect.planned event leaked and blob ref count rolled back to 0.
	var evCount int
	if err := st.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM event WHERE topic = ?`, "thread:thr_rb").Scan(&evCount)
	}); err != nil {
		t.Fatalf("query events: %v", err)
	}
	if evCount != 0 {
		t.Fatalf("event count after rollback = %d, want 0", evCount)
	}
	meta, err := bs.Stat(ctx, digest)
	if err != nil {
		t.Fatalf("blob.Stat: %v", err)
	}
	if meta.Refs != 0 {
		t.Fatalf("blob refs after rollback = %d, want 0", meta.Refs)
	}

	// Now commit the same request cleanly and verify atomic commit + execution + ref count = 1.
	committed := planTx(t, st, eng, outbox.PlanRequest{
		Kind:        outbox.KindFeishuMessagePost,
		Target:      "chat:oc_rb",
		ThreadID:    "thr_rb",
		OriginKind:  "turn",
		OriginID:    "trn_rb",
		PayloadBlob: digest,
	})
	waitForState(t, eng, committed.ID, outbox.StateConfirmed, 2*time.Second)
	if got := execCalls.Load(); got != 1 {
		t.Fatalf("executor called %d times after commit, want 1", got)
	}
	meta, err = bs.Stat(ctx, digest)
	if err != nil {
		t.Fatalf("blob.Stat after commit: %v", err)
	}
	if meta.Refs != 1 {
		t.Fatalf("blob refs after commit = %d, want 1", meta.Refs)
	}
}

func TestPlanDuplicateIdempotencyKey(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	eng, err := outbox.New(st, outbox.Config{
		Caps: limits.For(limits.Lean, limits.DiskNormal),
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	req := outbox.PlanRequest{
		Kind:           outbox.KindFeishuMessagePost,
		Target:         "chat:oc_dup",
		OriginKind:     "turn",
		OriginID:       "trn_dup",
		ThreadID:       "thr_dup",
		Payload:        []byte(`{"text":"idempotent"}`),
		ManualDispatch: true,
	}
	first := planTx(t, st, eng, req)

	// Deterministic key matches DeriveIdempotencyKey.
	wantKey := outbox.DeriveIdempotencyKey(req.Kind, req.Target, req.OriginKind, req.OriginID, req.Payload)
	if first.IdemKey != wantKey {
		t.Fatalf("IdemKey = %q, want %q", first.IdemKey, wantKey)
	}
	if len(first.IdemKey) != 36 {
		t.Fatalf("IdemKey length = %d (%q), want 36-char UUID", len(first.IdemKey), first.IdemKey)
	}

	// Second Plan with identical request returns existing row + ErrDuplicateIdemKey.
	var dup outbox.SideEffect
	err = st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		dup, perr = eng.Plan(ctx, w, req)
		return perr
	})
	if !errors.Is(err, outbox.ErrDuplicateIdemKey) {
		t.Fatalf("duplicate Plan err = %v, want ErrDuplicateIdemKey", err)
	}
	if dup.ID != first.ID {
		t.Fatalf("duplicate returned ID %q, want %q", dup.ID, first.ID)
	}

	got, err := eng.GetByIdemKey(ctx, wantKey)
	if err != nil || got.ID != first.ID {
		t.Fatalf("GetByIdemKey = (%+v, %v), want %s", got, err, first.ID)
	}
}

func TestV5KindsAndIdempotencyKeyPropagation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	reg := outbox.DefaultRegistry()

	v5Cases := []struct {
		kind        outbox.Kind
		target      string
		payload     string
		wantTimeout time.Duration
		wantUpload  bool
	}{
		{
			kind:        outbox.KindStoreUploadTestFlight,
			target:      "asc:app_ios:201",
			payload:     `{"artifact_blob":"aaa","credential_id":"cred_asc","channel":"testflight","build":201}`,
			wantTimeout: outbox.DefaultUploadTimeout,
			wantUpload:  true,
		},
		{
			kind:        outbox.KindStoreUploadAppStore,
			target:      "asc:app_ios:202",
			payload:     `{"artifact_blob":"bbb","credential_id":"cred_asc","channel":"appstore","build":202}`,
			wantTimeout: outbox.DefaultUploadTimeout,
			wantUpload:  true,
		},
		{
			kind:        outbox.KindStoreUploadPlay,
			target:      "play:com.example.app:internal:202",
			payload:     `{"artifact_blob":"ccc","credential_id":"cred_play","track":"internal","version_code":202}`,
			wantTimeout: outbox.DefaultUploadTimeout,
			wantUpload:  true,
		},
		{
			kind:        outbox.KindNotarizeMacOS,
			target:      "notary:com.example.mac:202",
			payload:     `{"artifact_blob":"ddd","credential_id":"cred_notary","build":202}`,
			wantTimeout: outbox.DefaultUploadTimeout,
			wantUpload:  true,
		},
		{
			kind:        outbox.KindDevinfoPROpen,
			target:      "devinfo:CodeByVoid/guild-devinfo:proposal/add-app",
			payload:     `{"branch":"proposal/add-app","title":"Register com.example.app"}`,
			wantTimeout: outbox.DefaultCallTimeout,
			wantUpload:  false,
		},
	}

	var mu sync.Mutex
	seenIdem := make(map[outbox.Kind]string)
	seenPayloads := make(map[outbox.Kind]string)

	for _, tc := range v5Cases {
		spec, ok := reg.Lookup(tc.kind)
		if !ok {
			t.Fatalf("v5 kind %q missing from DefaultRegistry", tc.kind)
		}
		if !spec.SupportsRemoteIdemKey {
			t.Fatalf("v5 kind %q SupportsRemoteIdemKey = false, want true", tc.kind)
		}
		if spec.RetryOn5xxWithIdemKey {
			t.Fatalf("v5 kind %q RetryOn5xxWithIdemKey = true, want false (never auto-replay)", tc.kind)
		}
		if spec.IsUpload != tc.wantUpload {
			t.Fatalf("v5 kind %q IsUpload = %v, want %v", tc.kind, spec.IsUpload, tc.wantUpload)
		}
		if spec.DefaultTimeout != tc.wantTimeout {
			t.Fatalf("v5 kind %q DefaultTimeout = %v, want %v", tc.kind, spec.DefaultTimeout, tc.wantTimeout)
		}

		kind := tc.kind
		if err := reg.RegisterExecutor(kind, outbox.ExecutorFunc(
			func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
				mu.Lock()
				seenIdem[kind] = req.IdempotencyKey
				seenPayloads[kind] = string(req.Payload)
				mu.Unlock()
				return outbox.ExecResult{Summary: "ok:" + string(kind)}, nil
			},
		)); err != nil {
			t.Fatalf("RegisterExecutor(%s): %v", kind, err)
		}
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Standard, limits.DiskNormal),
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	planned := make([]outbox.SideEffect, 0, len(v5Cases))
	for _, tc := range v5Cases {
		se := planTx(t, st, eng, outbox.PlanRequest{
			Kind:       tc.kind,
			Target:     tc.target,
			OriginKind: "build_job",
			OriginID:   "job_rel_1",
			Payload:    []byte(tc.payload),
		})
		planned = append(planned, se)
	}

	for i, tc := range v5Cases {
		got := waitForState(t, eng, planned[i].ID, outbox.StateConfirmed, 3*time.Second)
		if got.Result != "ok:"+string(tc.kind) {
			t.Fatalf("kind %s result = %q", tc.kind, got.Result)
		}
		mu.Lock()
		gotKey := seenIdem[tc.kind]
		gotPayload := seenPayloads[tc.kind]
		mu.Unlock()
		if gotKey == "" || gotKey != planned[i].IdemKey {
			t.Fatalf("kind %s propagated idem key = %q, want %q", tc.kind, gotKey, planned[i].IdemKey)
		}
		if gotPayload != tc.payload {
			t.Fatalf("kind %s payload = %q, want %q", tc.kind, gotPayload, tc.payload)
		}
	}

	// Verify 5xx on a store upload is NEVER auto-retried and immediately transitions to Uncertain.
	var upload5xxCalls atomic.Int32
	if err := reg.RegisterExecutor(outbox.KindStoreUploadAppStore, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			upload5xxCalls.Add(1)
			return outbox.ExecResult{}, &outbox.HTTPStatusError{StatusCode: 502, Body: "bad gateway"}
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}
	if err := reg.RegisterChecker(outbox.KindStoreUploadAppStore, outbox.CheckerFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
			return outbox.CheckResult{Found: true, Summary: "Build 203 found in App Store Connect"}, nil
		},
	)); err != nil {
		t.Fatalf("RegisterChecker: %v", err)
	}

	seUpload := planTx(t, st, eng, outbox.PlanRequest{
		Kind:    outbox.KindStoreUploadAppStore,
		Target:  "asc:app_ios:203",
		Payload: []byte(`{"build":203}`),
	})
	unc := waitForState(t, eng, seUpload.ID, outbox.StateUncertain, 2*time.Second)
	if got := upload5xxCalls.Load(); got != 1 {
		t.Fatalf("store.upload.appstore called %d times on 502, want 1 (never auto-retried)", got)
	}
	if unc.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", unc.Attempts)
	}

	// CheckSideEffect is strictly read-only and never changes state.
	cr, err := eng.CheckSideEffect(ctx, seUpload.ID)
	if err != nil {
		t.Fatalf("CheckSideEffect: %v", err)
	}
	if !cr.Found || !strings.Contains(cr.Summary, "Build 203") {
		t.Fatalf("CheckResult = %+v", cr)
	}
	stillUnc, err := eng.Get(ctx, seUpload.ID)
	if err != nil || stillUnc.State != outbox.StateUncertain {
		t.Fatalf("state changed after CheckSideEffect: %+v (err=%v)", stillUnc, err)
	}
}

func TestErrorClassificationRetriesAndTimeoutUncertain(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	reg := outbox.DefaultRegistry()

	// 1. Proven no-effect errors (DNS, dial, 429) retry up to RetryMax=3 and succeed on attempt 4.
	var retryAttempts atomic.Int32
	if err := reg.RegisterExecutor(outbox.KindGitOpenPR, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			n := retryAttempts.Add(1)
			switch n {
			case 1:
				return outbox.ExecResult{}, &net.DNSError{Err: "no such host", Name: "api.github.com"}
			case 2:
				return outbox.ExecResult{}, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			case 3:
				return outbox.ExecResult{}, &outbox.HTTPStatusError{StatusCode: 429, RetryAfter: 5 * time.Millisecond}
			default:
				return outbox.ExecResult{Summary: "pr #77"}, nil
			}
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	// 2. Feishu message (RetryOn5xxWithIdemKey=true) retries 503 with identical idempotency key.
	var feishuKeys []string
	var feishuMu sync.Mutex
	if err := reg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			feishuMu.Lock()
			feishuKeys = append(feishuKeys, req.IdempotencyKey)
			n := len(feishuKeys)
			feishuMu.Unlock()
			if n == 1 {
				return outbox.ExecResult{}, &outbox.HTTPStatusError{StatusCode: 503, Body: "upstream busy"}
			}
			return outbox.ExecResult{Summary: "om_123"}, nil
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	// 3. HTTP 4xx refusal fails immediately with 0 retries.
	var refusalCalls atomic.Int32
	if err := reg.RegisterExecutor(outbox.KindGitCommentPR, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			refusalCalls.Add(1)
			return outbox.ExecResult{}, &outbox.HTTPStatusError{StatusCode: 422, Body: "validation failed"}
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	// 4. Timeout after send becomes Uncertain immediately with 0 retries.
	var timeoutCalls atomic.Int32
	if err := reg.Register(outbox.KindSpec{
		Kind:           outbox.KindHTTPWebhook,
		DefaultTimeout: 40 * time.Millisecond,
		Executor: outbox.ExecutorFunc(func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			timeoutCalls.Add(1)
			<-ctx.Done()
			return outbox.ExecResult{}, ctx.Err()
		}),
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	mreg := metrics.NewRegistry(metrics.Options{BootID: "boot_1", Profile: "lean"})
	outMetrics, err := outbox.NewRegistryMetrics(mreg)
	if err != nil {
		t.Fatalf("NewRegistryMetrics: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		Registry:      reg,
		Metrics:       outMetrics,
		RetryMax:      3,
		RetryBackoffs: []time.Duration{2 * time.Millisecond, 4 * time.Millisecond, 6 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	// Execute #1: retries 3 times, succeeds on attempt 4.
	sePR := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindGitOpenPR,
		Target:         "repo:app",
		Payload:        []byte(`{"head":"feat/a"}`),
		ManualDispatch: true,
	})
	gotPR, err := eng.Execute(ctx, sePR.ID)
	if err != nil {
		t.Fatalf("Execute(PR): %v", err)
	}
	if gotPR.State != outbox.StateConfirmed || gotPR.Attempts != 4 || gotPR.Result != "pr #77" {
		t.Fatalf("gotPR = %+v", gotPR)
	}

	// Execute #2: Feishu 503 retries once with same idempotency key.
	seMsg := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindFeishuMessagePost,
		Target:         "chat:oc_retry",
		Payload:        []byte(`{"text":"hi"}`),
		ManualDispatch: true,
	})
	gotMsg, err := eng.Execute(ctx, seMsg.ID)
	if err != nil {
		t.Fatalf("Execute(Feishu): %v", err)
	}
	if gotMsg.State != outbox.StateConfirmed || gotMsg.Attempts != 2 {
		t.Fatalf("gotMsg = %+v", gotMsg)
	}
	feishuMu.Lock()
	if len(feishuKeys) != 2 || feishuKeys[0] != seMsg.IdemKey || feishuKeys[1] != seMsg.IdemKey {
		t.Fatalf("feishuKeys = %v, want 2 identical %q", feishuKeys, seMsg.IdemKey)
	}
	feishuMu.Unlock()

	// Execute #3: 422 permanent refusal -> Failed on attempt 1.
	seRefuse := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindGitCommentPR,
		Target:         "repo:app",
		Payload:        []byte(`{"pr":1}`),
		ManualDispatch: true,
	})
	gotRefuse, err := eng.Execute(ctx, seRefuse.ID)
	if err == nil || gotRefuse.State != outbox.StateFailed || gotRefuse.Attempts != 1 || refusalCalls.Load() != 1 {
		t.Fatalf("refusal = (%+v, err=%v, calls=%d)", gotRefuse, err, refusalCalls.Load())
	}

	// Execute #4: timeout after send -> Uncertain on attempt 1 (0 retries).
	seTimeout := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindHTTPWebhook,
		Target:         "hook:erp",
		Payload:        []byte(`{"op":"sync"}`),
		ManualDispatch: true,
	})
	gotTimeout, err := eng.Execute(ctx, seTimeout.ID)
	if err == nil || gotTimeout.State != outbox.StateUncertain || gotTimeout.Attempts != 1 || timeoutCalls.Load() != 1 {
		t.Fatalf("timeout = (%+v, err=%v, calls=%d)", gotTimeout, err, timeoutCalls.Load())
	}

	// Scrape metrics and confirm all C19 series exist.
	var scrape bytes.Buffer
	if err := mreg.WriteText(&scrape); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	text := scrape.String()
	for _, wantMetric := range []string{
		"guild_outbox_intents{",
		"guild_outbox_uncertain_age_seconds ",
		"guild_outbox_retries_total 4", // 3 PR retries + 1 Feishu 503 retry
		"guild_outbox_call_seconds_count ",
	} {
		if !strings.Contains(text, wantMetric) {
			t.Fatalf("metrics output missing %q:\n%s", wantMetric, text)
		}
	}
}

func TestLockFencingTokenCheckedBeforeRemoteCall(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	lm, err := locks.New(st, "boot_locks", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}

	res := locks.BranchResource("repo_1", "main")
	tok1, err := lm.Acquire(ctx, res, locks.Holder{TurnID: "trn_old"})
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	if err := lm.Release(ctx, res, tok1); err != nil {
		t.Fatalf("Release 1: %v", err)
	}
	tok2, err := lm.Acquire(ctx, res, locks.Holder{TurnID: "trn_new"})
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}

	var remoteCalls atomic.Int32
	reg := outbox.DefaultRegistry()
	if err := reg.RegisterExecutor(outbox.KindGitPush, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			remoteCalls.Add(1)
			return outbox.ExecResult{Summary: "pushed"}, nil
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: reg,
		Locks:    lm,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	// Stale fencing token (tok1) must be refused BEFORE touching remote.
	staleSE := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindGitPush,
		Target:         "repo:repo_1",
		Payload:        []byte(`{"branch":"main"}`),
		LockResource:   res,
		FencingToken:   tok1,
		ManualDispatch: true,
	})
	gotStale, err := eng.Execute(ctx, staleSE.ID)
	if !errors.Is(err, locks.ErrStaleFencingToken) {
		t.Fatalf("stale Execute err = %v, want ErrStaleFencingToken", err)
	}
	if gotStale.State != outbox.StateFailed || remoteCalls.Load() != 0 {
		t.Fatalf("stale result = %+v, remoteCalls = %d, want Failed and 0 remote calls", gotStale, remoteCalls.Load())
	}

	// Live fencing token (tok2) passes check and invokes remote once.
	liveSE := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindGitPush,
		Target:         "repo:repo_1",
		OriginID:       "trn_new",
		Payload:        []byte(`{"branch":"main"}`),
		LockResource:   res,
		FencingToken:   tok2,
		ManualDispatch: true,
	})
	gotLive, err := eng.Execute(ctx, liveSE.ID)
	if err != nil || gotLive.State != outbox.StateConfirmed || remoteCalls.Load() != 1 {
		t.Fatalf("live result = (%+v, err=%v, calls=%d)", gotLive, err, remoteCalls.Load())
	}
}

func TestStreamEventDecodeReducerAndAuditChain(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	auditDir := filepath.Join(t.TempDir(), "audit")
	alog, err := audit.Open(st, audit.Options{Dir: auditDir, SegmentFsync: -1})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	defer func() { _ = alog.Close() }()

	reg := outbox.DefaultRegistry()
	if err := reg.RegisterExecutor(outbox.KindGitPush, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			return outbox.ExecResult{Summary: "pushed 9f3c1a2"}, nil
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: reg,
		Audit:    outbox.NewAuditSink(alog),
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	threadID := "thr_01STREAMTEST"
	se1 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindGitPush,
		Target:         "repo:app",
		OriginKind:     "turn",
		OriginID:       "trn_s1",
		ThreadID:       threadID,
		InitiatorID:    "mem_alice",
		Payload:        []byte(`{"branch":"feat/x"}`),
		ManualDispatch: true,
	})
	if _, err := eng.Execute(ctx, se1.ID); err != nil {
		t.Fatalf("Execute se1: %v", err)
	}

	se2 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindGitOpenPR,
		Target:         "repo:app",
		OriginKind:     "turn",
		OriginID:       "trn_s1",
		ThreadID:       threadID,
		InitiatorID:    "mem_alice",
		Payload:        []byte(`{"title":"PR"}`),
		ManualDispatch: true,
	})
	if _, err := eng.BeginExecute(ctx, se2.ID); err != nil {
		t.Fatalf("BeginExecute se2: %v", err)
	}
	if _, err := eng.MarkUncertain(ctx, se2.ID, "timeout"); err != nil {
		t.Fatalf("MarkUncertain se2: %v", err)
	}
	if _, err := eng.ResolveSideEffect(ctx, se2.ID, outbox.ActionCheckAndMarkDone, "mem_alice", "PR exists"); err != nil {
		t.Fatalf("ResolveSideEffect se2: %v", err)
	}

	// Read raw events from SQLite, decode through stream.DecodeCommittedEvent, and reduce via ThreadReducer.
	topic := "thread:" + threadID
	var events []store.CommittedEvent
	if err := st.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `SELECT topic, seq, type, payload, at FROM event WHERE topic = ? ORDER BY seq ASC`, topic)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ce store.CommittedEvent
			if err := rows.Scan(&ce.Topic, &ce.Seq, &ce.Type, &ce.Payload, &ce.At); err != nil {
				return err
			}
			events = append(events, ce)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read events: %v", err)
	}

	wantTypes := []string{
		outbox.EventPlanned,
		outbox.EventConfirmed,
		outbox.EventPlanned,
		outbox.EventUncertain,
		outbox.EventConfirmed,
	}
	if len(events) != len(wantTypes) {
		t.Fatalf("event count = %d, want %d", len(events), len(wantTypes))
	}

	state := reducers.NewThreadState(topic)
	state.HasSnapshot = true
	for i, ce := range events {
		if ce.Type != wantTypes[i] {
			t.Fatalf("event[%d].Type = %q, want %q", i, ce.Type, wantTypes[i])
		}
		wireEv := stream.DecodeCommittedEvent(topic, ce)
		if wireEv.Payload == nil {
			t.Fatalf("event[%d] (%s) decoded with nil Payload", i, ce.Type)
		}
		state = reducers.ReduceThread(state, &v1.ServerFrame{
			Frame: &v1.ServerFrame_Event{Event: wireEv},
		})
	}
	if len(state.SideEffects) != 2 {
		t.Fatalf("reduced SideEffects len = %d, want 2", len(state.SideEffects))
	}
	if state.SideEffects[0].ID != se1.ID || state.SideEffects[0].State != "SIDE_EFFECT_STATE_CONFIRMED" || state.SideEffects[0].Result != "pushed 9f3c1a2" {
		t.Fatalf("reduced se1 = %+v", state.SideEffects[0])
	}
	if state.SideEffects[1].ID != se2.ID || state.SideEffects[1].State != "SIDE_EFFECT_STATE_CONFIRMED" || state.SideEffects[1].ResolvedBy != "mem_alice" {
		t.Fatalf("reduced se2 = %+v", state.SideEffects[1])
	}

	// Verify audit hash chain integrity (SQLite + daily JSONL segments).
	if err := alog.Sync(); err != nil {
		t.Fatalf("audit.Sync: %v", err)
	}
	vr, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{AuditDir: auditDir, RequireSegments: true})
	if err != nil {
		t.Fatalf("audit.VerifyFull: %v", err)
	}
	if !vr.OK || vr.Checked != 3 {
		t.Fatalf("audit verify = %+v, want OK with 3 records (confirmed, uncertain, resolved)", vr)
	}

	// Verify List and ListOpenForThread queries.
	all, err := eng.List(ctx, outbox.ListFilter{ThreadID: threadID})
	if err != nil || len(all) != 2 {
		t.Fatalf("List(thread) = (%d, %v), want 2", len(all), err)
	}
	open, err := eng.ListOpenForThread(ctx, threadID)
	if err != nil || len(open) != 0 {
		t.Fatalf("ListOpenForThread = (%+v, %v), want 0 open", open, err)
	}
}

func TestBlobStoreRunAgainAddsRefAndPreservesPayload(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	bs, err := blob.Open(st, blob.Config{Root: filepath.Join(t.TempDir(), "blobs")})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}

	rawPayload := []byte(`{"artifact":"release.ipa","build":404}`)
	var received []string
	var mu sync.Mutex
	reg := outbox.DefaultRegistry()
	if err := reg.RegisterExecutor(outbox.KindStoreUploadTestFlight, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			mu.Lock()
			received = append(received, string(req.Payload))
			mu.Unlock()
			return outbox.ExecResult{Summary: "uploaded"}, nil
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Registry:  reg,
		BlobStore: bs,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	digest, err := eng.PreparePayload(ctx, rawPayload)
	if err != nil {
		t.Fatalf("PreparePayload: %v", err)
	}
	se := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindStoreUploadTestFlight,
		Target:         "asc:app_ios:404",
		PayloadBlob:    digest,
		ManualDispatch: true,
	})
	if _, err := eng.BeginExecute(ctx, se.ID); err != nil {
		t.Fatalf("BeginExecute: %v", err)
	}
	if _, err := eng.MarkUncertain(ctx, se.ID, "network dropped"); err != nil {
		t.Fatalf("MarkUncertain: %v", err)
	}

	res, err := eng.ResolveSideEffect(ctx, se.ID, outbox.ActionRunAgain, "mem_rm", "confirmed absent in ASC")
	if err != nil {
		t.Fatalf("ResolveSideEffect(RunAgain): %v", err)
	}
	if res.Retry == nil || res.Retry.RetryOf != se.ID || res.Retry.IdemKey == se.IdemKey {
		t.Fatalf("RunAgain retry = %+v", res.Retry)
	}
	meta, err := bs.Stat(ctx, digest)
	if err != nil || meta.Refs != 2 {
		t.Fatalf("blob refs after RunAgain = %d (err=%v), want 2", meta.Refs, err)
	}

	got, err := eng.Execute(ctx, res.Retry.ID)
	if err != nil || got.State != outbox.StateConfirmed {
		t.Fatalf("Execute(retry) = (%+v, %v)", got, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("received len = %d, want 1", len(received))
	}
	var gotJSON, wantJSON map[string]any
	if err := json.Unmarshal([]byte(received[0]), &gotJSON); err != nil {
		t.Fatalf("unmarshal received: %v", err)
	}
	_ = json.Unmarshal(rawPayload, &wantJSON)
	if gotJSON["artifact"] != wantJSON["artifact"] || gotJSON["build"] != wantJSON["build"] {
		t.Fatalf("payload mismatch: got %v, want %v", gotJSON, wantJSON)
	}
}

func TestEdgeCasesExhaustedRetriesCustomKindBinaryPayloadAndFilters(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	reg := outbox.DefaultRegistry()

	// Custom kind with binary payload round-trip.
	customKind := outbox.Kind("custom.binary_sync")
	var gotBinary []byte
	if err := reg.Register(outbox.KindSpec{
		Kind:                  customKind,
		SupportsRemoteIdemKey: true,
		Executor: outbox.ExecutorFunc(func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			gotBinary = append([]byte(nil), req.Payload...)
			return outbox.ExecResult{Summary: "binary-ok"}, nil
		}),
	}); err != nil {
		t.Fatalf("Register custom: %v", err)
	}

	// Exhausted proven-no-effect (TLS handshake) -> Failed.
	var tlsCalls atomic.Int32
	if err := reg.RegisterExecutor(outbox.KindGitPush, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			tlsCalls.Add(1)
			return outbox.ExecResult{}, outbox.ErrTLSHandshake
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor(git.push): %v", err)
	}

	// Exhausted 5xx on Feishu (RetryOn5xxWithIdemKey=true) -> Uncertain.
	var f5xxCalls atomic.Int32
	if err := reg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			f5xxCalls.Add(1)
			return outbox.ExecResult{}, &outbox.HTTPStatusError{StatusCode: 500, Body: "internal"}
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor(feishu): %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		Registry:      reg,
		RetryMax:      2,
		RetryBackoffs: []time.Duration{time.Millisecond, time.Millisecond},
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	// Unknown kind rejected at Plan.
	err = st.Tx(ctx, func(w *store.Writer) error {
		_, perr := eng.Plan(ctx, w, outbox.PlanRequest{
			Kind:   outbox.Kind("no.such.kind"),
			Target: "x",
		})
		return perr
	})
	if !errors.Is(err, outbox.ErrUnknownKind) {
		t.Fatalf("unknown kind err = %v, want ErrUnknownKind", err)
	}

	// Exhausted TLS handshake retries (1 + 2 = 3 attempts) -> Failed.
	seTLS := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindGitPush,
		Target:         "repo:tls",
		OriginKind:     "turn",
		OriginID:       "trn_edge",
		Payload:        []byte(`{"ref":"main"}`),
		ManualDispatch: true,
	})
	gotTLS, err := eng.Execute(ctx, seTLS.ID)
	if err == nil || gotTLS.State != outbox.StateFailed || gotTLS.Attempts != 3 || tlsCalls.Load() != 3 {
		t.Fatalf("exhausted TLS = (%+v, err=%v, calls=%d), want Failed/3", gotTLS, err, tlsCalls.Load())
	}

	// Exhausted Feishu 500 retries (1 + 2 = 3 attempts) -> Uncertain.
	se500 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           outbox.KindFeishuMessagePost,
		Target:         "chat:oc_500",
		OriginKind:     "turn",
		OriginID:       "trn_edge",
		Payload:        []byte(`{"text":"retry me"}`),
		ManualDispatch: true,
	})
	got500, err := eng.Execute(ctx, se500.ID)
	if err == nil || got500.State != outbox.StateUncertain || got500.Attempts != 3 || f5xxCalls.Load() != 3 {
		t.Fatalf("exhausted 500 = (%+v, err=%v, calls=%d), want Uncertain/3", got500, err, f5xxCalls.Load())
	}

	// ManualDispatch + explicit Enqueue + non-JSON binary payload round-trip.
	rawBin := []byte{0x00, 0x01, 0xff, 'g', 'h'}
	seBin := planTx(t, st, eng, outbox.PlanRequest{
		Kind:           customKind,
		Target:         "bin:1",
		OriginKind:     "automation",
		OriginID:       "aut_1",
		Payload:        rawBin,
		ManualDispatch: true,
	})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	if err := eng.Enqueue(ctx, seBin.ID); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForState(t, eng, seBin.ID, outbox.StateConfirmed, 2*time.Second)
	if !bytes.Equal(gotBinary, rawBin) {
		t.Fatalf("binary payload = %x, want %x", gotBinary, rawBin)
	}
	// Enqueue on already Confirmed must fail with ErrInvalidTransition.
	if err := eng.Enqueue(ctx, seBin.ID); !errors.Is(err, outbox.ErrInvalidTransition) {
		t.Fatalf("Enqueue(Confirmed) err = %v, want ErrInvalidTransition", err)
	}

	// List filters.
	filtered, err := eng.List(ctx, outbox.ListFilter{
		OriginKind: "turn",
		OriginID:   "trn_edge",
		States:     []outbox.State{outbox.StateUncertain},
		Kinds:      []outbox.Kind{outbox.KindFeishuMessagePost},
		Limit:      10,
	})
	if err != nil || len(filtered) != 1 || filtered[0].ID != se500.ID {
		t.Fatalf("filtered List = (%+v, %v), want [%s]", filtered, err, se500.ID)
	}
}
