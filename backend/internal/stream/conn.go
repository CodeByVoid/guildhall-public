package stream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// conn represents one authenticated WebSocket connection (one per client device or wall).
type conn struct {
	hub         *Hub
	ws          *websocket.Conn
	ctx         context.Context
	cancel      context.CancelFunc
	connectedAt time.Time

	useJSON   bool
	sub       Subscriber
	deviceKey string // unique device key for 4011 replacement ("dev:<id>" or "wall:<id>")
	isAdmin   atomic.Bool

	sendq *sendQueue

	subMu sync.Mutex
	subs  map[string]*topicHub // internalTopic -> topicHub

	closeOnce sync.Once
	closeCode atomic.Int32
	closed    atomic.Bool
}

func newConn(hub *Hub, ws *websocket.Conn) *conn {
	ctx, cancel := context.WithCancel(hub.ctx)
	return &conn{
		hub:         hub,
		ws:          ws,
		ctx:         ctx,
		cancel:      cancel,
		connectedAt: hub.cfg.Now(),
		sendq: newSendQueue(
			int(hub.cfg.Caps.StreamSendBufferBytes()), //nolint:gosec // <= a few MiB
			hub.cfg.ControlBufferBytes,
			hub.cfg.SlowResyncLimit,
			hub.cfg.SlowResyncWindow,
		),
		subs: make(map[string]*topicHub),
	}
}

// run executes the Hello handshake, registers the connection, and runs the reader/writer pair.
func (c *conn) run() {
	defer func() {
		c.cleanup()
	}()

	if !c.handshake() {
		return
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.writerLoop()
	}()

	c.readerLoop()
	c.sendq.Close()
	wg.Wait()
}

