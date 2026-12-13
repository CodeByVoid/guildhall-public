package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	wsReadLimitBytes   = 4 << 20 // 4 MiB max single node frame
	wsHandshakeTimeout = 10 * time.Second
	wsWriteTimeout     = 10 * time.Second
	maxCachedRepoTips  = 20
)

type nodeSession struct {
	nodeID     string
	certSHA256 string
	ws         *websocket.Conn
	ctx        context.Context
	cancel     context.CancelFunc

	writeMu sync.Mutex

	mu              sync.Mutex
	lastSeenMs      int64
	lastDBPersistMs int64
	readyKinds      []string
	cachedRepos     map[string][]string
	closingByHub    bool
	currentJobPhase v1.JobPhase
	connectedAtMs   int64
}

func (s *nodeSession) send(ctx context.Context, fr *v1.NodeServerFrame) error {
	raw, err := proto.Marshal(fr)
	if err != nil {
		return fmt.Errorf("nodes: marshal server frame: %w", err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	return s.ws.Write(wctx, websocket.MessageBinary, raw)
}

func (s *nodeSession) close(code websocket.StatusCode, reason string) {
	s.mu.Lock()
	s.closingByHub = true
	s.mu.Unlock()
	s.cancel()
	_ = s.ws.Close(code, reason)
}

func (s *nodeSession) cachedTips(repoID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedRepos == nil {
		return nil
	}
	return append([]string(nil), s.cachedRepos[repoID]...)
}

func (s *nodeSession) lastSeen() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSeenMs
}

func (s *nodeSession) getReadyKinds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.readyKinds) == 0 {
		return nil
	}
	return append([]string(nil), s.readyKinds...)
}

