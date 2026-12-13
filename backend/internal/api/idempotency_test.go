package api_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(dir, "guild.db"),
		BackupDir: filepath.Join(dir, "backups"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func rawConnectPost(t *testing.T, url, token, contentType string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Connect-Protocol-Version", "1")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return resp.StatusCode, resp.Header, out
}

func TestIdempotencyIdenticalBytesMismatchExpiryAndConcurrency(t *testing.T) {
	st := openTestStore(t)
	clk := newFakeClock(time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC))

	var calls atomic.Int64
	srv, err := api.NewServer(api.Config{
		Profile:        limits.Lean,
		IdempotencyTTL: 24 * time.Hour,
	}, api.Deps{
		Store: st,
		Tokens: &staticVerifier{
			sessions: map[string]identity.Session{
				"tok-alice": {MemberID: "mem_alice", DeviceID: "dev_a", ClientKind: identity.ClientKindMacOS},
				"tok-bob":   {MemberID: "mem_bob", DeviceID: "dev_b", ClientKind: identity.ClientKindMacOS},
			},
		},
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterThreadServiceHandler(cs, &stubThreadHandler{
			onCreate: func(_ context.Context, req *v1.CreateThreadRequest) (*v1.CreateThreadResponse, error) {
				n := calls.Add(1)
				return &v1.CreateThreadResponse{
					Thread: &v1.Thread{
						Id:         fmt.Sprintf("thr_%04d", n),
						Title:      req.GetTitle(),
						Visibility: req.GetVisibility(),
						CreatedAt:  clk.Now().UnixMilli(),
					},
				}, nil
			},
		})
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	endpoint := ts.URL + "/rpc" + guildhallv1connect.ThreadServiceCreateThreadProcedure

	// 1. Binary protobuf: two calls with same idempotency_key return byte-for-byte identical response,
	//    and handler executes only once.
	reqMsg := &v1.CreateThreadRequest{
		IdempotencyKey: "idem-proto-1",
		Title:          "Design review",
		Visibility:     v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
	}
	protoBody, err := proto.Marshal(reqMsg)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	status1, _, resp1 := rawConnectPost(t, endpoint, "tok-alice", "application/proto", protoBody)
	if status1 != http.StatusOK {
		t.Fatalf("call 1 status = %d, body = %s", status1, string(resp1))
	}
	clk.Advance(time.Minute) // timestamp would differ if handler re-ran!
	status2, _, resp2 := rawConnectPost(t, endpoint, "tok-alice", "application/proto", protoBody)
	if status2 != http.StatusOK {
		t.Fatalf("call 2 status = %d, body = %s", status2, string(resp2))
	}
	if !bytes.Equal(resp1, resp2) {
		t.Fatalf("idempotent proto replay bytes differ:\n  1: %x\n  2: %x", resp1, resp2)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler executed %d times, want 1", calls.Load())
	}

	// 2. JSON codec: same idempotency_key returns byte-for-byte identical JSON response (handler runs once).
	jsonReq := &v1.CreateThreadRequest{
		IdempotencyKey: "idem-json-1",
		Title:          "JSON thread",
		Visibility:     v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
	}
	jsonBody, err := protojson.Marshal(jsonReq)
	if err != nil {
		t.Fatalf("protojson.Marshal: %v", err)
	}
	stJ1, _, rawJ1 := rawConnectPost(t, endpoint, "tok-alice", "application/json", jsonBody)
	if stJ1 != http.StatusOK {
		t.Fatalf("json call 1 status = %d body=%s", stJ1, string(rawJ1))
	}
	stJ2, _, rawJ2 := rawConnectPost(t, endpoint, "tok-alice", "application/json", jsonBody)
	if stJ2 != http.StatusOK {
		t.Fatalf("json call 2 status = %d body=%s", stJ2, string(rawJ2))
	}
	if !bytes.Equal(rawJ1, rawJ2) {
		t.Fatalf("idempotent JSON replay bytes differ:\n  1: %s\n  2: %s", rawJ1, rawJ2)
	}
	if calls.Load() != 2 {
		t.Fatalf("handler executed %d times, want 2", calls.Load())
	}

	// 3. Mismatched payload with same idempotency_key fails cleanly with invalid_argument and never runs handler.
	client := guildhallv1connect.NewThreadServiceClient(
		connect.NewClient(connecthttp.NewTransport(ts.Client(), ts.URL+"/rpc")),
	)
	ctxMismatch, infoMismatch := connect.NewClientContext(context.Background())
	infoMismatch.RequestHeader().Set("Authorization", "Bearer tok-alice")
	_, err = client.CreateThread(ctxMismatch, &v1.CreateThreadRequest{
		IdempotencyKey: "idem-proto-1",
		Title:          "DIFFERENT TITLE",
		Visibility:     v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
	})
	if err == nil || connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("mismatched payload err = %v, want invalid_argument", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("handler ran on mismatched idempotency payload: calls=%d", calls.Load())
	}

	// 4. Different member with the same idempotency_key executes independently (member-scoped).
	ctxBob, infoBob := connect.NewClientContext(context.Background())
	infoBob.RequestHeader().Set("Authorization", "Bearer tok-bob")
	bobResp, err := client.CreateThread(ctxBob, reqMsg)
	if err != nil {
		t.Fatalf("Bob same idempotency_key failed: %v", err)
	}
	if bobResp.GetThread().GetId() == "thr_0001" || calls.Load() != 3 {
		t.Fatalf("Bob collided with Alice's idempotency key: resp=%+v calls=%d", bobResp, calls.Load())
	}

	// 5. Concurrent duplicate requests serialize via singleflight and execute handler strictly once.
	const workers = 12
	var wg sync.WaitGroup
	results := make([]string, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, info := connect.NewClientContext(context.Background())
			info.RequestHeader().Set("Authorization", "Bearer tok-alice")
			r, rerr := client.CreateThread(ctx, &v1.CreateThreadRequest{
				IdempotencyKey: "idem-concurrent-1",
				Title:          "Concurrent",
				Visibility:     v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
			})
			errs[idx] = rerr
			if r != nil {
				results[idx] = r.GetThread().GetId()
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent worker %d failed: %v", i, errs[i])
		}
		if results[i] != results[0] || results[0] == "" {
			t.Fatalf("concurrent worker %d got id %q, want %q", i, results[i], results[0])
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("concurrent duplicate calls ran handler %d total times, want 4", calls.Load())
	}

	// 6. Expiry (> 24 h): advancing clock past 24 h allows re-execution and updates stored response.
	clk.Advance(24*time.Hour + time.Second)
	statusExp, _, respExp := rawConnectPost(t, endpoint, "tok-alice", "application/proto", protoBody)
	if statusExp != http.StatusOK {
		t.Fatalf("expired replay status = %d", statusExp)
	}
	if bytes.Equal(respExp, resp1) {
		t.Fatalf("expected new response after 24 h expiry, got identical old bytes")
	}
	if calls.Load() != 5 {
		t.Fatalf("expected handler re-execution after 24 h expiry: calls=%d, want 5", calls.Load())
	}

	// 7. PruneExpired deletes expired entries while keeping the freshly re-executed entry.
	deleted, err := srv.IdempotencyStore().PruneExpired(context.Background())
	if err != nil {
		t.Fatalf("PruneExpired: %v", err)
	}
	if deleted != 3 { // idem-json-1, bob's idem-proto-1, idem-concurrent-1 were all > 24 h old; alice's refreshed idem-proto-1 survives
		t.Fatalf("PruneExpired deleted %d rows, want 3", deleted)
	}
}

func TestIdempotencyTransactionalOptInAndFailureNotCached(t *testing.T) {
	st := openTestStore(t)
	clk := newFakeClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))

	var calls atomic.Int64
	shouldFail := true

	srv, err := api.NewServer(api.Config{Profile: limits.Lean}, api.Deps{
		Store: st,
		Tokens: &staticVerifier{
			sessions: map[string]identity.Session{
				"tok-a": {MemberID: "mem_a", DeviceID: "dev_a", ClientKind: identity.ClientKindMacOS},
			},
		},
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterThreadServiceHandler(cs, &stubThreadHandler{
			onCreate: func(ctx context.Context, req *v1.CreateThreadRequest) (*v1.CreateThreadResponse, error) {
				n := calls.Add(1)
				if shouldFail {
					return nil, api.ErrStoreBusy(500 * time.Millisecond)
				}
				resp := &v1.CreateThreadResponse{
					Thread: &v1.Thread{Id: fmt.Sprintf("thr_tx_%d", n), Title: req.GetTitle()},
				}
				if h, ok := api.IdempotencyFromContext(ctx); ok {
					if err := st.Tx(ctx, func(w *store.Writer) error {
						return h.SaveTx(ctx, w, resp)
					}); err != nil {
						return nil, err
					}
				}
				return resp, nil
			},
		})
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	client := guildhallv1connect.NewThreadServiceClient(
		connect.NewClient(connecthttp.NewTransport(ts.Client(), ts.URL+"/rpc")),
	)

	req := &v1.CreateThreadRequest{IdempotencyKey: "idem-tx-1", Title: "Atomic"}

	// First attempt fails transiently -> must NOT be cached.
	ctx1, info1 := connect.NewClientContext(context.Background())
	info1.RequestHeader().Set("Authorization", "Bearer tok-a")
	if _, err := client.CreateThread(ctx1, req); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("attempt 1 err = %v, want unavailable/store_busy", err)
	}

	// Second attempt succeeds and commits idempotency via SaveTx.
	shouldFail = false
	ctx2, info2 := connect.NewClientContext(context.Background())
	info2.RequestHeader().Set("Authorization", "Bearer tok-a")
	r2, err := client.CreateThread(ctx2, req)
	if err != nil {
		t.Fatalf("attempt 2 failed: %v", err)
	}

	// Third attempt hits the SaveTx-committed row without running handler again.
	ctx3, info3 := connect.NewClientContext(context.Background())
	info3.RequestHeader().Set("Authorization", "Bearer tok-a")
	r3, err := client.CreateThread(ctx3, req)
	if err != nil {
		t.Fatalf("attempt 3 failed: %v", err)
	}
	if r2.GetThread().GetId() != r3.GetThread().GetId() || calls.Load() != 2 {
		t.Fatalf("expected SaveTx replay: r2=%q r3=%q calls=%d", r2.GetThread().GetId(), r3.GetThread().GetId(), calls.Load())
	}
}

func TestIdempotencyStartPrunerStopsCleanly(t *testing.T) {
	st := openTestStore(t)
	clk := newFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	idem, err := api.NewIdempotencyStore(st, api.IdempotencyConfig{
		TTL: time.Hour,
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("NewIdempotencyStore: %v", err)
	}

	reqHash, _ := api.HashProtoRequest(&v1.LogoutRequest{IdempotencyKey: "k-old"})
	if err := idem.Save(context.Background(), "mem_1", guildhallv1connect.AuthServiceLogoutProcedure, "k-old", reqHash, &v1.LogoutResponse{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	clk.Advance(2 * time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		idem.StartPruner(ctx, 10*time.Millisecond, func(err error) {
			t.Errorf("StartPruner unexpected error: %v", err)
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var count int
		_ = st.Read(context.Background(), func(rd *store.Reader) error {
			return rd.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM idempotency`).Scan(&count)
		})
		if count == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	var remaining int
	if err := st.Read(context.Background(), func(rd *store.Reader) error {
		return rd.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM idempotency`).Scan(&remaining)
	}); err != nil {
		t.Fatalf("count idempotency: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("StartPruner left %d expired rows, want 0", remaining)
	}
}
