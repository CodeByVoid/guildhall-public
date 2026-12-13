package nodes

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

var (
	tailscaleCGNAT = mustParseCIDR("100.64.0.0/10")
	tailscaleIPv6  = mustParseCIDR("fd7a:115c:a1e0::/48")
)

func mustParseCIDR(s string) *net.IPNet {
	_, ipNet, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return ipNet
}

// validateListenAddr enforces WP-115 / Dev Plan §20.3 / AGENTS.md §5:
// strictly loopback (127.0.0.1 / ::1 / localhost) by default, or Tailscale addresses when
// allowTailnet is true; NEVER wildcard (0.0.0.0 / ::) or public addresses.
func validateListenAddr(addr string, allowTailnet bool) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || strings.TrimSpace(port) == "" {
		return fmt.Errorf("%w: %q", ErrInvalidListenAddr, addr)
	}
	host = strings.TrimSpace(host)
	if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
		return fmt.Errorf("%w: wildcard host %q is forbidden", ErrInvalidListenAddr, host)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("%w: host %q must be a literal loopback or tailnet IP", ErrInvalidListenAddr, host)
	}
	if ip.IsLoopback() {
		return nil
	}
	if allowTailnet && (tailscaleCGNAT.Contains(ip) || tailscaleIPv6.Contains(ip)) {
		return nil
	}
	return fmt.Errorf("%w: non-loopback address %q is not permitted", ErrInvalidListenAddr, addr)
}

// Start opens the TLS 1.3 loopback listener (default 127.0.0.1:8483, or 127.0.0.1:0 in tests),
// serves enrollment and mTLS node channel endpoints, and starts the background liveness evaluator.
func (m *Manager) Start(ctx context.Context) error {
	m.srvMu.Lock()
	if m.closed {
		m.srvMu.Unlock()
		return errors.New("nodes: manager is closed")
	}
	if m.listener != nil {
		m.srvMu.Unlock()
		return errors.New("nodes: listener already started")
	}

	rawLn, err := net.Listen("tcp", m.cfg.ListenAddr)
	if err != nil {
		m.srvMu.Unlock()
		return fmt.Errorf("nodes: listen %s: %w", m.cfg.ListenAddr, err)
	}

	tlsCfg := m.serverTLSConfig()
	tlsLn := tls.NewListener(rawLn, tlsCfg)

	srv := &http.Server{
		Handler:           m.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ConnState:         m.onConnState,
		ErrorLog:          slog.NewLogLogger(m.logger.Handler(), slog.LevelDebug),
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	m.listener = tlsLn
	m.httpServer = srv
	m.boundAddr = rawLn.Addr().String()
	m.bgCancel = bgCancel

	if m.cfg.LivenessTickInterval > 0 {
		m.bgWG.Add(1)
		go m.livenessLoop(bgCtx)
	}
	m.srvMu.Unlock()

	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		if err := srv.Serve(tlsLn); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			m.logger.Error("nodes: TLS server exited with error", "err", err)
		}
	}()

	// Respect caller ctx cancellation only if caller cancels before Start returns (Start itself is sync).
	_ = ctx
	return nil
}

// Close shuts down the TLS listener, closes active node sessions, stops the liveness loop,
// and cleans up any active temporary bundle files.
func (m *Manager) Close(ctx context.Context) error {
	m.srvMu.Lock()
	if m.closed {
		m.srvMu.Unlock()
		return nil
	}
	m.closed = true
	srv := m.httpServer
	ln := m.listener
	cancel := m.bgCancel
	m.httpServer = nil
	m.listener = nil
	m.bgCancel = nil
	m.srvMu.Unlock()

	if cancel != nil {
		cancel()
	}

	// Close all active WebSocket sessions & raw TLS connections.
	m.mu.Lock()
	sessions := make([]*nodeSession, 0, len(m.sessions))
	for id, s := range m.sessions {
		sessions = append(sessions, s)
		delete(m.sessions, id)
	}
	var conns []net.Conn
	for id, set := range m.rawConns {
		for c := range set {
			conns = append(conns, c)
		}
		delete(m.rawConns, id)
	}
	bundles := make([]*BundleArtifact, 0, len(m.activeJobs))
	for _, aj := range m.activeJobs {
		if b := aj.getBundle(); b != nil {
			bundles = append(bundles, b)
		}
	}
	m.mu.Unlock()

	for _, s := range sessions {
		s.close(1001, "hub shutting down")
	}
	for _, c := range conns {
		_ = c.Close()
	}
	for _, b := range bundles {
		CleanupBundle(context.Background(), b)
	}

	var shutdownErr error
	if srv != nil {
		shutCtx := ctx
		if shutCtx == nil {
			var c context.CancelFunc
			shutCtx, c = context.WithTimeout(context.Background(), 5*time.Second)
			defer c()
		}
		shutdownErr = srv.Shutdown(shutCtx)
	} else if ln != nil {
		shutdownErr = ln.Close()
	}

	m.bgWG.Wait()
	return shutdownErr
}