func (m *Manager) handleNodeWS(w http.ResponseWriter, r *http.Request, nodeID, certSHA256 string) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{ChannelSubprotocol},
	})
	if err != nil {
		m.logger.Warn("nodes: websocket accept failed", "node_id", nodeID, "err", err)
		return
	}
	ws.SetReadLimit(wsReadLimitBytes)

	if ws.Subprotocol() != ChannelSubprotocol {
		_ = ws.Close(websocket.StatusProtocolError, "subprotocol "+ChannelSubprotocol+" required")
		return
	}

	// Read mandatory NodeHello within handshake timeout.
	helloCtx, helloCancel := context.WithTimeout(r.Context(), wsHandshakeTimeout)
	helloFrame, err := readNodeClientFrame(helloCtx, ws)
	helloCancel()
	if err != nil {
		_ = ws.Close(websocket.StatusProtocolError, "expected NodeHello")
		return
	}
	helloWrap, ok := helloFrame.GetFrame().(*v1.NodeClientFrame_Hello)
	if !ok || helloWrap.Hello == nil {
		_ = ws.Close(websocket.StatusProtocolError, "first frame must be NodeHello")
		return
	}
	hello := helloWrap.Hello
	if hid := strings.TrimSpace(hello.GetNodeId()); hid != "" && hid != nodeID {
		_ = ws.Close(websocket.StatusPolicyViolation, "node_id mismatch with client certificate")
		return
	}

	// Re-verify the node is not revoked right before registering session.
	if err := m.verifyNodeCertAllowed(r.Context(), nodeID, certSHA256); err != nil {
		_ = ws.Close(websocket.StatusPolicyViolation, "node revoked or invalid certificate")
		return
	}

	sessCtx, sessCancel := context.WithCancel(context.Background())
	nowMs := m.now().UTC().UnixMilli()
	cached := make(map[string][]string, len(hello.GetCachedRepos()))
	for _, cr := range hello.GetCachedRepos() {
		if rid := strings.TrimSpace(cr.GetRepoId()); rid != "" {
			cached[rid] = capTips(cr.GetTips())
		}
	}

	sess := &nodeSession{
		nodeID:          nodeID,
		certSHA256:      certSHA256,
		ws:              ws,
		ctx:             sessCtx,
		cancel:          sessCancel,
		lastSeenMs:      nowMs,
		lastDBPersistMs: nowMs,
		cachedRepos:     cached,
		connectedAtMs:   nowMs,
	}

	// Register session and determine reconnect / resume log seq.
	var (
		prevSess     *nodeSession
		resumeLogSeq int64
	)
	m.mu.Lock()
	prevSess = m.sessions[nodeID]
	m.sessions[nodeID] = sess
	if runID := strings.TrimSpace(hello.GetRunningJobId()); runID != "" {
		if aj := m.activeJobs[runID]; aj != nil && aj.nodeID == nodeID {
			resumeLogSeq = aj.lastLogSeq()
			m.nodeRunningJob[nodeID] = runID
		}
	}
	m.mu.Unlock()

	if prevSess != nil {
		prevSess.close(websocket.StatusGoingAway, "superseded by newer node session")
	}

	// Persist NodeHello metadata & transition to online (unless draining/disabled).
	if err := m.applyNodeHello(sessCtx, nodeID, hello, cached, nowMs); err != nil {
		m.logger.Error("nodes: apply NodeHello failed", "node_id", nodeID, "err", err)
		m.unregisterSession(nodeID, sess, false)
		sess.close(websocket.StatusInternalError, "hello persistence failed")
		return
	}

	// Resolve any open node_offline alert now that the node is back online.
	m.resolveOfflineAlert(sessCtx, nodeID)

	// Reply with NodeWelcome.
	welcome := &v1.NodeServerFrame{
		Frame: &v1.NodeServerFrame_Welcome{
			Welcome: &v1.NodeWelcome{
				ServerTime:   nowMs,
				HubBootId:    m.cfg.HubBootID,
				HeartbeatS:   int32(m.cfg.HeartbeatInterval / time.Second),
				LogBatchMs:   DefaultLogBatchMs,
				ResumeLogSeq: resumeLogSeq,
			},
		},
	}
	if err := sess.send(sessCtx, welcome); err != nil {
		m.unregisterSession(nodeID, sess, true)
		sess.close(websocket.StatusInternalError, "welcome write failed")
		return
	}

	// Main session read loop.
	defer func() {
		sess.mu.Lock()
		hubClosed := sess.closingByHub
		sess.mu.Unlock()
		m.unregisterSession(nodeID, sess, !hubClosed)
		sessCancel()
		_ = ws.Close(websocket.StatusNormalClosure, "session ended")
	}()

	for {
		fr, err := readNodeClientFrame(sessCtx, ws)
		if err != nil {
			return
		}
		frameNowMs := m.now().UTC().UnixMilli()
		sess.mu.Lock()
		sess.lastSeenMs = frameNowMs
		sess.mu.Unlock()

		switch f := fr.GetFrame().(type) {
		case *v1.NodeClientFrame_Heartbeat:
			if f.Heartbeat != nil {
				m.handleHeartbeatFrame(sessCtx, sess, f.Heartbeat, frameNowMs)
			}
		case *v1.NodeClientFrame_Ready:
			if f.Ready != nil {
				m.handleReadyFrame(sessCtx, sess, f.Ready)
			}
		case *v1.NodeClientFrame_Accept:
			if f.Accept != nil {
				m.handleJobAcceptFrame(sessCtx, nodeID, f.Accept)
			}
		case *v1.NodeClientFrame_Decline:
			if f.Decline != nil {
				m.handleJobDeclineFrame(sessCtx, nodeID, f.Decline)
			}
		case *v1.NodeClientFrame_Log:
			if f.Log != nil {
				m.handleLogBatchFrame(sessCtx, sess, f.Log)
			}
		case *v1.NodeClientFrame_Progress:
			if f.Progress != nil {
				m.handleJobProgressFrame(sessCtx, sess, f.Progress)
			}
		case *v1.NodeClientFrame_Result:
			if f.Result != nil {
				m.handleJobResultFrame(sessCtx, nodeID, f.Result)
			}
		case *v1.NodeClientFrame_Caps:
			if f.Caps != nil {
				m.handleCapabilitiesUpdateFrame(sessCtx, nodeID, f.Caps, frameNowMs)
			}
		case *v1.NodeClientFrame_Cached:
			if f.Cached != nil {
				m.handleCachedRepoFrame(sessCtx, sess, f.Cached)
			}
		}
	}
}