// handshake reads the initial Hello frame, authenticates the token, and sends Welcome (or Error+close).
func (c *conn) handshake() bool {
	helloCtx, cancel := context.WithTimeout(c.ctx, c.hub.cfg.HelloTimeout)
	defer cancel()

	msgType, raw, err := c.ws.Read(helloCtx)
	if err != nil {
		if !c.closed.Load() {
			c.writeDirectError("unauthenticated", "token_expired", "hello frame required")
			c.closeWithCode(CloseUnauthenticated, "hello required")
		}
		return false
	}

	c.useJSON = msgType == websocket.MessageText
	cf, err := unmarshalClientFrame(raw, c.useJSON)
	if err != nil {
		c.writeDirectError("invalid_argument", "", "malformed client frame")
		c.closeWithCode(CloseUnauthenticated, "malformed hello")
		return false
	}

	hello := cf.GetHello()
	if hello == nil {
		c.writeDirectError("unauthenticated", "token_expired", "first frame must be Hello")
		c.closeWithCode(CloseUnauthenticated, "hello required")
		return false
	}

	// Protocol version check (Dev Plan §2.5, Master Plan C2 close code 4009).
	pv := hello.GetProtocolVersion()
	if pv < MinProtocolVersion || pv > MaxProtocolVersion {
		c.writeDirectError("failed_precondition", "client_too_old",
			fmt.Sprintf("unsupported protocol_version %d (supported: %d..%d)", pv, MinProtocolVersion, MaxProtocolVersion))
		c.closeWithCode(CloseBadProtocol, "unsupported protocol version")
		return false
	}

	tok := hello.GetAccessToken()
	if tok == "" {
		c.writeDirectError("unauthenticated", "token_expired", "access_token is required")
		c.closeWithCode(CloseUnauthenticated, "missing access_token")
		return false
	}

	// Authenticate either a member access token or (if WallVerifier is configured) a wall token.
	var (
		memberSess identity.Session
		wallSess   WallSession
		isWall     bool
	)

	var memberAuthErr error
	if c.hub.cfg.Verifier != nil {
		memberSess, memberAuthErr = c.hub.cfg.Verifier.VerifyAccessToken(helloCtx, tok)
	} else {
		memberAuthErr = identity.ErrTokenExpired
	}

	if memberAuthErr != nil {
		// Revoked or deactivated member tokens must NOT fall back to wall auth.
		if errors.Is(memberAuthErr, identity.ErrDeviceRevoked) {
			c.writeDirectError("unauthenticated", "device_revoked", "device revoked")
			c.closeWithCode(CloseDeviceRevoked, "device revoked")
			return false
		}
		if errors.Is(memberAuthErr, identity.ErrMemberDeactivated) {
			c.writeDirectError("permission_denied", "member_deactivated", "member is deactivated")
			c.closeWithCode(CloseDeviceRevoked, "member deactivated")
			return false
		}

		// Try wall token verification if configured.
		if c.hub.cfg.WallVerifier != nil {
			wsess, werr := c.hub.cfg.WallVerifier.VerifyWallToken(helloCtx, tok)
			if werr == nil {
				wallSess = wsess
				isWall = true
			} else if errors.Is(werr, identity.ErrDeviceRevoked) {
				c.writeDirectError("unauthenticated", "device_revoked", "wall device revoked")
				c.closeWithCode(CloseDeviceRevoked, "wall revoked")
				return false
			}
		}

		if !isWall {
			c.writeDirectError("unauthenticated", "token_expired", "access token expired or invalid")
			c.closeWithCode(CloseUnauthenticated, "unauthenticated")
			return false
		}
	}

	welcome := &v1.Welcome{
		ServerTime:      c.hub.cfg.Now().UnixMilli(),
		BootId:          c.hub.cfg.BootID,
		ProtocolVersion: ProtocolVersion,
		Capabilities:    append([]string(nil), c.hub.cfg.Capabilities...),
	}

	if isWall {
		wallID := wallSess.WallID
		if wallID == "" && wallSess.Device != nil {
			wallID = wallSess.Device.GetId()
		}
		if wallID == "" {
			wallID = hello.GetDeviceId()
		}
		c.sub = Subscriber{
			IsWall:     true,
			DeviceID:   wallID,
			AppVersion: hello.GetAppVersion(),
			Language:   hello.GetLanguage(),
			Wall:       wallSess.Device,
		}
		c.deviceKey = "wall:" + wallID
		welcome.Wall = wallSess.Device
		welcome.HubStatus = c.hub.hubStatusForConn(helloCtx, c)
		if c.hub.cfg.Audit != nil {
			_ = c.hub.cfg.Audit.Record(helloCtx, AuditEvent{
				Action: "auth.wall_connected",
				Actor:  wallID,
				Target: wallID,
				Detail: map[string]any{
					"app_version": hello.GetAppVersion(),
					"mode":        wallModeLabel(wallSess.Device),
				},
			})
		}
	} else {
		// Check device_id consistency if caller supplied one in Hello.
		devID := memberSess.DeviceID
		if hello.GetDeviceId() != "" && devID != "" && hello.GetDeviceId() != devID {
			c.writeDirectError("unauthenticated", "token_expired", "device_id mismatch")
			c.closeWithCode(CloseUnauthenticated, "device_id mismatch")
			return false
		}
		if devID == "" {
			devID = hello.GetDeviceId()
		}
		c.sub = Subscriber{
			IsWall:       false,
			MemberID:     memberSess.MemberID,
			DeviceID:     devID,
			RolesVersion: memberSess.RolesVersion,
			ClientKind:   memberSess.ClientKind,
			AppVersion:   hello.GetAppVersion(),
			Language:     hello.GetLanguage(),
		}
		c.deviceKey = "dev:" + devID

		if c.hub.cfg.Authorizer != nil {
			if admin, err := c.hub.cfg.Authorizer.IsAdmin(helloCtx, c.sub); err == nil {
				c.isAdmin.Store(admin)
			}
		}

		if c.hub.cfg.Welcome != nil {
			mw, err := c.hub.cfg.Welcome.LoadWelcome(helloCtx, memberSess)
			if err == nil {
				welcome.Member = mw.Member
				welcome.Privacy = mw.Privacy
				if len(mw.Capabilities) > 0 {
					welcome.Capabilities = mw.Capabilities
				}
				welcome.FeatureFlags = mw.FeatureFlags
			} else {
				c.hub.cfg.Logger.Warn("stream: load welcome metadata failed", "member_id", memberSess.MemberID, "err", err)
			}
		}
		welcome.HubStatus = c.hub.hubStatusForConn(helloCtx, c)
	}

	if !c.hub.registerConn(c) {
		c.writeDirectError("unavailable", "", "hub busy, retry after 30s")
		c.closeWithCode(CloseShuttingDown, "retry_after=30")
		return false
	}

	if err := c.writeDirectFrame(helloCtx, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Welcome{Welcome: welcome},
	}); err != nil {
		c.closeWithCode(CloseShuttingDown, "write welcome failed")
		return false
	}

	c.hub.cfg.Logger.Info("stream: client connected",
		"device_id", c.sub.DeviceID,
		"member_id", c.sub.MemberID,
		"is_wall", c.sub.IsWall,
		"app_version", c.sub.AppVersion,
	)
	return true
}

