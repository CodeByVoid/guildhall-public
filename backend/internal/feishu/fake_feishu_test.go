package feishu_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type fakeApprovalInstance struct {
	InstanceCode    string
	ApprovalCode    string
	RequesterOpenID string
	ApproverIDs     []string
	Category        string
	Title           string
	Summary         string
	Form            string
	UUID            string
	Status          string
	ApproverOpenID  string
	Comment         string
	EndTimeMs       int64
}

type wsAckRecord struct {
	Type     string         `json:"type"`
	EventID  string         `json:"event_id"`
	Status   int            `json:"status"`
	Response map[string]any `json:"response"`
}

type faultRule struct {
	status     int
	remaining  int
	retryAfter string
	feishuCode int
}

// feishuTestServer wraps testkit.FakeFeishu inside a loopback HTTP+WebSocket test server so all
// WP-110 tests exercise the real WP-024 FakeFeishu IM/Contacts/OAuth/Callback endpoints plus
// Approval v4, WebSocket long-connection event push, and transient 429/5xx fault injection.
type feishuTestServer struct {
	t     *testing.T
	base  *testkit.FakeFeishu
	clock *testkit.FakeClock
	srv   *httptest.Server
	proxy *httputil.ReverseProxy

	mu           sync.Mutex
	approvals    map[string]*fakeApprovalInstance
	approvalUUID map[string]string
	faults       map[string]*faultRule
	wsConn       *websocket.Conn
	wsConnsCount int
	wsOut        chan []byte
	wsAcks       chan wsAckRecord
	seq          atomic.Int64
}

func newFeishuTestServer(t *testing.T, clock *testkit.FakeClock) *feishuTestServer {
	t.Helper()
	if clock == nil {
		clock = testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	}
	base := testkit.NewFakeFeishu("cli_test_guildhall", "sec_test_guildhall", clock.Now)
	targetURL, err := url.Parse(base.URL())
	if err != nil {
		t.Fatalf("parse FakeFeishu URL: %v", err)
	}
	s := &feishuTestServer{
		t:            t,
		base:         base,
		clock:        clock,
		proxy:        httputil.NewSingleHostReverseProxy(targetURL),
		approvals:    make(map[string]*fakeApprovalInstance),
		approvalUUID: make(map[string]string),
		faults:       make(map[string]*faultRule),
		wsOut:        make(chan []byte, 64),
		wsAcks:       make(chan wsAckRecord, 64),
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(func() {
		s.DropWS()
		s.srv.Close()
		s.base.Close()
	})
	return s
}

func (s *feishuTestServer) URL() string { return s.srv.URL }

func (s *feishuTestServer) WSURL() string {
	return "ws" + strings.TrimPrefix(s.srv.URL, "http") + "/ws/v2"
}

func (s *feishuTestServer) InjectFault(pathPrefix string, status, count int, retryAfter string) {
	s.mu.Lock()
	s.faults[pathPrefix] = &faultRule{status: status, remaining: count, retryAfter: retryAfter}
	s.mu.Unlock()
}

func (s *feishuTestServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if s.maybeInjectFault(w, r.URL.Path) {
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/callback/ws/endpoint":
		s.handleWSEndpoint(w, r)
	case r.URL.Path == "/ws/v2":
		s.handleWS(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/open-apis/approval/v4/instances":
		s.handleCreateApproval(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/open-apis/approval/v4/instances/"):
		s.handleGetApproval(w, r)
	default:
		s.proxy.ServeHTTP(w, r)
	}
}

func (s *feishuTestServer) maybeInjectFault(w http.ResponseWriter, path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for prefix, rule := range s.faults {
		if rule.remaining > 0 && strings.HasPrefix(path, prefix) {
			rule.remaining--
			if rule.retryAfter != "" {
				w.Header().Set("Retry-After", rule.retryAfter)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rule.status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": rule.feishuCode,
				"msg":  fmt.Sprintf("simulated HTTP %d", rule.status),
			})
			return true
		}
	}
	return false
}

func (s *feishuTestServer) handleWSEndpoint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AppID     string `json:"AppID"`
		AppSecret string `json:"AppSecret"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if req.AppID != s.base.AppID() || req.AppSecret != s.base.AppSecret() {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{
			"URL": s.WSURL(),
			"ClientConfig": map[string]any{
				"PingInterval": 120,
			},
		},
	})
}

func (s *feishuTestServer) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.wsConn != nil {
		_ = s.wsConn.Close(websocket.StatusGoingAway, "replaced")
	}
	s.wsConn = conn
	s.wsConnsCount++
	s.mu.Unlock()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Writer loop drains s.wsOut onto the active WebSocket connection.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case payload := <-s.wsOut:
				if werr := conn.Write(ctx, websocket.MessageText, payload); werr != nil {
					cancel()
					return
				}
			}
		}
	}()

	// Reader loop captures client ack/nack frames.
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		var ack wsAckRecord
		if json.Unmarshal(data, &ack) == nil {
			select {
			case s.wsAcks <- ack:
			default:
			}
		}
	}
	s.mu.Lock()
	if s.wsConn == conn {
		s.wsConn = nil
	}
	s.mu.Unlock()
	_ = conn.Close(websocket.StatusNormalClosure, "done")
}

func (s *feishuTestServer) WaitWSConnected(timeout time.Duration) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		ok := s.wsConn != nil
		s.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.t.Fatalf("timed out waiting for WebSocket client to connect")
}

func (s *feishuTestServer) WSConnectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wsConnsCount
}

func (s *feishuTestServer) DropWS() {
	s.mu.Lock()
	conn := s.wsConn
	s.wsConn = nil
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close(websocket.StatusGoingAway, "simulated drop")
	}
}

func (s *feishuTestServer) PushWSEvent(envelope map[string]any) {
	s.t.Helper()
	raw, err := json.Marshal(envelope)
	if err != nil {
		s.t.Fatalf("marshal WS event: %v", err)
	}
	s.wsOut <- raw
}

func (s *feishuTestServer) WaitAck(timeout time.Duration) wsAckRecord {
	s.t.Helper()
	select {
	case ack := <-s.wsAcks:
		return ack
	case <-time.After(timeout):
		s.t.Fatalf("timed out waiting for WebSocket ack")
		return wsAckRecord{}
	}
}

func (s *feishuTestServer) handleCreateApproval(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var req struct {
		ApprovalCode string   `json:"approval_code"`
		OpenID       string   `json:"open_id"`
		ApproverIDs  []string `json:"approver_ids"`
		Category     string   `json:"category"`
		Title        string   `json:"title"`
		Summary      string   `json:"summary"`
		Form         string   `json:"form"`
		UUID         string   `json:"uuid"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if req.UUID != "" {
		if existing, ok := s.approvalUUID[req.UUID]; ok {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "ok",
				"data": map[string]any{
					"instance_code": existing,
					"approval_url":  "https://applink.feishu.cn/client/mini_program/open?instance=" + existing,
				},
			})
			return
		}
	}
	code := fmt.Sprintf("fapr_%d", s.seq.Add(1))
	inst := &fakeApprovalInstance{
		InstanceCode:    code,
		ApprovalCode:    req.ApprovalCode,
		RequesterOpenID: req.OpenID,
		ApproverIDs:     append([]string(nil), req.ApproverIDs...),
		Category:        req.Category,
		Title:           req.Title,
		Summary:         req.Summary,
		Form:            req.Form,
		UUID:            req.UUID,
		Status:          "PENDING",
	}
	s.approvals[code] = inst
	if req.UUID != "" {
		s.approvalUUID[req.UUID] = code
	}
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{
			"instance_code": code,
			"approval_url":  "https://applink.feishu.cn/client/mini_program/open?instance=" + code,
		},
	})
}

