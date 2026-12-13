package scale

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// StoreDriver selects the database backend behind internal/store interfaces (WP-402).
type StoreDriver string

const (
	StoreDriverSQLite   StoreDriver = "sqlite"
	StoreDriverPostgres StoreDriver = "postgres"
)

// ControlTopologyConfig describes the WP-402 deployment topology and control-machine settings.
type ControlTopologyConfig struct {
	Topology                  TopologyMode `yaml:"topology" json:"topology"`                             // "all_in_one" | "control_only"
	LocalBuildSlots           int          `yaml:"local_build_slots" json:"local_build_slots"`           // 0 in control_only; 1 in all_in_one
	HTTPAddr                  string       `yaml:"http_addr" json:"http_addr"`                           // loopback only (Tailscale Serve)
	MetricsListen             string       `yaml:"metrics_listen" json:"metrics_listen"`                 // loopback only (127.0.0.1:9480)
	StoreDriver               StoreDriver  `yaml:"store_driver" json:"store_driver"`                     // "sqlite" | "postgres"
	PostgresDSN               string       `yaml:"postgres_dsn,omitempty" json:"postgres_dsn,omitempty"` // non-secret DSN only (no inline password)
	PostgresPasswordSecretRef string       `yaml:"postgres_password_secret_ref,omitempty" json:"postgres_password_secret_ref,omitempty"`
	RequireExternalBuilders   bool         `yaml:"require_external_builders" json:"require_external_builders"`
}

// DefaultControlOnlyConfig returns a valid baseline `topology: control_only` configuration.
func DefaultControlOnlyConfig() ControlTopologyConfig {
	return ControlTopologyConfig{
		Topology:                TopologyControlOnly,
		LocalBuildSlots:         0,
		HTTPAddr:                "127.0.0.1:8480",
		MetricsListen:           "127.0.0.1:9480",
		StoreDriver:             StoreDriverSQLite,
		RequireExternalBuilders: true,
	}
}

// ControlMemoryBudget describes the control-plane RAM allocation derived strictly from profile.Caps
// (AGENTS.md §3: caps come only from profile.Caps; config may lower a cap, never raise it).
type ControlMemoryBudget struct {
	Profile                  limits.Name
	Topology                 TopologyMode
	GoMemLimitBytes          uint64 // caps.GoMemLimitBytes()
	SQLiteCacheBytes         uint64 // caps.SQLiteCacheBytes()
	SQLiteMmapBytes          uint64 // caps.SQLiteMmapBytes()
	ControlPlaneBytes        uint64 // GoMemLimitBytes + SQLiteCacheBytes + SQLiteMmapBytes
	BuildSlotBytes           uint64 // 0 in control_only; caps.BuildSlotBytes() in all_in_one
	ReclaimedBuildBytes      uint64 // caps.BuildSlotBytes() + caps.WindowsVMRAMBytes() reclaimed when control_only
	AllowLocalHeavyBuilds    bool   // false in control_only
	AllowLocalStandardBuilds bool   // false in control_only
	AllowLocalLightBuilds    bool   // false in control_only
	MaxConcurrentAgentTurns  int    // strictly <= caps.AgentTurnsTotal()
	MaxHermesProcesses       int    // strictly <= caps.HermesProcesses()
}

// TopologyValidation reports the validated configuration, warnings, and derived memory budget.
type TopologyValidation struct {
	Valid        bool
	Topology     TopologyMode
	Warnings     []string
	MemoryBudget ControlMemoryBudget
}

