package api_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type stubThreadHandler struct {
	guildhallv1connect.UnimplementedThreadServiceHandler
	onSend   func(ctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error)
	onCreate func(ctx context.Context, req *v1.CreateThreadRequest) (*v1.CreateThreadResponse, error)
	onGet    func(ctx context.Context, req *v1.GetThreadRequest) (*v1.GetThreadResponse, error)
}

func (h *stubThreadHandler) SendMessage(ctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	if h.onSend != nil {
		return h.onSend(ctx, req)
	}
	return &v1.SendMessageResponse{Message: &v1.Message{Id: "msg_1", ThreadId: req.GetThread(), Text: req.GetText()}}, nil
}

func (h *stubThreadHandler) CreateThread(ctx context.Context, req *v1.CreateThreadRequest) (*v1.CreateThreadResponse, error) {
	if h.onCreate != nil {
		return h.onCreate(ctx, req)
	}
	return &v1.CreateThreadResponse{Thread: &v1.Thread{Id: "thr_1", Title: req.GetTitle()}}, nil
}

func (h *stubThreadHandler) GetThread(ctx context.Context, req *v1.GetThreadRequest) (*v1.GetThreadResponse, error) {
	if h.onGet != nil {
		return h.onGet(ctx, req)
	}
	return &v1.GetThreadResponse{Thread: &v1.Thread{Id: req.GetThreadId()}}, nil
}

type stubSearchHandler struct {
	guildhallv1connect.UnimplementedSearchServiceHandler
	onSearch func(ctx context.Context, req *v1.SearchRequest) (*v1.SearchResponse, error)
}

func (h *stubSearchHandler) Search(ctx context.Context, req *v1.SearchRequest) (*v1.SearchResponse, error) {
	if h.onSearch != nil {
		return h.onSearch(ctx, req)
	}
	return &v1.SearchResponse{}, nil
}

type staticVerifier struct {
	sessions map[string]identity.Session
	errs     map[string]error
}

func (v *staticVerifier) VerifyAccessToken(_ context.Context, raw string) (identity.Session, error) {
	if err, ok := v.errs[raw]; ok {
		return identity.Session{}, err
	}
	if s, ok := v.sessions[raw]; ok {
		return s, nil
	}
	return identity.Session{}, identity.ErrTokenExpired
}

func TestRateLimit61stRPCAnd11thThreadMessage(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	verifier := &staticVerifier{
		sessions: map[string]identity.Session{
			"tok-alice": {MemberID: "mem_alice", DeviceID: "dev_a", ClientKind: identity.ClientKindMacOS},
			"tok-bob":   {MemberID: "mem_bob", DeviceID: "dev_b", ClientKind: identity.ClientKindMacOS},
		},
	}

	srv, err := api.NewServer(api.Config{Profile: limits.Lean}, api.Deps{
		Tokens: verifier,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterThreadServiceHandler(cs, &stubThreadHandler{})
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	client := guildhallv1connect.NewThreadServiceClient(
		connect.NewClient(connecthttp.NewTransport(ts.Client(), ts.URL+"/rpc")),
	)

	// 1. 60 RPCs in 10 s for Alice must all succeed; 61st must fail with resource_exhausted/rate_limit + Retry-After.
	for i := 1; i <= 60; i++ {
		ctx, info := connect.NewClientContext(context.Background())
		info.RequestHeader().Set("Authorization", "Bearer tok-alice")
		if _, err := client.GetThread(ctx, &v1.GetThreadRequest{ThreadId: "thr_1"}); err != nil {
			t.Fatalf("call %d/60 failed unexpectedly: %v", i, err)
		}
		clk.Advance(50 * time.Millisecond) // 3 s total elapsed across 60 calls
	}

	ctx61, info61 := connect.NewClientContext(context.Background())
	info61.RequestHeader().Set("Authorization", "Bearer tok-alice")
	_, err = client.GetThread(ctx61, &v1.GetThreadRequest{ThreadId: "thr_1"})
	if err == nil {
		t.Fatalf("61st call succeeded, want resource_exhausted/rate_limit")
	}
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("61st call code = %v, want resource_exhausted", connect.CodeOf(err))
	}
	det, ok := api.ExtractErrorDetail(err)
	if !ok || det.GetReason() != api.ReasonRateLimit || det.GetRetryAfterMs() <= 0 {
		t.Fatalf("61st call detail = %+v, want rate_limit with retry_after_ms > 0", det)
	}
	if retryHdr := info61.ResponseHeader().Get(api.HeaderRetryAfter); retryHdr == "" {
		t.Fatalf("61st call missing Retry-After response header")
	}

	// Bob is unaffected by Alice's member rate limit.
	ctxBob, infoBob := connect.NewClientContext(context.Background())
	infoBob.RequestHeader().Set("Authorization", "Bearer tok-bob")
	if _, err := client.GetThread(ctxBob, &v1.GetThreadRequest{ThreadId: "thr_1"}); err != nil {
		t.Fatalf("Bob call failed while Alice rate-limited: %v", err)
	}

	// Advancing clock past the 10 s window unblocks Alice.
	clk.Advance(10 * time.Second)
	ctxAfter, infoAfter := connect.NewClientContext(context.Background())
	infoAfter.RequestHeader().Set("Authorization", "Bearer tok-alice")
	if _, err := client.GetThread(ctxAfter, &v1.GetThreadRequest{ThreadId: "thr_1"}); err != nil {
		t.Fatalf("call after 10 s window failed: %v", err)
	}

	// 2. 10 SendMessage (mix of QUEUE and STEER) in 10 s on thr_hot succeed; 11th gets rate_limit + Retry-After.
	for i := 1; i <= 10; i++ {
		mode := v1.MessageMode_MESSAGE_MODE_QUEUE
		if i%2 == 0 {
			mode = v1.MessageMode_MESSAGE_MODE_STEER
		}
		ctx, info := connect.NewClientContext(context.Background())
		info.RequestHeader().Set("Authorization", "Bearer tok-bob")
		if _, err := client.SendMessage(ctx, &v1.SendMessageRequest{
			Thread:      "thr_hot",
			ClientMsgId: "cm",
			Text:        "hello",
			Mode:        mode,
		}); err != nil {
			t.Fatalf("SendMessage %d/10 failed: %v", i, err)
		}
	}

	ctx11, info11 := connect.NewClientContext(context.Background())
	info11.RequestHeader().Set("Authorization", "Bearer tok-bob")
	_, err = client.SendMessage(ctx11, &v1.SendMessageRequest{
		Thread:      "thr_hot",
		ClientMsgId: "cm11",
		Text:        "11th message",
		Mode:        v1.MessageMode_MESSAGE_MODE_STEER,
	})
	if err == nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("11th message: err=%v, want resource_exhausted/rate_limit", err)
	}
	det11, ok := api.ExtractErrorDetail(err)
	if !ok || det11.GetReason() != api.ReasonRateLimit || det11.GetRetryAfterMs() <= 0 {
		t.Fatalf("11th message detail = %+v", det11)
	}
	if info11.ResponseHeader().Get(api.HeaderRetryAfter) == "" {
		t.Fatalf("11th message missing Retry-After header")
	}

	// Sending to a different thread thr_other from Bob still succeeds.
	ctxOther, infoOther := connect.NewClientContext(context.Background())
	infoOther.RequestHeader().Set("Authorization", "Bearer tok-bob")
	if _, err := client.SendMessage(ctxOther, &v1.SendMessageRequest{
		Thread: "thr_other",
		Text:   "other thread",
	}); err != nil {
		t.Fatalf("message to different thread failed: %v", err)
	}
}

