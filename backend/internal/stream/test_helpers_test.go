package stream

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Compile-time check that metrics.StreamRecorder satisfies stream.Metrics.
var _ Metrics = (metrics.StreamRecorder)(nil)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t.UTC()}
}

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

type staticTokenVerifier struct {
	mu       sync.RWMutex
	sessions map[string]identity.Session
	errs     map[string]error
}

func newStaticVerifier() *staticTokenVerifier {
	return &staticTokenVerifier{
		sessions: make(map[string]identity.Session),
		errs:     make(map[string]error),
	}
}

func (v *staticTokenVerifier) add(token string, sess identity.Session) {
	v.mu.Lock()
	v.sessions[token] = sess
	delete(v.errs, token)
	v.mu.Unlock()
}

func (v *staticTokenVerifier) fail(token string, err error) {
	v.mu.Lock()
	v.errs[token] = err
	delete(v.sessions, token)
	v.mu.Unlock()
}

func (v *staticTokenVerifier) VerifyAccessToken(_ context.Context, rawToken string) (identity.Session, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if err, ok := v.errs[rawToken]; ok {
		return identity.Session{}, err
	}
	if sess, ok := v.sessions[rawToken]; ok {
		return sess, nil
	}
	return identity.Session{}, identity.ErrTokenExpired
}

type staticWallVerifier struct {
	mu    sync.RWMutex
	walls map[string]WallSession
	errs  map[string]error
}

func newStaticWallVerifier() *staticWallVerifier {
	return &staticWallVerifier{
		walls: make(map[string]WallSession),
		errs:  make(map[string]error),
	}
}

func (v *staticWallVerifier) add(token string, ws WallSession) {
	v.mu.Lock()
	v.walls[token] = ws
	v.mu.Unlock()
}

func (v *staticWallVerifier) VerifyWallToken(_ context.Context, rawToken string) (WallSession, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if err, ok := v.errs[rawToken]; ok {
		return WallSession{}, err
	}
	if ws, ok := v.walls[rawToken]; ok {
		return ws, nil
	}
	return WallSession{}, identity.ErrTokenExpired
}

func openTestStore(t *testing.T, prof limits.Name, clock func() time.Time) *store.Store {
	t.Helper()
	sizes, err := store.SizesForProfile(string(prof))
	if err != nil {
		t.Fatalf("SizesForProfile(%q): %v", prof, err)
	}
	opts := store.Options{
		Path:        filepath.Join(t.TempDir(), "guild.db"),
		Now:         clock,
		BatchWindow: 2 * time.Millisecond,
	}.WithSizes(sizes)
	st, err := store.Open(context.Background(), opts)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

type testServer struct {
	hub   *Hub
	srv   *httptest.Server
	wsURL string
}

func newTestServer(t *testing.T, cfg Config) *testServer {
	t.Helper()
	hub := New(cfg)
	srv := httptest.NewServer(hub.Handler())
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/stream"
	ts := &testServer{hub: hub, srv: srv, wsURL: wsURL}
	t.Cleanup(func() {
		_ = hub.Close()
		srv.Close()
	})
	return ts
}

type wsClient struct {
	t       *testing.T
	conn    *websocket.Conn
	useJSON bool
}

func dialWS(t *testing.T, wsURL string, subprotocols ...string) *wsClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if len(subprotocols) == 0 {
		subprotocols = []string{Subprotocol}
	}
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: subprotocols,
	})
	if err != nil {
		t.Fatalf("websocket.Dial(%s): %v", wsURL, err)
	}
	c.SetReadLimit(4 << 20)
	t.Cleanup(func() { _ = c.CloseNow() })
	return &wsClient{t: t, conn: c}
}

func (c *wsClient) send(cf *v1.ClientFrame) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var (
		raw     []byte
		err     error
		msgType = websocket.MessageBinary
	)
	if c.useJSON {
		msgType = websocket.MessageText
		raw, err = protoJSONMarshal.Marshal(cf)
	} else {
		raw, err = proto.Marshal(cf)
	}
	if err != nil {
		c.t.Fatalf("marshal ClientFrame: %v", err)
	}
	if err := c.conn.Write(ctx, msgType, raw); err != nil {
		c.t.Fatalf("ws Write: %v", err)
	}
}

func (c *wsClient) readFrame(timeout time.Duration) *v1.ServerFrame {
	c.t.Helper()
	sf, err := c.readFrameErr(timeout)
	if err != nil {
		c.t.Fatalf("readFrame: %v", err)
	}
	return sf
}

func (c *wsClient) readFrameErr(timeout time.Duration) (*v1.ServerFrame, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	msgType, raw, err := c.conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	sf := &v1.ServerFrame{}
	if msgType == websocket.MessageText {
		if err := protoJSONUnmarshal.Unmarshal(raw, sf); err != nil {
			return nil, err
		}
		return sf, nil
	}
	if err := proto.Unmarshal(raw, sf); err != nil {
		return nil, err
	}
	return sf, nil
}

func (c *wsClient) readClose(timeout time.Duration) websocket.StatusCode {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		_, _, err := c.conn.Read(ctx)
		if err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

func (c *wsClient) hello(token, deviceID string) *v1.Welcome {
	c.t.Helper()
	c.send(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				AccessToken:     token,
				DeviceId:        deviceID,
				AppVersion:      "1.0.0",
				ProtocolVersion: ProtocolVersion,
				Language:        "zh-Hans",
			},
		},
	})
	sf := c.readFrame(3 * time.Second)
	w := sf.GetWelcome()
	if w == nil {
		c.t.Fatalf("expected Welcome, got %T (%v)", sf.GetFrame(), sf.GetError())
	}
	return w
}

func (c *wsClient) subscribe(topic string, fromSeq int64) {
	c.t.Helper()
	c.send(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{
				Topic:   topic,
				FromSeq: fromSeq,
			},
		},
	})
}

func (c *wsClient) unsubscribe(topic string) {
	c.t.Helper()
	c.send(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Unsubscribe{
			Unsubscribe: &v1.Unsubscribe{Topic: topic},
		},
	})
}

func (c *wsClient) ping(nonce string) *v1.Pong {
	c.t.Helper()
	c.send(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Ping{Ping: &v1.Ping{Nonce: nonce}},
	})
	sf := c.readFrame(3 * time.Second)
	if sf.GetPong() == nil {
		c.t.Fatalf("expected Pong, got %T", sf.GetFrame())
	}
	return sf.GetPong()
}

func mustAppendEvent(t *testing.T, st *store.Store, topic, typ string, msg proto.Message) int64 {
	t.Helper()
	raw, err := EncodePayload(typ, msg, "")
	if err != nil {
		t.Fatalf("EncodePayload(%s): %v", typ, err)
	}
	var seq int64
	err = st.Tx(context.Background(), func(w *store.Writer) error {
		var err error
		seq, err = w.AppendEvent(context.Background(), topic, typ, raw)
		return err
	})
	if err != nil {
		t.Fatalf("AppendEvent(%s, %s): %v", topic, typ, err)
	}
	return seq
}
