package mcp

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// Operational defaults from Master Plan Part 20 C6 Configuration.
const (
	DefaultListenAddr                     = "127.0.0.1:8481"
	DefaultPath                           = "/mcp"
	DefaultCallsPerMinPerToken            = 120
	DefaultFeishuWritesPerMinPerTok       = 20
	DefaultMaxResultInlineBytes           = 256 * 1024 // 256 KiB (Master Plan C6)
	DefaultOutboxWait                     = 30 * time.Second
	DefaultOutboxPollInterval             = 10 * time.Millisecond
	DefaultMaxRequestBytes          int64 = 4 << 20 // 4 MiB
	DefaultServerName                     = "guildhall-mcp"
	DefaultServerVersion                  = "0.1.0"
	MCPProtocolVersion                    = "2025-03-26"

	// Profile inflight caps from Master Plan Part 20 C6 (`mcp.inflight_max`: 32 / 64 / 96).
	InflightCapLean     = 32
	InflightCapStandard = 64
	InflightCapPlus     = 96
)

// CallerKind identifies the agent caller profile enforced on `tools/list` and `tools/call`
// (Master Plan Part 20 C6: C, D, R, S, X, A).
type CallerKind string

const (
	CallerCoordinator        CallerKind = "coordinator"         // C: Hermes coordinator
	CallerCoder              CallerKind = "coder"               // D: Hermes coder
	CallerReporter           CallerKind = "reporter"            // R: Hermes reporter
	CallerCoordinatorStaging CallerKind = "coordinator-staging" // S: Hermes coordinator-staging
	CallerExecutor           CallerKind = "executor"            // X: Claude Code, Codex, ACP
	CallerAutomation         CallerKind = "automation"          // A: automation runs
)

// Valid reports whether k is one of the six canonical C6 caller kinds.
func (k CallerKind) Valid() bool {
	switch k {
	case CallerCoordinator, CallerCoder, CallerReporter,
		CallerCoordinatorStaging, CallerExecutor, CallerAutomation:
		return true
	default:
		return false
	}
}

// ResolveCallerKind determines the canonical CallerKind purely from the verified server-side
// TurnTokenBinding. Unknown profiles fail closed with an error.
func ResolveCallerKind(b turns.TurnTokenBinding) (CallerKind, error) {
	p := strings.ToLower(strings.TrimSpace(b.Profile))
	p = strings.TrimPrefix(p, "hermes:")
	switch p {
	case "coordinator":
		return CallerCoordinator, nil
	case "coder":
		return CallerCoder, nil
	case "reporter":
		return CallerReporter, nil
	case "coordinator-staging":
		return CallerCoordinatorStaging, nil
	case "executor", "claudecode", "claude_code", "codex", "acp":
		return CallerExecutor, nil
	case "automation":
		return CallerAutomation, nil
	case "":
		backend := strings.ToLower(strings.TrimSpace(b.Backend))
		switch backend {
		case adapters.KindClaudeCode, adapters.KindCodex, adapters.KindACP:
			return CallerExecutor, nil
		case adapters.KindHermes:
			return CallerCoordinator, nil
		default:
			return "", fmt.Errorf("mcp: unable to resolve caller profile from empty profile and backend %q", b.Backend)
		}
	default:
		return "", fmt.Errorf("mcp: unknown caller profile %q", b.Profile)
	}
}

// ProfileInflightCap returns Master Plan C6's `mcp.inflight_max` ceiling for caps (32/64/96).
// Config may lower this value but may NEVER raise it above the hub profile ceiling (Dev Plan §0.2 item 17).
func ProfileInflightCap(caps limits.Caps) int {
	switch caps.Name() {
	case limits.Plus:
		return InflightCapPlus
	case limits.Standard:
		return InflightCapStandard
	default:
		return InflightCapLean
	}
}

// ValidateLoopbackAddr verifies that addr is a valid host:port bound strictly to a loopback
// interface (`127.0.0.1`, `::1`, `localhost`, or any IP where ip.IsLoopback() is true).
// Empty host (":8481"), wildcard ("0.0.0.0:8481", "[::]:8481"), and any LAN/tailnet address
// are strictly refused (Master Plan C6: port 8481 is loopback-only and never externally exposed).
func ValidateLoopbackAddr(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return fmt.Errorf("%w: empty listen address", ErrNonLoopbackAddress)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: invalid address %q: %v", ErrNonLoopbackAddress, addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("%w: port is required in %q", ErrNonLoopbackAddress, addr)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return fmt.Errorf("%w: wildcard host in %q is forbidden", ErrNonLoopbackAddress, addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%w: host %q is not loopback", ErrNonLoopbackAddress, host)
	}
	return nil
}