func (c *conn) readerLoop() {
	pingTimer := time.AfterFunc(c.hub.cfg.PingTimeout, func() {
		c.closeWithCode(websocket.StatusGoingAway, "ping timeout")
	})
	defer pingTimer.Stop()

	for {
		msgType, raw, err := c.ws.Read(c.ctx)
		if err != nil {
			return
		}
		pingTimer.Reset(c.hub.cfg.PingTimeout)

		frameJSON := msgType == websocket.MessageText
		cf, err := unmarshalClientFrame(raw, frameJSON)
		if err != nil {
			c.enqueueError("invalid_argument", "", "malformed client frame")
			continue
		}

		switch f := cf.GetFrame().(type) {
		case *v1.ClientFrame_Ping:
			nonce := ""
			if f.Ping != nil {
				nonce = f.Ping.GetNonce()
			}
			c.enqueueControl(&v1.ServerFrame{
				Frame: &v1.ServerFrame_Pong{Pong: &v1.Pong{Nonce: nonce}},
			})

		case *v1.ClientFrame_Subscribe:
			if f.Subscribe != nil {
				c.handleSubscribe(f.Subscribe)
			}

		case *v1.ClientFrame_Unsubscribe:
			if f.Unsubscribe != nil {
				c.handleUnsubscribe(f.Unsubscribe.GetTopic())
			}

		case *v1.ClientFrame_Presence:
			if f.Presence != nil {
				c.handlePresence(f.Presence)
			}

		case *v1.ClientFrame_Typing:
			if f.Typing != nil {
				c.handleTyping(f.Typing)
			}

		case *v1.ClientFrame_ActivityPing:
			if f.ActivityPing != nil && !c.sub.IsWall {
				c.hub.presence.RecordActivity(
					c.ctx,
					c.sub.MemberID,
					c.sub.DeviceID,
					f.ActivityPing.GetFocused(),
					f.ActivityPing.GetHadInputLast_5Min(),
				)
			}

		case *v1.ClientFrame_Hello:
			c.enqueueError("invalid_argument", "", "Hello already completed")
		}
	}
}