func (m *Manager) applyNodeHello(ctx context.Context, nodeID string, hello *v1.NodeHello, cached map[string][]string, nowMs int64) error {
	caps := SanitizeCapabilities(hello.GetCapabilities())
	capsBytes, _ := json.Marshal(caps)
	res := nodeResourcesFromProto(hello.GetResources())
	var resJSON string
	if res != nil {
		if b, err := json.Marshal(res); err == nil {
			resJSON = string(b)
		}
	}

	// Extract optional arch from capabilities (`arch:arm64`, `arch:amd64`).
	arch := extractCapValue(caps, "arch")
	busyLocal := hasHealthFlag(caps, "busy_local")
	diskLow := hasHealthFlag(caps, "disk_low")
	if res != nil && res.DiskTotalBytes > 0 && res.DiskUsedPercent() >= DiskLowUsedPercent {
		diskLow = true
	}

	return m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		cur, err := scanBuildNodeRow(row)
		if err != nil {
			return fmt.Errorf("nodes: load node %s for hello: %w", nodeID, err)
		}
		if cur.State == StateRevoked {
			return ErrNodeRevoked
		}

		next := cur
		next.Capabilities = caps
		if v := strings.TrimSpace(hello.GetVersion()); v != "" {
			next.Version = v
		}
		if b := strings.TrimSpace(hello.GetBootId()); b != "" {
			next.BootID = b
		}
		if arch != "" {
			next.Arch = arch
		}
		if res != nil {
			next.Resources = res
			if res.NodeTimeMs > 0 {
				skew := res.NodeTimeMs - nowMs
				next.Meta.ClockSkewMs = &skew
			}
		}
		next.LastSeenAt = &nowMs
		next.Meta.OfflineSince = nil
		next.Meta.BusyLocal = busyLocal
		next.Meta.DiskLow = diskLow
		next.Meta.Health = computeHealthReasons(next.Meta)
		if len(cached) > 0 {
			if next.Meta.CachedRepos == nil {
				next.Meta.CachedRepos = make(map[string][]string, len(cached))
			}
			for k, v := range cached {
				next.Meta.CachedRepos[k] = v
			}
		}
		// Keep draining/disabled state if admin explicitly disabled/drained the node.
		if next.Meta.Drained || next.State == StateDraining || next.State == StateDisabled {
			if next.Meta.Drained {
				next.State = StateDraining
			}
		} else {
			next.State = StateOnline
		}

		healthJSON := marshalNodeHealthMeta(next.Meta)
		if _, err := w.ExecContext(ctx, `
			UPDATE build_nodes
			SET state = ?,
			    last_seen_at = ?,
			    capabilities_json = ?,
			    arch = COALESCE(NULLIF(?, ''), arch),
			    version = COALESCE(NULLIF(?, ''), version),
			    boot_id = COALESCE(NULLIF(?, ''), boot_id),
			    resources_json = COALESCE(NULLIF(?, ''), resources_json),
			    health_json = ?
			WHERE id = ?`,
			next.State, nowMs, string(capsBytes), next.Arch, next.Version, next.BootID,
			resJSON, healthJSON, nodeID,
		); err != nil {
			return fmt.Errorf("nodes: persist NodeHello for %s: %w", nodeID, err)
		}

		m.enrichLiveState(&next)
		return appendNodeStateEventTx(ctx, w, next.ToProto(), "")
	})
}

func (m *Manager) handleHeartbeatFrame(ctx context.Context, sess *nodeSession, hb *v1.Heartbeat, nowMs int64) {
	res := nodeResourcesFromProto(hb.GetResources())
	var resJSON string
	if res != nil {
		if b, err := json.Marshal(res); err == nil {
			resJSON = string(b)
		}
	}

	sess.mu.Lock()
	sess.currentJobPhase = hb.GetJobPhase()
	lastPersist := sess.lastDBPersistMs
	sess.mu.Unlock()

	diskLow := res != nil && res.DiskTotalBytes > 0 && res.DiskUsedPercent() >= DiskLowUsedPercent
	shouldPersist := nowMs-lastPersist >= 5000 || diskLow

	// Always check if node was marked offline so heartbeat recovers it to online immediately.
	var recovered bool
	if !shouldPersist {
		if rec, err := m.GetNodeRecord(ctx, sess.nodeID); err == nil {
			if rec.State == StateOffline || rec.Meta.DiskLow != diskLow {
				shouldPersist = true
			}
		}
	}
	if !shouldPersist {
		return
	}

	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, sess.nodeID)
		cur, err := scanBuildNodeRow(row)
		if err != nil {
			return err
		}
		if cur.State == StateRevoked {
			return nil
		}

		stateChanged := false
		if cur.State == StateOffline {
			if cur.Meta.Drained {
				cur.State = StateDraining
			} else {
				cur.State = StateOnline
			}
			cur.Meta.OfflineSince = nil
			stateChanged = true
			recovered = true
		}
		if res != nil {
			cur.Resources = res
			if res.NodeTimeMs > 0 {
				skew := res.NodeTimeMs - nowMs
				cur.Meta.ClockSkewMs = &skew
			}
		}
		if cur.Meta.DiskLow != diskLow {
			cur.Meta.DiskLow = diskLow
			stateChanged = true
		}
		cur.Meta.Health = computeHealthReasons(cur.Meta)
		cur.LastSeenAt = &nowMs
		healthJSON := marshalNodeHealthMeta(cur.Meta)

		if _, err := w.ExecContext(ctx, `
			UPDATE build_nodes
			SET state = ?, last_seen_at = ?,
			    resources_json = COALESCE(NULLIF(?, ''), resources_json),
			    health_json = ?
			WHERE id = ?`,
			cur.State, nowMs, resJSON, healthJSON, sess.nodeID,
		); err != nil {
			return err
		}
		if stateChanged {
			m.enrichLiveState(&cur)
			if err := appendNodeStateEventTx(ctx, w, cur.ToProto(), ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		m.logger.Warn("nodes: persist heartbeat failed", "node_id", sess.nodeID, "err", err)
		return
	}

	sess.mu.Lock()
	sess.lastDBPersistMs = nowMs
	sess.mu.Unlock()

	if recovered {
		m.resolveOfflineAlert(ctx, sess.nodeID)
	}
	// Evaluate disk and toolchain health rules immediately on heartbeat (WP-190, §20.18).
	m.evaluateSingleNodeHealth(ctx, sess.nodeID)
}