func TestRateLimiterHeavySemaphoreAndIdleEviction(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

	// Idle eviction after 15 minutes.
	rl := api.NewRateLimiter(api.RateLimitConfig{Now: clk.Now})
	for i := 0; i < 6; i++ {
		if ok, _ := rl.AllowWallSnapshot("wall_1"); !ok {
			t.Fatalf("wall snapshot %d unexpectedly rejected", i+1)
		}
	}
	if ok, retry := rl.AllowWallSnapshot("wall_1"); ok || retry <= 0 {
		t.Fatalf("7th wall snapshot in 1 min should fail with retry > 0")
	}
	clk.Advance(16 * time.Minute)
	if evicted := rl.EvictIdle(); evicted == 0 {
		t.Fatalf("expected idle wall bucket to be evicted after 16m")
	}
	if ok, _ := rl.AllowWallSnapshot("wall_1"); !ok {
		t.Fatalf("wall snapshot after eviction should succeed")
	}

	// Heavy-query semaphore (lean = 2 slots, short wait timeout for fast test).
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	srv, err := api.NewServer(api.Config{
		Profile:          limits.Lean, // HeavyInflight = 2
		HeavyWaitTimeout: 80 * time.Millisecond,
	}, api.Deps{
		Tokens: &staticVerifier{
			sessions: map[string]identity.Session{
				"tok-a": {MemberID: "mem_a", DeviceID: "dev_a", ClientKind: identity.ClientKindMacOS},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterSearchServiceHandler(cs, &stubSearchHandler{
			onSearch: func(ctx context.Context, _ *v1.SearchRequest) (*v1.SearchResponse, error) {
				entered <- struct{}{}
				select {
				case <-release:
					return &v1.SearchResponse{}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		})
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	searchClient := guildhallv1connect.NewSearchServiceClient(
		connect.NewClient(connecthttp.NewTransport(ts.Client(), ts.URL+"/rpc")),
	)

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, info := connect.NewClientContext(context.Background())
			info.RequestHeader().Set("Authorization", "Bearer tok-a")
			_, _ = searchClient.Search(ctx, &v1.SearchRequest{Query: "q"})
		}()
	}
	<-entered
	<-entered

	// 3rd concurrent heavy query must wait ~80ms and fail with resource_exhausted/rate_limit.
	ctx3, info3 := connect.NewClientContext(context.Background())
	info3.RequestHeader().Set("Authorization", "Bearer tok-a")
	_, err = searchClient.Search(ctx3, &v1.SearchRequest{Query: "q3"})
	close(release)
	wg.Wait()

	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeResourceExhausted {
		t.Fatalf("3rd heavy query err = %v, want resource_exhausted/rate_limit", err)
	}
	if det, ok := api.ExtractErrorDetail(ce); !ok || det.GetReason() != api.ReasonRateLimit {
		t.Fatalf("3rd heavy query detail = %+v", det)
	}
	if info3.ResponseHeader().Get(api.HeaderRetryAfter) == "" {
		t.Fatalf("expected Retry-After on heavy query exhaustion")
	}
}