func (c *conn) writerLoop() {
	for {
		for {
			f, ok := c.sendq.Pop()
			if !ok {
				break
			}
			if !c.writeOutbound(f) {
				return
			}
		}
		select {
		case <-c.sendq.notify:
		case <-c.sendq.done:
			return
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *conn) writeOutbound(f outboundFrame) bool {
	wctx, cancel := context.WithTimeout(c.ctx, c.hub.cfg.WriteDeadline)
	msgType := websocket.MessageBinary
	if f.isText {
		msgType = websocket.MessageText
	}
	err := c.ws.Write(wctx, msgType, f.data)
	cancel()
	if err != nil {
		c.closeWithCode(websocket.StatusGoingAway, "write failed")
		return false
	}
	if c.hub.cfg.Metrics != nil {
		c.hub.cfg.Metrics.IncFrame(f.frameType)
		if !f.committedAt.IsZero() {
			c.hub.cfg.Metrics.ObserveFanout(time.Since(f.committedAt))
		}
		if dm, ok := c.hub.cfg.Metrics.(DetailedMetrics); ok {
			dm.AddBytes(len(f.data))
			if f.frameType == "hub_status" {
				dm.IncHubStatusFrame()
			}
		}
	}
	return true
}

func (c *conn) handleSubscribe(req *v1.Subscribe) {
	wireTopic := req.GetTopic()
	fromSeq := req.GetFromSeq()

	if fromSeq < 0 {
		c.enqueueError("invalid_argument", "", "from_seq must be >= 0")
		return
	}

	kind, validTopic := reducers.TopicKindOf(wireTopic)
	if !validTopic {
		c.enqueueError("invalid_argument", "", fmt.Sprintf("invalid topic %q", wireTopic))
		return
	}

	// Enforce wall/member topic boundary even when Authorizer is nil.
	if c.sub.IsWall && wireTopic != "wall" {
		c.enqueueError("permission_denied", "role", "wall connections may subscribe only to the wall topic")
		return
	}
	if !c.sub.IsWall && wireTopic == "wall" {
		c.enqueueError("permission_denied", "role", "wall topic requires a wall token")
		return
	}

	internalTopic, _, ok := internalTopicFor(c.sub, wireTopic)
	if !ok {
		c.enqueueError("invalid_argument", "", fmt.Sprintf("invalid topic %q", wireTopic))
		return
	}

	// Enforce per-connection subscription cap (re-subscribing to an active topic is always allowed).
	c.subMu.Lock()
	_, alreadySub := c.subs[internalTopic]
	subCount := len(c.subs)
	c.subMu.Unlock()
	if !alreadySub && subCount >= c.hub.cfg.MaxSubscriptionsPerConn {
		c.enqueueError("failed_precondition", "profile_limit", "maximum subscriptions per connection reached")
		return
	}

	var metadataOnly bool
	if c.hub.cfg.Authorizer != nil {
		dec, err := c.hub.cfg.Authorizer.CanSubscribe(c.ctx, c.sub, wireTopic)
		if err != nil {
			c.hub.cfg.Logger.Error("stream: authorize subscribe failed",
				"topic", wireTopic, "member_id", c.sub.MemberID, "err", err)
			c.enqueueError("internal", "", "authorization check failed")
			return
		}
		if !dec.Allowed {
			code := dec.Code
			if code == "" {
				code = "permission_denied"
			}
			c.enqueueError(code, dec.Reason, dec.Message)
			return
		}
		metadataOnly = dec.MetadataOnly
	}

	th := c.hub.getOrCreateTopic(internalTopic, wireTopic, kind)
	c.subMu.Lock()
	c.subs[internalTopic] = th
	c.subMu.Unlock()

	if err := th.subscribe(c.ctx, c, fromSeq, metadataOnly); err != nil {
		if !c.closed.Load() {
			c.hub.cfg.Logger.Error("stream: subscribe failed", "topic", wireTopic, "err", err)
			c.enqueueError("internal", "", "subscribe failed")
		}
		c.subMu.Lock()
		if c.subs[internalTopic] == th {
			delete(c.subs, internalTopic)
		}
		c.subMu.Unlock()
	}
}

func (c *conn) handleUnsubscribe(wireTopic string) {
	internalTopic, _, ok := internalTopicFor(c.sub, wireTopic)
	if !ok {
		return
	}
	c.subMu.Lock()
	th := c.subs[internalTopic]
	delete(c.subs, internalTopic)
	c.subMu.Unlock()

	if th != nil && th.unsubscribe(c) {
		c.hub.addSubscriptions(-1)
	}
}

func (c *conn) handlePresence(p *v1.Presence) {
	if c.sub.IsWall || p.GetThreadId() == "" {
		return
	}
	wireTopic := "thread:" + p.GetThreadId()
	if !c.isAuthorizedForThread(wireTopic) {
		return
	}
	c.hub.presence.UpdatePresence(p.GetThreadId(), c.sub.MemberID, c.sub.DeviceID, p.GetState())
}

func (c *conn) handleTyping(t *v1.Typing) {
	if c.sub.IsWall || t.GetThreadId() == "" {
		return
	}
	wireTopic := "thread:" + t.GetThreadId()
	if !c.isAuthorizedForThread(wireTopic) {
		return
	}
	c.hub.presence.UpdateTyping(t.GetThreadId(), c.sub.MemberID, c)
}

func (c *conn) isAuthorizedForThread(wireTopic string) bool {
	c.subMu.Lock()
	_, subscribed := c.subs[wireTopic]
	c.subMu.Unlock()
	if subscribed {
		return true
	}
	if c.hub.cfg.Authorizer == nil {
		return true
	}
	dec, err := c.hub.cfg.Authorizer.CanSubscribe(c.ctx, c.sub, wireTopic)
	return err == nil && dec.Allowed
}

func (c *conn) enqueueControl(frame *v1.ServerFrame) {
	raw, err := marshalServerFrame(frame, c.useJSON)
	if err != nil {
		return
	}
	outcome, depth := c.sendq.Enqueue(outboundFrame{
		class:     frameControl,
		frameType: serverFrameTypeName(frame),
		data:      raw,
		isText:    c.useJSON,
	})
	c.hub.observeSendQueueDepth(depth)
	if outcome == enqueueCtrlOverflow {
		go c.closeWithCode(CloseSlowConsumer, "control queue overflow")
	}
}

func (c *conn) enqueueError(code, reason, msg string) {
	c.enqueueControl(&v1.ServerFrame{
		Frame: &v1.ServerFrame_Error{
			Error: &v1.StreamError{
				Code:    code,
				Reason:  reason,
				Message: msg,
			},
		},
	})
}

func (c *conn) writeDirectFrame(ctx context.Context, frame *v1.ServerFrame) error {
	raw, err := marshalServerFrame(frame, c.useJSON)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, c.hub.cfg.WriteDeadline)
	defer cancel()
	msgType := websocket.MessageBinary
	if c.useJSON {
		msgType = websocket.MessageText
	}
	if err := c.ws.Write(wctx, msgType, raw); err != nil {
		return err
	}
	if c.hub.cfg.Metrics != nil {
		c.hub.cfg.Metrics.IncFrame(serverFrameTypeName(frame))
		if dm, ok := c.hub.cfg.Metrics.(DetailedMetrics); ok {
			dm.AddBytes(len(raw))
		}
	}
	return nil
}

func (c *conn) writeDirectError(code, reason, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), min(c.hub.cfg.WriteDeadline, 2*time.Second))
	defer cancel()
	_ = c.writeDirectFrame(ctx, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Error{
			Error: &v1.StreamError{
				Code:    code,
				Reason:  reason,
				Message: msg,
			},
		},
	})
}

