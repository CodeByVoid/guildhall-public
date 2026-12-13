package metrics

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"
)

// DefaultAddr is the loopback Prometheus metrics endpoint (R56, Master Plan C24, AGENTS.md).
const DefaultAddr = "127.0.0.1:9480"

// ContentTypePrometheus is Prometheus text exposition format 0.0.4.
const ContentTypePrometheus = "text/plain; version=0.0.4; charset=utf-8"

// ErrNonLoopback is returned when a non-loopback listen address is supplied.
var ErrNonLoopback = errors.New("metrics: listen address must be loopback only (never expose metrics externally)")

// ValidateLoopbackAddr checks that addr is host:port with a loopback host (127.0.0.0/8, ::1 or localhost).
func ValidateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: %q: %v", ErrNonLoopback, addr, err)
	}
	if host == "" {
		return fmt.Errorf("%w: %q has empty host", ErrNonLoopback, addr)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 {
		return fmt.Errorf("metrics: invalid port in %q", addr)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("%w: %q", ErrNonLoopback, addr)
	}
	return nil
}

// Server serves Registry on a strictly loopback HTTP listener at GET /metrics.
type Server struct {
	addr   string
	reg    *Registry
	logger *slog.Logger
	srv    *http.Server
	ln     net.Listener
}

// NewServer constructs a metrics HTTP server bound to addr (default DefaultAddr if empty).
// Non-loopback addresses are refused immediately with ErrNonLoopback.
func NewServer(addr string, reg *Registry, logger *slog.Logger) (*Server, error) {
	if addr == "" {
		addr = DefaultAddr
	}
	if err := ValidateLoopbackAddr(addr); err != nil {
		return nil, err
	}
	if reg == nil {
		return nil, errors.New("metrics: registry is required")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{addr: addr, reg: reg, logger: logger}
	s.srv = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       time.Minute,
	}
	return s, nil
}

// Handler returns the HTTP handler serving GET/HEAD /metrics.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", s.handleMetrics)
	return mux
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var buf bytes.Buffer
	if err := s.reg.WriteText(&buf); err != nil {
		s.logger.Error("metrics render failed", "err", err)
		http.Error(w, "metrics render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", ContentTypePrometheus)
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(buf.Bytes()); err != nil {
		s.logger.Warn("metrics write failed", "err", err)
	}
}

// Start binds the loopback TCP listener and starts serving in the background.
// Call Shutdown to stop cleanly.
func (s *Server) Start() (net.Addr, error) {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return nil, fmt.Errorf("metrics: listen %s: %w", s.addr, err)
	}
	s.ln = ln
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("metrics server stopped unexpectedly", "err", err)
		}
	}()
	return ln.Addr(), nil
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.srv == nil {
		return nil
	}
	return s.srv.Shutdown(ctx)
}
