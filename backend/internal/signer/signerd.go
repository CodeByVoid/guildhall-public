package signer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// SignerdOptions configures the signerd Unix-socket daemon (`guild-signer serve`, Dev Plan §21.2, R4).
type SignerdOptions struct {
	SocketPath         string      // defaults to DefaultSignerdSocketPath
	SocketMode         os.FileMode // defaults to 0600 (0660 for guildsign:guildsock in production)
	AllowedPeerUID     *uint32     // optional peer UID enforcement (LOCAL_PEERCRED / SO_PEERCRED)
	Engine             *Engine
	SkipStartupRecover bool // default false: runs CleanupAllInterrupted on startup (Dev Plan §21.7.7)
	Logger             *slog.Logger
}

// SignerdServer serves prepare, cleanup, and recover requests over a local Unix domain socket.
type SignerdServer struct {
	path           string
	listener       net.Listener
	httpSrv        *http.Server
	engine         *Engine
	allowedPeerUID *uint32
	logger         *slog.Logger
	startupRecover *RecoveryResult

	closeOnce sync.Once
}

// StartSignerd runs startup recovery (unless skipped) and starts listening on opts.SocketPath.
func StartSignerd(ctx context.Context, opts SignerdOptions) (*SignerdServer, error) {
	if opts.Engine == nil {
		return nil, wrapWireError(ErrInvalidArgument, "signerd requires a signer Engine", nil)
	}
	sockPath := strings.TrimSpace(opts.SocketPath)
	if sockPath == "" {
		sockPath = DefaultSignerdSocketPath
	}
	cleanPath := filepath.Clean(sockPath)
	mode := opts.SocketMode
	if mode == 0 {
		mode = 0o600
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	var startupRec *RecoveryResult
	if !opts.SkipStartupRecover {
		rec, err := opts.Engine.CleanupAllInterrupted(ctx)
		startupRec = rec
		if err != nil {
			logger.Error("signerd startup recovery reported incomplete cleanup", "err", err)
		}
	}

	if err := os.MkdirAll(filepath.Dir(cleanPath), 0o750); err != nil {
		return nil, fmt.Errorf("signer: create signerd socket dir: %w", err)
	}
	if info, err := os.Lstat(cleanPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("signer: signerd socket path %s exists and is not a Unix socket", cleanPath)
		}
		if err := os.Remove(cleanPath); err != nil {
			return nil, fmt.Errorf("signer: remove stale signerd socket %s: %w", cleanPath, err)
		}
	}

	ln, err := net.Listen("unix", cleanPath)
	if err != nil {
		return nil, fmt.Errorf("signer: listen signerd unix socket %s: %w", cleanPath, err)
	}
	if err := os.Chmod(cleanPath, mode); err != nil {
		_ = ln.Close()
		_ = os.Remove(cleanPath)
		return nil, fmt.Errorf("signer: chmod %04o signerd socket %s: %w", mode, cleanPath, err)
	}

	s := &SignerdServer{
		path:           cleanPath,
		listener:       ln,
		engine:         opts.Engine,
		allowedPeerUID: opts.AllowedPeerUID,
		logger:         logger,
		startupRecover: startupRec,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /signerd/v1/health", s.handleHealth)
	mux.HandleFunc("POST /signerd/v1/prepare", s.handlePrepare)
	mux.HandleFunc("POST /signerd/v1/cleanup", s.handleCleanup)
	mux.HandleFunc("POST /signerd/v1/recover", s.handleRecover)

	var handler http.Handler = mux
	if s.allowedPeerUID != nil {
		expectedUID := *s.allowedPeerUID
		s.listener = &peerAuthListener{
			Listener:    ln,
			expectedUID: expectedUID,
			logger:      logger,
		}
	}

	s.httpSrv = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := s.httpSrv.Serve(s.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("signerd socket server exited with error", "socket", cleanPath, "err", err)
		}
	}()
	return s, nil
}

// Path returns the bound Unix domain socket path.
func (s *SignerdServer) Path() string { return s.path }

// StartupRecovery returns the RecoveryResult from signerd startup (nil if skipped).
func (s *SignerdServer) StartupRecovery() *RecoveryResult { return s.startupRecover }