// Handler returns the HTTP mux serving both pinned-TLS enrollment and mTLS node endpoints.
func (m *Manager) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Enrollment endpoints: pinned TLS 1.3 + one-time token (no client cert yet).
		if path == PathRegister || path == PathEnrollAlias {
			m.handleRegister(w, r)
			return
		}

		// Every other endpoint strictly requires verified mTLS client certificate.
		nodeID, certSHA256, ok := m.authenticateMTLSRequest(w, r)
		if !ok {
			return
		}

		switch {
		case path == PathWS || path == PathWSAlias:
			m.handleNodeWS(w, r, nodeID, certSHA256)
		case path == PathRenew:
			m.handleRenew(w, r, nodeID)
		case strings.HasPrefix(path, PathJobsPrefix):
			m.handleJobSideChannel(w, r, nodeID, strings.TrimPrefix(path, PathJobsPrefix))
		case strings.HasPrefix(path, PathJobsAliasPref):
			m.handleJobSideChannel(w, r, nodeID, strings.TrimPrefix(path, PathJobsAliasPref))
		case strings.HasPrefix(path, PathBlobPrefix):
			m.handleBlobGet(w, r, strings.TrimPrefix(path, PathBlobPrefix))
		default:
			writeJSONError(w, http.StatusNotFound, "not_found", "unknown node endpoint")
		}
	})
}

func (m *Manager) serverTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{m.ca.ServerTLSCert()},
		ClientAuth:   tls.RequestClientCert,
		ClientCAs:    m.ca.CertPool(),
		Time:         m.now,
		// Immediately reject revoked, forged, or mismatched client certificates at TLS handshake time.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				// Allowed only for uncertified enrollment endpoints; mTLS routes reject missing certs.
				return nil
			}
			nodeID, certSHA, err := m.ca.VerifyClientCert(cs.PeerCertificates[0])
			if err != nil {
				return err
			}
			return m.verifyNodeCertAllowed(context.Background(), nodeID, certSHA)
		},
	}
}

func (m *Manager) onConnState(c net.Conn, st http.ConnState) {
	tlsConn, ok := c.(*tls.Conn)
	if !ok {
		return
	}
	cs := tlsConn.ConnectionState()
	if len(cs.PeerCertificates) == 0 {
		return
	}
	nodeID := strings.TrimSpace(cs.PeerCertificates[0].Subject.CommonName)
	if nodeID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch st {
	case http.StateActive:
		if m.rawConns[nodeID] == nil {
			m.rawConns[nodeID] = make(map[net.Conn]struct{})
		}
		m.rawConns[nodeID][c] = struct{}{}
	case http.StateClosed, http.StateHijacked:
		if set := m.rawConns[nodeID]; set != nil {
			delete(set, c)
			if len(set) == 0 {
				delete(m.rawConns, nodeID)
			}
		}
	}
}

func (m *Manager) authenticateMTLSRequest(w http.ResponseWriter, r *http.Request) (nodeID string, certSHA256 string, ok bool) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		writeJSONError(w, http.StatusUnauthorized, ReasonClientCertRequired, "mTLS client certificate required")
		return "", "", false
	}
	if m.peerChecker != nil {
		if err := m.peerChecker.CheckPeer(r.Context(), r.RemoteAddr); err != nil {
			writeJSONError(w, http.StatusForbidden, ReasonWhoisTagMissingHTTP, err.Error())
			return "", "", false
		}
	}
	nodeID, certSHA256, err := m.ca.VerifyClientCert(r.TLS.PeerCertificates[0])
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, ReasonCertMismatchHTTP, "invalid client certificate")
		return "", "", false
	}
	if err := m.verifyNodeCertAllowed(r.Context(), nodeID, certSHA256); err != nil {
		if errors.Is(err, ErrNodeRevoked) {
			writeJSONError(w, http.StatusForbidden, ReasonNodeRevokedHTTP, "build node certificate has been revoked")
			return "", "", false
		}
		writeJSONError(w, http.StatusForbidden, ReasonCertMismatchHTTP, "client certificate not authorized for node")
		return "", "", false
	}
	return nodeID, certSHA256, true
}

func (m *Manager) verifyNodeCertAllowed(ctx context.Context, nodeID, certSHA256 string) error {
	sha := strings.ToLower(strings.TrimSpace(certSHA256))
	if sha == "" || strings.TrimSpace(nodeID) == "" {
		return errors.New("nodes: missing node identity or cert fingerprint")
	}

	// Fast path: in-memory revoked cert set.
	m.mu.Lock()
	_, cachedRevoked := m.revokedCerts[sha]
	m.mu.Unlock()
	if cachedRevoked {
		return ErrNodeRevoked
	}

	// Authoritative check in SQLite: both build_node_revoked and build_nodes.
	var (
		inRevokedTable bool
		rowState       string
		rowCertSHA     sql.NullString
		foundRow       bool
	)
	err := m.store.Read(ctx, func(r *store.Reader) error {
		var revNodeID string
		rerr := r.QueryRowContext(ctx, `SELECT COALESCE(node_id, '') FROM build_node_revoked WHERE cert_sha256 = ?`, sha).Scan(&revNodeID)
		if rerr == nil {
			inRevokedTable = true
			return nil
		}
		if !errors.Is(rerr, sql.ErrNoRows) {
			return rerr
		}

		qerr := r.QueryRowContext(ctx, `SELECT state, cert_sha256 FROM build_nodes WHERE id = ?`, nodeID).Scan(&rowState, &rowCertSHA)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		foundRow = true
		return nil
	})
	if err != nil {
		return fmt.Errorf("nodes: verify node cert in store: %w", err)
	}
	if inRevokedTable {
		m.mu.Lock()
		m.revokedCerts[sha] = struct{}{}
		m.mu.Unlock()
		return ErrNodeRevoked
	}
	if !foundRow {
		return ErrNotFound
	}
	if rowState == StateRevoked {
		return ErrNodeRevoked
	}
	storedSHA := strings.ToLower(strings.TrimSpace(rowCertSHA.String))
	if storedSHA == "" || !constantTimeEqualString(storedSHA, sha) {
		return errors.New("nodes: presented client certificate fingerprint does not match registered node")
	}
	return nil
}