func (m *Manager) handleReadyFrame(ctx context.Context, sess *nodeSession, ready *v1.NodeReady) {
	kinds := make([]string, 0, len(ready.GetKinds()))
	seen := make(map[buildq.Kind]struct{}, len(ready.GetKinds()))
	for _, pk := range ready.GetKinds() {
		bk := kindFromProto(pk)
		if !bk.Valid() || bk.IsHubOnly() {
			continue
		}
		if _, dup := seen[bk]; dup {
			continue
		}
		seen[bk] = struct{}{}
		kinds = append(kinds, string(bk))
	}

	sess.mu.Lock()
	sess.readyKinds = kinds
	sess.mu.Unlock()

	_ = m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, sess.nodeID)
		cur, err := scanBuildNodeRow(row)
		if err != nil || cur.State == StateRevoked {
			return nil
		}
		cur.Meta.ReadyKinds = kinds
		// A node signalling Ready clears transient busy_local state.
		cur.Meta.BusyLocal = false
		cur.Meta.Health = computeHealthReasons(cur.Meta)
		if _, err := w.ExecContext(ctx, `UPDATE build_nodes SET health_json = ? WHERE id = ?`,
			marshalNodeHealthMeta(cur.Meta), sess.nodeID); err != nil {
			return err
		}
		return nil
	})
}

func (m *Manager) handleCapabilitiesUpdateFrame(ctx context.Context, nodeID string, upd *v1.CapabilitiesUpdate, nowMs int64) {
	caps := SanitizeCapabilities(upd.GetCapabilities())
	capsBytes, _ := json.Marshal(caps)
	res := nodeResourcesFromProto(upd.GetResources())
	var resJSON string
	if res != nil {
		if b, err := json.Marshal(res); err == nil {
			resJSON = string(b)
		}
	}
	busyLocal := hasHealthFlag(caps, "busy_local")
	diskLow := hasHealthFlag(caps, "disk_low")
	if res != nil && res.DiskTotalBytes > 0 && res.DiskUsedPercent() >= DiskLowUsedPercent {
		diskLow = true
	}

	_ = m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		cur, err := scanBuildNodeRow(row)
		if err != nil || cur.State == StateRevoked {
			return nil
		}
		cur.Capabilities = caps
		cur.LastSeenAt = &nowMs
		if res != nil {
			cur.Resources = res
			if res.NodeTimeMs > 0 {
				skew := res.NodeTimeMs - nowMs
				cur.Meta.ClockSkewMs = &skew
			}
		}
		cur.Meta.BusyLocal = busyLocal
		cur.Meta.DiskLow = diskLow
		cur.Meta.Health = computeHealthReasons(cur.Meta)

		if _, err := w.ExecContext(ctx, `
			UPDATE build_nodes
			SET capabilities_json = ?, last_seen_at = ?,
			    resources_json = COALESCE(NULLIF(?, ''), resources_json),
			    health_json = ?
			WHERE id = ?`,
			string(capsBytes), nowMs, resJSON, marshalNodeHealthMeta(cur.Meta), nodeID,
		); err != nil {
			return err
		}
		m.enrichLiveState(&cur)
		return appendNodeStateEventTx(ctx, w, cur.ToProto(), "")
	})
	// Evaluate toolchain lockfile match & disk health immediately on capability update (WP-190).
	m.evaluateSingleNodeHealth(ctx, nodeID)
}