func (c *conn) closeWithCode(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.closeCode.Store(int32(code))
		c.sendq.Close()
		// Close the WebSocket with the RFC 6455 close frame BEFORE cancelling c.ctx so the peer
		// receives the exact close status (4003/4008/4009/4010/4011/1001) instead of an abrupt abort.
		_ = c.ws.Close(code, reason)
		c.cancel()
	})
}

func (c *conn) cleanup() {
	c.closed.Store(true)
	c.sendq.Close()
	c.cancel()

	// Unsubscribe from every active topic.
	c.subMu.Lock()
	subs := c.subs
	c.subs = make(map[string]*topicHub)
	c.subMu.Unlock()

	removed := 0
	for _, th := range subs {
		if th.unsubscribe(c) {
			removed++
		}
	}
	if removed > 0 {
		c.hub.addSubscriptions(-removed)
	}

	if !c.sub.IsWall && c.sub.DeviceID != "" {
		c.hub.presence.Disconnect(c.sub.MemberID, c.sub.DeviceID)
	}

	c.hub.unregisterConn(c)

	if c.sub.DeviceID != "" {
		c.hub.cfg.Logger.Info("stream: client disconnected",
			"device_id", c.sub.DeviceID,
			"member_id", c.sub.MemberID,
			"is_wall", c.sub.IsWall,
			"close_code", int(c.closeCode.Load()),
			"duration_ms", c.hub.cfg.Now().Sub(c.connectedAt).Milliseconds(),
		)
	}
}

func (c *conn) snapshotTopics() map[string]*topicHub {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	out := make(map[string]*topicHub, len(c.subs))
	for k, v := range c.subs {
		out[k] = v
	}
	return out
}

func wallModeLabel(w *v1.WallDevice) string {
	if w == nil {
		return "full"
	}
	switch w.GetMode() {
	case v1.WallMode_WALL_MODE_SUMMARY:
		return "summary"
	case v1.WallMode_WALL_MODE_AMBIENT:
		return "ambient"
	default:
		return "full"
	}
}
