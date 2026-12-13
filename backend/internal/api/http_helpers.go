package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// HealthConfig configures the /healthz HTTP handler helper.
type HealthConfig struct {
	BootID     string
	Version    string
	Store      *store.Store
	Check      func(ctx context.Context) error // optional override; defaults to SELECT 1 on Store
	Recovering func() bool
	Logger     *slog.Logger
}

// HealthResponse is the JSON payload returned by GET /healthz.
type HealthResponse struct {
	Status     string `json:"status"`
	BootID     string `json:"boot_id,omitempty"`
	Version    string `json:"version,omitempty"`
	Recovering bool   `json:"recovering,omitempty"`
}

// NewHealthHandler returns an http.Handler for GET /healthz. It answers 200 OK when the store
// serves reads (or 503 Service Unavailable if the store check fails).
func NewHealthHandler(cfg HealthConfig) http.Handler {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()

		resp := HealthResponse{
			Status:  "ok",
			BootID:  cfg.BootID,
			Version: cfg.Version,
		}
		code := http.StatusOK

		var checkErr error
		switch {
		case cfg.Check != nil:
			checkErr = cfg.Check(ctx)
		case cfg.Store != nil:
			checkErr = cfg.Store.Read(ctx, func(rd *store.Reader) error {
				var one int
				return rd.QueryRowContext(ctx, "SELECT 1").Scan(&one)
			})
		}
		if checkErr != nil {
			log.Warn("healthz: store read failed", "err", checkErr)
			resp.Status = "unavailable"
			code = http.StatusServiceUnavailable
		} else if cfg.Recovering != nil && cfg.Recovering() {
			resp.Status = "recovering"
			resp.Recovering = true
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
}

// tailscaleServeAndProxyHeaders are headers added by Tailscale Serve or reverse proxies.
// Master Plan C1 refuses /local-admin whenever any of these headers is present.
var tailscaleServeAndProxyHeaders = []string{
	"Tailscale-User-Login",
	"Tailscale-User-Name",
	"Tailscale-User-Profile-Pic",
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Real-IP",
	"Forwarded",
}

// LocalAdminGuard refuses requests that arrived through Tailscale Serve or any forwarding proxy
// (Master Plan C1: /local-admin is loopback-only and must reject any request carrying Serve or
// forwarding headers).
func LocalAdminGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range tailscaleServeAndProxyHeaders {
			if r.Header.Get(h) != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"permission_denied","reason":"role","message":"local-admin is refused for forwarded requests"}` + "\n"))
				return
			}
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err == nil && host != "" {
			if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"permission_denied","reason":"role","message":"local-admin requires loopback"}` + "\n"))
				return
			}
		}
		if next != nil {
			next.ServeHTTP(w, r)
		}
	})
}

// ValidateLoopbackAddr checks that addr is a valid loopback host:port (AGENTS.md: no public listener).
func ValidateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("api: invalid listen addr %q: %w", addr, err)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 {
		return fmt.Errorf("api: invalid port in %q", addr)
	}
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("api: %q is not a loopback address (hub has no public listener)", addr)
		}
	}
	return nil
}

// NewHTTPServer builds an *http.Server bound strictly to a loopback address with both HTTP/1.1
// and unencrypted HTTP/2 (h2c) enabled for Tailscale Serve forwarding (Master Plan C1).
func NewHTTPServer(addr string, handler http.Handler) (*http.Server, error) {
	if err := ValidateLoopbackAddr(addr); err != nil {
		return nil, err
	}
	protos := new(http.Protocols)
	protos.SetHTTP1(true)
	protos.SetUnencryptedHTTP2(true)
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		Protocols:         protos,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}, nil
}