func (m *Manager) handleCachedRepoFrame(ctx context.Context, sess *nodeSession, cr *v1.CachedRepo) {
	rid := strings.TrimSpace(cr.GetRepoId())
	if rid == "" {
		return
	}
	tips := capTips(cr.GetTips())
	sess.mu.Lock()
	if sess.cachedRepos == nil {
		sess.cachedRepos = make(map[string][]string)
	}
	sess.cachedRepos[rid] = tips
	sess.mu.Unlock()

	_ = m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, sess.nodeID)
		cur, err := scanBuildNodeRow(row)
		if err != nil || cur.State == StateRevoked {
			return nil
		}
		if cur.Meta.CachedRepos == nil {
			cur.Meta.CachedRepos = make(map[string][]string)
		}
		cur.Meta.CachedRepos[rid] = tips
		_, err = w.ExecContext(ctx, `UPDATE build_nodes SET health_json = ? WHERE id = ?`,
			marshalNodeHealthMeta(cur.Meta), sess.nodeID)
		return err
	})
}

func (m *Manager) unregisterSession(nodeID string, sess *nodeSession, markOffline bool) {
	m.mu.Lock()
	replaced := m.sessions[nodeID] != sess
	if !replaced {
		delete(m.sessions, nodeID)
	}
	m.mu.Unlock()

	if replaced || !markOffline {
		return
	}
	// Mark node offline in SQLite (preserving running job in grace for JobGraceTimeout = 120 s).
	m.markNodeOffline(context.Background(), nodeID, m.now().UTC().UnixMilli())
}

func (m *Manager) sendDrainToSession(nodeID, reason string) {
	m.mu.Lock()
	sess := m.sessions[nodeID]
	m.mu.Unlock()
	if sess == nil {
		return
	}
	_ = sess.send(sess.ctx, &v1.NodeServerFrame{
		Frame: &v1.NodeServerFrame_Drain{
			Drain: &v1.NodeDrain{Reason: reason},
		},
	})
}

func (m *Manager) dropNodeConnections(nodeID, reason string) {
	m.mu.Lock()
	sess := m.sessions[nodeID]
	delete(m.sessions, nodeID)
	conns := m.rawConns[nodeID]
	delete(m.rawConns, nodeID)
	m.mu.Unlock()

	if sess != nil {
		// Best-effort NodeRevoked frame with short timeout, then immediate close (R20.8: < 1 s).
		notifyCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_ = sess.send(notifyCtx, &v1.NodeServerFrame{
			Frame: &v1.NodeServerFrame_Revoked{
				Revoked: &v1.NodeRevoked{Reason: reason},
			},
		})
		cancel()
		sess.close(websocket.StatusPolicyViolation, "node revoked")
	}
	for c := range conns {
		_ = c.Close()
	}
}

func readNodeClientFrame(ctx context.Context, ws *websocket.Conn) (*v1.NodeClientFrame, error) {
	typ, raw, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, errors.New("nodes: expected binary protobuf frame")
	}
	var fr v1.NodeClientFrame
	if err := proto.Unmarshal(raw, &fr); err != nil {
		return nil, fmt.Errorf("nodes: unmarshal NodeClientFrame: %w", err)
	}
	return &fr, nil
}

func capTips(tips []string) []string {
	if len(tips) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(tips), maxCachedRepoTips))
	for _, t := range tips {
		s := strings.TrimSpace(t)
		if s == "" {
			continue
		}
		out = append(out, s)
		if len(out) >= maxCachedRepoTips {
			break
		}
	}
	return out
}

func extractCapValue(caps []string, key string) string {
	prefix := strings.ToLower(key) + ":"
	for _, c := range caps {
		low := strings.ToLower(strings.TrimSpace(c))
		if strings.HasPrefix(low, prefix) {
			return strings.TrimSpace(c[len(prefix):])
		}
	}
	return ""
}

func hasHealthFlag(caps []string, flag string) bool {
	want := strings.ToLower(flag)
	for _, c := range caps {
		low := strings.ToLower(strings.TrimSpace(c))
		if low == want+":true" || low == "health:"+want {
			return true
		}
	}
	return false
}

func computeHealthReasons(meta NodeHealthMeta) []string {
	var reasons []string
	if meta.DiskLow {
		reasons = append(reasons, "disk_low")
	}
	if meta.ToolchainMismatch {
		reasons = append(reasons, "toolchain_mismatch")
	}
	if meta.ConsecutiveFailures >= DefaultConsecutiveFailureThreshold {
		reasons = append(reasons, "repeated_failures")
	}
	if meta.BusyLocal {
		reasons = append(reasons, "busy_local")
	}
	if meta.ClockSkewMs != nil {
		skew := *meta.ClockSkewMs
		if skew < 0 {
			skew = -skew
		}
		if skew > 30_000 {
			reasons = append(reasons, "clock_skew")
		}
	}
	return reasons
}