// ValidateControlTopology validates cfg against V6 invariants (loopback-only listeners, no raw
// secrets in config, <=1 hub slot in all_in_one, 0 local build slots in control_only, and
// profile.Caps memory bounds) and external builder availability.
func ValidateControlTopology(
	cfg ControlTopologyConfig,
	caps limits.Caps,
	poolNodes []PoolNode,
	cloudRunners []buildq.CloudRunnerInfo,
) (TopologyValidation, error) {
	if cfg.Topology == "" {
		cfg.Topology = TopologyAllInOne
	}
	if cfg.StoreDriver == "" {
		cfg.StoreDriver = StoreDriverSQLite
	}

	var errs []error
	if !cfg.Topology.Valid() {
		errs = append(errs, fmt.Errorf("topology: %q must be %q or %q", cfg.Topology, TopologyAllInOne, TopologyControlOnly))
	}

	// Enforce hub build slot bounds: 0 for control_only, 0..1 for all_in_one (never > 1, D7).
	switch cfg.Topology {
	case TopologyControlOnly:
		if cfg.LocalBuildSlots != 0 {
			errs = append(errs, fmt.Errorf("local_build_slots: must be 0 when topology is %q (got %d)", TopologyControlOnly, cfg.LocalBuildSlots))
		}
	case TopologyAllInOne:
		if cfg.LocalBuildSlots < 0 || cfg.LocalBuildSlots > 1 {
			errs = append(errs, fmt.Errorf("local_build_slots: must be 0 or 1 in %q topology (got %d; hub runs at most 1 build job)", TopologyAllInOne, cfg.LocalBuildSlots))
		}
	}

	// Tailscale-only invariant: no public HTTP or metrics listener (AGENTS.md §5).
	if cfg.HTTPAddr != "" {
		if err := validateLoopback("http_addr", cfg.HTTPAddr); err != nil {
			errs = append(errs, err)
		}
	}
	if cfg.MetricsListen != "" {
		if err := validateLoopback("metrics_listen", cfg.MetricsListen); err != nil {
			errs = append(errs, err)
		}
	}

	// Database driver validation (SQLite default; PostgreSQL optional in Phase 4 behind internal/store).
	switch cfg.StoreDriver {
	case StoreDriverSQLite:
		// Valid default.
	case StoreDriverPostgres:
		if err := validatePostgresConfig(cfg.PostgresDSN, cfg.PostgresPasswordSecretRef); err != nil {
			errs = append(errs, err)
		}
	default:
		errs = append(errs, fmt.Errorf("store_driver: %q must be %q or %q", cfg.StoreDriver, StoreDriverSQLite, StoreDriverPostgres))
	}

	// Count online/registered external builders.
	onlineNodes := 0
	trustedSigningNodes := 0
	for _, n := range poolNodes {
		if n.Info.IsRegistered() {
			onlineNodes++
			if n.Info.CanSign() && !strings.EqualFold(n.Info.OS, "linux") {
				trustedSigningNodes++
			}
		}
	}
	enabledCloud := 0
	for _, r := range cloudRunners {
		if r.Enabled {
			enabledCloud++
		}
	}

	var warnings []string
	if cfg.Topology == TopologyControlOnly {
		if onlineNodes == 0 && enabledCloud == 0 {
			if cfg.RequireExternalBuilders {
				errs = append(errs, errors.New("topology control_only requires at least one registered build node or enabled cloud runner"))
			} else {
				warnings = append(warnings, "control_only_no_external_builders")
			}
		}
		if trustedSigningNodes == 0 {
			warnings = append(warnings, "control_only_no_trusted_signing_node")
		}
	}

	if len(errs) > 0 {
		return TopologyValidation{Valid: false, Topology: cfg.Topology},
			wrapWire(ErrInvalidTopology, errors.Join(errs...).Error(), errors.Join(errs...))
	}

	budget := DeriveControlMemoryBudget(cfg.Topology, caps)
	return TopologyValidation{
		Valid:        true,
		Topology:     cfg.Topology,
		Warnings:     warnings,
		MemoryBudget: budget,
	}, nil
}

// DeriveControlMemoryBudget computes the control-plane memory budget strictly from profile.Caps.
// In `control_only` mode, BuildSlotBytes is 0 and local build flags are all false so 100% of the
// control machine's budgeted RAM is dedicated to guildd + Hermes + database without raising any
// cap above profile.Caps.
func DeriveControlMemoryBudget(mode TopologyMode, caps limits.Caps) ControlMemoryBudget {
	controlBytes := caps.GoMemLimitBytes() + caps.SQLiteCacheBytes() + caps.SQLiteMmapBytes()

	if mode == TopologyControlOnly {
		return ControlMemoryBudget{
			Profile:                  caps.Name(),
			Topology:                 TopologyControlOnly,
			GoMemLimitBytes:          caps.GoMemLimitBytes(),
			SQLiteCacheBytes:         caps.SQLiteCacheBytes(),
			SQLiteMmapBytes:          caps.SQLiteMmapBytes(),
			ControlPlaneBytes:        controlBytes,
			BuildSlotBytes:           0,
			ReclaimedBuildBytes:      caps.BuildSlotBytes() + caps.WindowsVMRAMBytes(),
			AllowLocalHeavyBuilds:    false,
			AllowLocalStandardBuilds: false,
			AllowLocalLightBuilds:    false,
			MaxConcurrentAgentTurns:  caps.AgentTurnsTotal(),
			MaxHermesProcesses:       caps.HermesProcesses(),
		}
	}

	return ControlMemoryBudget{
		Profile:                  caps.Name(),
		Topology:                 TopologyAllInOne,
		GoMemLimitBytes:          caps.GoMemLimitBytes(),
		SQLiteCacheBytes:         caps.SQLiteCacheBytes(),
		SQLiteMmapBytes:          caps.SQLiteMmapBytes(),
		ControlPlaneBytes:        controlBytes,
		BuildSlotBytes:           caps.BuildSlotBytes(),
		ReclaimedBuildBytes:      0,
		AllowLocalHeavyBuilds:    !caps.RouteHeavyOffHub(),
		AllowLocalStandardBuilds: true,
		AllowLocalLightBuilds:    true,
		MaxConcurrentAgentTurns:  caps.AgentTurnsTotal(),
		MaxHermesProcesses:       caps.HermesProcesses(),
	}
}