func (s *feishuTestServer) handleGetApproval(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimPrefix(r.URL.Path, "/open-apis/approval/v4/instances/")
	s.mu.Lock()
	inst, ok := s.approvals[code]
	var snap fakeApprovalInstance
	if ok {
		snap = *inst
	}
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": 0,
		"msg":  "ok",
		"data": map[string]any{
			"instance_code":    snap.InstanceCode,
			"status":           snap.Status,
			"approver_open_id": snap.ApproverOpenID,
			"comment":          snap.Comment,
			"end_time":         snap.EndTimeMs,
		},
	})
}

func (s *feishuTestServer) GetApproval(instanceCode string) (fakeApprovalInstance, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, ok := s.approvals[instanceCode]
	if !ok {
		return fakeApprovalInstance{}, false
	}
	return *inst, true
}

func (s *feishuTestServer) ResolveApproval(instanceCode, status, approverOpenID, comment string, pushWS bool) {
	s.t.Helper()
	nowMs := s.clock.Now().UTC().UnixMilli()
	s.mu.Lock()
	inst, ok := s.approvals[instanceCode]
	if !ok {
		s.mu.Unlock()
		s.t.Fatalf("unknown fake approval instance %q", instanceCode)
	}
	inst.Status = status
	inst.ApproverOpenID = approverOpenID
	inst.Comment = comment
	inst.EndTimeMs = nowMs
	approvalCode := inst.ApprovalCode
	s.mu.Unlock()

	if pushWS {
		s.PushWSEvent(map[string]any{
			"schema": "2.0",
			"header": map[string]any{
				"event_id":   fmt.Sprintf("evt_apr_%d", s.seq.Add(1)),
				"event_type": "approval_instance",
			},
			"event": map[string]any{
				"instance_code":   instanceCode,
				"approval_code":   approvalCode,
				"status":          status,
				"operate_open_id": approverOpenID,
				"comment":         comment,
				"operate_time":    nowMs,
			},
		})
	}
}

// manualTimerScheduler drives CardThrottler timers deterministically on a FakeClock.
type manualTimer struct {
	sched   *manualTimerScheduler
	fireAt  time.Time
	fn      func()
	stopped bool
	fired   bool
}

func (mt *manualTimer) Stop() bool {
	mt.sched.mu.Lock()
	defer mt.sched.mu.Unlock()
	wasActive := !mt.stopped && !mt.fired
	mt.stopped = true
	return wasActive
}

type manualTimerScheduler struct {
	clock  *testkit.FakeClock
	mu     sync.Mutex
	timers []*manualTimer
}

func newManualTimerScheduler(clock *testkit.FakeClock) *manualTimerScheduler {
	return &manualTimerScheduler{clock: clock}
}

func (s *manualTimerScheduler) AfterFunc(d time.Duration, fn func()) feishu.Timer {
	s.mu.Lock()
	mt := &manualTimer{
		sched:  s,
		fireAt: s.clock.Now().Add(d),
		fn:     fn,
	}
	s.timers = append(s.timers, mt)
	s.mu.Unlock()
	return mt
}

// Advance moves the fake clock forward by d and fires every timer whose fireAt <= now.
func (s *manualTimerScheduler) Advance(d time.Duration) {
	s.clock.Advance(d)
	for {
		now := s.clock.Now()
		var ready []*manualTimer
		s.mu.Lock()
		for _, mt := range s.timers {
			if !mt.stopped && !mt.fired && !mt.fireAt.After(now) {
				mt.fired = true
				ready = append(ready, mt)
			}
		}
		s.mu.Unlock()
		if len(ready) == 0 {
			return
		}
		for _, mt := range ready {
			mt.fn()
		}
	}
}