// Close gracefully shuts down signerd and removes its Unix socket file.
func (s *SignerdServer) Close(ctx context.Context) error {
	var retErr error
	s.closeOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := s.httpSrv.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			retErr = errors.Join(retErr, err)
		}
		_ = s.listener.Close()
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	})
	return retErr
}

func (s *SignerdServer) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeSignerJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "guild-signerd"})
}

func (s *SignerdServer) handlePrepare(w http.ResponseWriter, r *http.Request) {
	var req PrepareRequest
	if err := decodeLimitedJSON(r, 1<<20, &req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	res, err := s.engine.Prepare(r.Context(), req)
	if err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, res)
}

func (s *SignerdServer) handleCleanup(w http.ResponseWriter, r *http.Request) {
	var req CleanupRequest
	if err := decodeLimitedJSON(r, 256*1024, &req); err != nil {
		writeSignerHTTPError(w, err)
		return
	}
	res, err := s.engine.Cleanup(r.Context(), req)
	if err != nil {
		// Return structured CleanupResult alongside HTTP 500 when cleanup_incomplete.
		if res != nil {
			writeSignerJSON(w, http.StatusInternalServerError, res)
			return
		}
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, res)
}

func (s *SignerdServer) handleRecover(w http.ResponseWriter, r *http.Request) {
	res, err := s.engine.CleanupAllInterrupted(r.Context())
	if err != nil {
		if res != nil {
			writeSignerJSON(w, http.StatusInternalServerError, res)
			return
		}
		writeSignerHTTPError(w, err)
		return
	}
	writeSignerJSON(w, http.StatusOK, res)
}

// peerAuthListener checks the connecting Unix peer UID via LOCAL_PEERCRED / SO_PEERCRED.
type peerAuthListener struct {
	net.Listener
	expectedUID uint32
	logger      *slog.Logger
}

func (l *peerAuthListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uid, uerr := peerUIDFromConn(conn)
		if uerr != nil || uid != l.expectedUID {
			l.logger.Warn("signerd rejected unauthorized unix socket peer", "expected_uid", l.expectedUID, "err", uerr)
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

// SignerdClient sends prepare, cleanup, and recover requests to a running `guild-signer serve` daemon.
type SignerdClient struct {
	socketPath string
	httpClient *http.Client
}

// NewSignerdClient constructs a Unix-socket client targeting socketPath.
func NewSignerdClient(socketPath string) *SignerdClient {
	clean := filepath.Clean(strings.TrimSpace(socketPath))
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", clean)
		},
	}
	return &SignerdClient{
		socketPath: clean,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   60 * time.Second,
		},
	}
}

// Health pings signerd's health endpoint.
func (c *SignerdClient) Health(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/signerd/v1/health", nil, nil)
}

// Prepare calls POST /signerd/v1/prepare.
func (c *SignerdClient) Prepare(ctx context.Context, req PrepareRequest) (*PrepareResult, error) {
	var res PrepareResult
	if err := c.do(ctx, http.MethodPost, "/signerd/v1/prepare", req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// Cleanup calls POST /signerd/v1/cleanup.
func (c *SignerdClient) Cleanup(ctx context.Context, req CleanupRequest) (*CleanupResult, error) {
	var res CleanupResult
	if err := c.do(ctx, http.MethodPost, "/signerd/v1/cleanup", req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// Recover calls POST /signerd/v1/recover.
func (c *SignerdClient) Recover(ctx context.Context) (*RecoveryResult, error) {
	var res RecoveryResult
	if err := c.do(ctx, http.MethodPost, "/signerd/v1/recover", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *SignerdClient) do(ctx context.Context, method, path string, body any, dst any) error {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://signerd.local"+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("signer: signerd call %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(respBytes, &errObj)
		if errObj.Reason != "" || errObj.Message != "" {
			return &WireError{
				Code:    connectCodeFromHTTPStatus(resp.StatusCode),
				Reason:  errObj.Reason,
				Message: errObj.Message,
			}
		}
		return fmt.Errorf("signer: signerd %s failed with HTTP %d", path, resp.StatusCode)
	}
	if dst != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, dst); err != nil {
			return fmt.Errorf("signer: decode signerd response: %w", err)
		}
	}
	return nil
}