// ControlPlaneWiring binds validated topology config, profile.Caps, and NodePoolBalancer into one
// runtime coordinator enforcing zero local builds in `control_only` mode.
type ControlPlaneWiring struct {
	Config        ControlTopologyConfig
	Validation    TopologyValidation
	Balancer      *NodePoolBalancer
	HubBuildSlots int
}

// NewControlPlaneWiring validates cfg against caps and wires balancer to enforce cfg.Topology.
func NewControlPlaneWiring(
	cfg ControlTopologyConfig,
	caps limits.Caps,
	balancer *NodePoolBalancer,
	poolNodes []PoolNode,
	cloudRunners []buildq.CloudRunnerInfo,
) (*ControlPlaneWiring, error) {
	if balancer == nil {
		return nil, wrapWire(ErrInvalidArgument, "node pool balancer is required", nil)
	}
	val, err := ValidateControlTopology(cfg, caps, poolNodes, cloudRunners)
	if err != nil {
		return nil, err
	}
	if err := balancer.SetTopology(cfg.Topology); err != nil {
		return nil, err
	}
	hubSlots := cfg.LocalBuildSlots
	if cfg.Topology == TopologyControlOnly {
		hubSlots = 0
		balancer.SetHubEnabled(false)
	} else {
		balancer.SetHubEnabled(hubSlots > 0)
	}
	return &ControlPlaneWiring{
		Config:        cfg,
		Validation:    val,
		Balancer:      balancer,
		HubBuildSlots: hubSlots,
	}, nil
}

// DispatchBuild routes a build job through the topology-configured balancer.
// In `control_only` mode, it guarantees Placement.Target != TargetHub.
func (w *ControlPlaneWiring) DispatchBuild(job *buildq.Job) (Placement, error) {
	p, err := w.Balancer.SelectAndReserve(job)
	if err != nil {
		return Placement{}, err
	}
	if w.Config.Topology == TopologyControlOnly && p.Target == TargetHub {
		w.Balancer.ReleaseSlot(p, false)
		return Placement{}, wrapWire(ErrInvalidTopology, "control_only invariant violation: attempted local hub build dispatch", nil)
	}
	return p, nil
}

// ReleaseBuild releases a build placement back to the pool balancer.
func (w *ControlPlaneWiring) ReleaseBuild(p Placement, succeeded bool) {
	w.Balancer.ReleaseSlot(p, succeeded)
}

func validateLoopback(key, addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("%s: %q: %w", key, addr, err)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 0 || p > 65535 {
		return fmt.Errorf("%s: %q: port must be 0..65535", key, addr)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("%s: %q must bind loopback only (no public listener)", key, addr)
	}
	return nil
}

func validatePostgresConfig(dsn, secretRef string) error {
	raw := strings.TrimSpace(dsn)
	if raw == "" {
		return errors.New("postgres_dsn: required when store_driver is postgres")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return errors.New("postgres_dsn: must be a valid postgres:// or postgresql:// URI")
	}
	// Secrets invariant (AGENTS.md §5): credentials MUST NEVER be embedded inline in config DSNs.
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			return errors.New("postgres_dsn: inline password forbidden; pass credentials via postgres_password_secret_ref")
		}
	}
	if strings.TrimSpace(secretRef) == "" {
		return errors.New("postgres_password_secret_ref: required when store_driver is postgres (reference secrets/ only)")
	}
	host := u.Hostname()
	isLoopback := host == "localhost"
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		isLoopback = true
	}
	if !isLoopback {
		sslMode := strings.ToLower(strings.TrimSpace(u.Query().Get("sslmode")))
		if sslMode != "require" && sslMode != "verify-ca" && sslMode != "verify-full" {
			return fmt.Errorf("postgres_dsn: non-loopback PostgreSQL requires sslmode=require|verify-ca|verify-full (got %q)", sslMode)
		}
	}
	return nil
}