// KillSwitchState captures Master Plan C6 [V6] proposal P13 kill-switch state.
type KillSwitchState struct {
	On                 bool
	Scope              string // "all" | "project:<id>" | "automation:<id>"
	IncludeBuildIntake bool
	UpdatedAt          int64 // ms UTC
}

// MatchesScope reports whether an active kill switch covers the given project and run/turn IDs.
func (ks KillSwitchState) MatchesScope(projectID, runID, turnID string) bool {
	if !ks.On {
		return false
	}
	scope := strings.TrimSpace(ks.Scope)
	if scope == "" || scope == "all" {
		return true
	}
	if p, ok := strings.CutPrefix(scope, "project:"); ok {
		return p != "" && p == strings.TrimSpace(projectID)
	}
	if a, ok := strings.CutPrefix(scope, "automation:"); ok {
		if a == "" {
			return false
		}
		return a == strings.TrimSpace(runID) || a == strings.TrimSpace(turnID)
	}
	return false
}

// Config configures the Guild Hall MCP server (Master Plan Part 20 C6).
// Caps come from limits.Caps; numeric limits may lower the profile ceiling but never raise it.
type Config struct {
	ListenAddr string      // default "127.0.0.1:8481"; strictly loopback-only
	Path       string      // default "/mcp"
	Caps       limits.Caps // default limits.For(limits.Lean, limits.DiskNormal)

	// Concurrency and rate limits (Master Plan C6).
	InflightMax                int           // <= 0 uses ProfileInflightCap(Caps); clamped to <= profile cap
	CallsPerMinPerToken        int           // default 120
	FeishuWritesPerMinPerToken int           // default 20
	MaxResultInlineBytes       int           // default 256 KiB
	MaxRequestBytes            int64         // default 4 MiB
	OutboxWait                 time.Duration // default 30s
	OutboxPollInterval         time.Duration // default 10ms
	DisableOutboxWait          bool          // if true, outbox tools return immediately in state Planned

	// Server identity returned by MCP `initialize`.
	ServerName    string
	ServerVersion string

	// TokenVerifierAuditsRefusal avoids double-auditing `mcp.token_refused` when the wired
	// TokenVerifier (such as *turns.TokenStore) already writes to the same audit log.
	TokenVerifierAuditsRefusal bool

	// ReadHeaderTimeout bounds HTTP header reading on ListenAndServe (default 10s).
	ReadHeaderTimeout time.Duration

	Logger *slog.Logger
}

func (c Config) withDefaults() (Config, error) {
	if strings.TrimSpace(c.ListenAddr) == "" {
		c.ListenAddr = DefaultListenAddr
	}
	if err := ValidateLoopbackAddr(c.ListenAddr); err != nil {
		return Config{}, err
	}
	if strings.TrimSpace(c.Path) == "" {
		c.Path = DefaultPath
	}
	if !strings.HasPrefix(c.Path, "/") {
		c.Path = "/" + c.Path
	}
	if c.Caps.Name() == "" {
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	profileCap := ProfileInflightCap(c.Caps)
	if c.InflightMax <= 0 || c.InflightMax > profileCap {
		// Dev Plan §0.2 item 17: config may lower a cap, never raise it above the profile ceiling.
		c.InflightMax = profileCap
	}
	if c.CallsPerMinPerToken <= 0 {
		c.CallsPerMinPerToken = DefaultCallsPerMinPerToken
	}
	if c.FeishuWritesPerMinPerToken <= 0 {
		c.FeishuWritesPerMinPerToken = DefaultFeishuWritesPerMinPerTok
	}
	if c.MaxResultInlineBytes <= 0 {
		c.MaxResultInlineBytes = DefaultMaxResultInlineBytes
	}
	if c.MaxRequestBytes <= 0 {
		c.MaxRequestBytes = DefaultMaxRequestBytes
	}
	if c.OutboxWait <= 0 {
		c.OutboxWait = DefaultOutboxWait
	}
	if c.OutboxPollInterval <= 0 {
		c.OutboxPollInterval = DefaultOutboxPollInterval
	}
	if strings.TrimSpace(c.ServerName) == "" {
		c.ServerName = DefaultServerName
	}
	if strings.TrimSpace(c.ServerVersion) == "" {
		c.ServerVersion = DefaultServerVersion
	}
	if c.ReadHeaderTimeout <= 0 {
		c.ReadHeaderTimeout = 10 * time.Second
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	return c, nil
}
