package scale

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

// TopologyMode selects how the hub control plane and build execution slots are arranged (WP-402).
type TopologyMode string

const (
	// TopologyAllInOne runs guildd, Hermes, SQLite, and at most 1 local hub build slot plus
	// optional remote build nodes and cloud runners (Phases 0–3 default).
	TopologyAllInOne TopologyMode = "all_in_one"
	// TopologyControlOnly runs a dedicated control machine (guildd + Hermes + database) with
	// ZERO local build execution; all builds route to remote build nodes or enabled cloud runners.
	TopologyControlOnly TopologyMode = "control_only"
)

// Valid reports whether m is a recognized topology mode.
func (m TopologyMode) Valid() bool {
	return m == TopologyAllInOne || m == TopologyControlOnly
}

// MinNodeDiskFreePercent is the hard R26 disk headroom floor (disk >= 85% full blocks dispatch).
const MinNodeDiskFreePercent = 15.0

// PoolWeights tunes weighted affinity scoring across heterogeneous build nodes.
type PoolWeights struct {
	ProjectAffinity    float64 // bonus when node recently built job.ProjectID (warm cache)
	DiskHeadroom       float64 // scales with free disk above the 15% floor
	HealthScore        float64 // scales with node health score (0..100)
	QueueDepth         float64 // penalizes nodes with pending backlog depth
	CapabilityFit      float64 // prefers tighter capability fit (preserves specialist nodes)
	LoadBalancePenalty float64 // gentle spread factor across equal nodes to avoid hot-spotting
}

// DefaultPoolWeights returns balanced WP-402 scheduling weights.
func DefaultPoolWeights() PoolWeights {
	return PoolWeights{
		ProjectAffinity:    30.0,
		DiskHeadroom:       25.0,
		HealthScore:        25.0,
		QueueDepth:         20.0,
		CapabilityFit:      10.0,
		LoadBalancePenalty: 2.0,
	}
}

// PoolNode represents one registered heterogeneous build node managed by NodePoolBalancer.
type PoolNode struct {
	Info            buildq.NodeInfo
	DiskFreePercent float64          // 0..100 (<= 15 triggers disk-low exclusion)
	HealthScore     float64          // 0..100 (default 100 when <= 0 and healthy)
	PendingDepth    int              // queued local/pinned backlog depth
	WarmProjects    map[string]int64 // project_id -> last build completion ms UTC
	CompletedCount  int64
	FailedCount     int64
}

// PlacementTarget classifies where a job was placed by NodePoolBalancer.
type PlacementTarget string

const (
	TargetHub   PlacementTarget = "hub"
	TargetNode  PlacementTarget = "node"
	TargetCloud PlacementTarget = "cloud"
)

// Placement is an atomic slot reservation returned by SelectAndReserve.
// Callers MUST call ReleaseSlot(placement, succeeded) when the job completes.
type Placement struct {
	JobID         string
	ProjectID     string
	Target        PlacementTarget
	Route         string // "hub" | "node:<id>" | "cloud:<id>"
	NodeID        string
	NodeName      string
	CloudRunnerID string
	Score         float64
	Reasons       []string
	ReservedAt    int64
}

// PoolStats reports live and cumulative concurrency and load-balancing metrics.
type PoolStats struct {
	Topology             TopologyMode
	ActiveHubJobs        int
	MaxConcurrentHub     int
	HubDispatches        int64
	ActiveNodeJobs       map[string]string
	MaxConcurrentPerNode map[string]int
	DispatchesByNode     map[string]int64
	CloudDispatches      map[string]int64
	DoubleBookViolations int64
	TotalDispatches      int64
}

// BalancerOptions configures NodePoolBalancer.
type BalancerOptions struct {
	Topology        TopologyMode // defaults to TopologyAllInOne
	HubEnabled      *bool        // nil => true for all_in_one, false for control_only
	HubWindowsVM    bool         // true only on >= 16 GB + disk-normal with Windows VM installed
	Weights         PoolWeights
	WarmAffinityTTL time.Duration // defaults to 6h
	Now             func() time.Time
}

// NodePoolBalancer schedules build jobs across N heterogeneous macOS, Windows, and Linux build
// nodes (plus optional cloud runners and hub slot) using weighted affinity scoring while strictly
// enforcing the 1-slot-per-node and <=1-slot-on-hub invariants (WP-402, R7, R9, R27).
type NodePoolBalancer struct {
	mu              sync.Mutex
	topology        TopologyMode
	hubEnabled      bool
	hubWindowsVM    bool
	weights         PoolWeights
	warmAffinityTTL time.Duration
	now             func() time.Time

	nodes   map[string]*PoolNode
	runners map[string]buildq.CloudRunnerInfo

	hubActiveJob     string
	maxConcurrentHub int
	hubDispatches    int64

	activeByNode         map[string]string
	maxConcurrentPerNode map[string]int
	dispatchesByNode     map[string]int64

	activeByCloud   map[string]map[string]struct{}
	cloudDispatches map[string]int64

	doubleBookViolations int64
	totalDispatches      int64
}

// NewNodePoolBalancer constructs a concurrency-safe NodePoolBalancer.
func NewNodePoolBalancer(opts BalancerOptions) *NodePoolBalancer {
	topo := opts.Topology
	if topo == "" {
		topo = TopologyAllInOne
	}
	hubEnabled := topo == TopologyAllInOne
	if opts.HubEnabled != nil {
		hubEnabled = *opts.HubEnabled && topo != TopologyControlOnly
	}
	w := opts.Weights
	if w.ProjectAffinity == 0 && w.DiskHeadroom == 0 && w.HealthScore == 0 && w.QueueDepth == 0 {
		w = DefaultPoolWeights()
	}
	ttl := opts.WarmAffinityTTL
	if ttl <= 0 {
		ttl = 6 * time.Hour
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &NodePoolBalancer{
		topology:             topo,
		hubEnabled:           hubEnabled,
		hubWindowsVM:         opts.HubWindowsVM && hubEnabled,
		weights:              w,
		warmAffinityTTL:      ttl,
		now:                  nowFn,
		nodes:                make(map[string]*PoolNode),
		runners:              make(map[string]buildq.CloudRunnerInfo),
		activeByNode:         make(map[string]string),
		maxConcurrentPerNode: make(map[string]int),
		dispatchesByNode:     make(map[string]int64),
		activeByCloud:        make(map[string]map[string]struct{}),
		cloudDispatches:      make(map[string]int64),
	}
}

// SetTopology updates the active topology mode. Switching to TopologyControlOnly immediately
// disables local hub build slots (0 builds routed to hub).
func (b *NodePoolBalancer) SetTopology(mode TopologyMode) error {
	if !mode.Valid() {
		return wrapWire(ErrInvalidTopology, fmt.Sprintf("unknown topology mode %q", mode), nil)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.topology = mode
	if mode == TopologyControlOnly {
		b.hubEnabled = false
		b.hubWindowsVM = false
	}
	return nil
}

// SetHubEnabled enables or disables local hub build execution (always false in control_only).
func (b *NodePoolBalancer) SetHubEnabled(enabled bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.topology == TopologyControlOnly {
		b.hubEnabled = false
		b.hubWindowsVM = false
		return
	}
	b.hubEnabled = enabled
}

// RegisterNode adds or updates a build node in the pool.
func (b *NodePoolBalancer) RegisterNode(n PoolNode) error {
	id := strings.TrimSpace(n.Info.ID)
	if id == "" {
		return wrapWire(ErrInvalidArgument, "node ID is required", nil)
	}
	cp := n
	cp.Info.ID = id
	cp.Info.Capabilities = append([]string(nil), n.Info.Capabilities...)
	cp.Info.Labels = append([]string(nil), n.Info.Labels...)
	cp.Info.Kinds = append([]buildq.Kind(nil), n.Info.Kinds...)
	if cp.HealthScore <= 0 {
		cp.HealthScore = 100.0
	}
	if cp.HealthScore > 100.0 {
		cp.HealthScore = 100.0
	}
	if cp.DiskFreePercent <= 0 && !cp.Info.DiskLow {
		cp.DiskFreePercent = 50.0
	}
	if cp.WarmProjects == nil {
		cp.WarmProjects = make(map[string]int64)
	} else {
		warm := make(map[string]int64, len(cp.WarmProjects))
		for k, v := range cp.WarmProjects {
			warm[k] = v
		}
		cp.WarmProjects = warm
	}

	b.mu.Lock()
	b.nodes[id] = &cp
	b.mu.Unlock()
	return nil
}

// RemoveNode removes a node from future scheduling.
func (b *NodePoolBalancer) RemoveNode(nodeID string) {
	b.mu.Lock()
	delete(b.nodes, strings.TrimSpace(nodeID))
	b.mu.Unlock()
}

// RegisterCloudRunner adds or updates an enabled cloud runner fallback in the pool.
func (b *NodePoolBalancer) RegisterCloudRunner(r buildq.CloudRunnerInfo) error {
	id := strings.TrimSpace(r.ID)
	if id == "" {
		id = strings.TrimSpace(r.Name)
	}
	if id == "" {
		return wrapWire(ErrInvalidArgument, "cloud runner ID or name is required", nil)
	}
	r.ID = id
	b.mu.Lock()
	b.runners[id] = r
	b.mu.Unlock()
	return nil
}

// SelectAndReserve atomically picks the best idle slot for job using weighted affinity scoring and
// reserves that slot so concurrent callers can never double-book a node or the hub.
func (b *NodePoolBalancer) SelectAndReserve(job *buildq.Job) (Placement, error) {
	if job == nil || strings.TrimSpace(job.ID) == "" {
		return Placement{}, wrapWire(ErrInvalidArgument, "job with non-empty ID is required", nil)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	nowMs := b.now().UTC().UnixMilli()

	// 1. Hub-only kinds (`upload`, `maintenance`, `devinfo_verify`, §0.2 item 19 / R9).
	if job.Kind.IsHubOnly() {
		if b.topology == TopologyAllInOne && b.hubEnabled {
			return b.reserveHubLocked(job, nowMs)
		}
		// In control_only mode, zero local hub builds run; control signing/verification operations
		// require a trusted_signing non-Linux node with a valid devinfo age recipient (never cloud!).
		return b.reserveTrustedControlNodeLocked(job, nowMs)
	}

	// 2. Evaluate all registered build nodes matching capabilities, OS, kind, and signing trust.
	var (
		capableNodes int
		bestNode     *PoolNode
		bestScore    = math.Inf(-1)
		bestReasons  []string
	)

	nodeIDs := make([]string, 0, len(b.nodes))
	for id := range b.nodes {
		nodeIDs = append(nodeIDs, id)
	}
	sort.Strings(nodeIDs)

	for _, id := range nodeIDs {
		n := b.nodes[id]
		if !n.Info.IsAssignable() {
			continue
		}
		if n.Info.DiskLow || n.DiskFreePercent <= MinNodeDiskFreePercent {
			continue
		}
		if n.Info.BusyLocal {
			continue
		}
		if !buildq.NodeMatchesJob(n.Info, job) {
			continue
		}
		if job.PinnedNode != "" && !matchesNodePinStrict(n.Info, job.PinnedNode) {
			continue
		}

		capableNodes++
		// Enforce 1-slot-per-node hard invariant: skip any node currently executing a job.
		if b.activeByNode[id] != "" {
			continue
		}

		score, reasons := b.scoreNodeLocked(n, job, nowMs)
		if score > bestScore || (score == bestScore && (bestNode == nil || n.Info.ID < bestNode.Info.ID)) {
			bestScore = score
			bestNode = n
			bestReasons = reasons
		}
	}

	if bestNode != nil {
		return b.reserveNodeLocked(bestNode, job, bestScore, bestReasons, nowMs), nil
	}

	// 3. Fallback to enabled cloud runners when no idle node is available (never for signing jobs
	//    or pinned-node jobs, R42 / §0.2 item 19).
	var capableCloud int
	if job.PinnedNode == "" && !job.NeedsSigning {
		runnerIDs := make([]string, 0, len(b.runners))
		for id := range b.runners {
			runnerIDs = append(runnerIDs, id)
		}
		sort.Strings(runnerIDs)
		for _, rid := range runnerIDs {
			r := b.runners[rid]
			if !r.IsDispatchable(nowMs) || !buildq.CloudRunnerMatchesJob(r, job) {
				continue
			}
			capableCloud++
			active := b.activeByCloud[rid]
			if len(active) >= r.MaxSlots() {
				continue
			}
			if active == nil {
				active = make(map[string]struct{})
				b.activeByCloud[rid] = active
			}
			active[job.ID] = struct{}{}
			b.cloudDispatches[rid]++
			b.totalDispatches++
			return Placement{
				JobID:         job.ID,
				ProjectID:     job.ProjectID,
				Target:        TargetCloud,
				Route:         buildq.RouteCloudPrefix + rid,
				CloudRunnerID: rid,
				Score:         50.0,
				Reasons:       []string{"cloud_runner_fallback"},
				ReservedAt:    nowMs,
			}, nil
		}
	}

	// 4. Hub build slot fallback — ONLY in TopologyAllInOne (NEVER in TopologyControlOnly!).
	if b.topology == TopologyAllInOne && b.hubEnabled && b.hubCanRunJobLocked(job) {
		return b.reserveHubLocked(job, nowMs)
	}

	if capableNodes > 0 || capableCloud > 0 {
		return Placement{}, wrapWire(ErrNoSlotAvailable,
			fmt.Sprintf("all capable build slots are busy for job %s (kind=%s)", job.ID, job.Kind), nil)
	}
	return Placement{}, wrapWire(ErrNoCapableNode,
		fmt.Sprintf("no capable build node or runner available for job %s (kind=%s, topology=%s)", job.ID, job.Kind, b.topology), nil)
}

// ReleaseSlot releases a previously reserved slot and updates node warm-project affinity & health.
func (b *NodePoolBalancer) ReleaseSlot(p Placement, succeeded bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	nowMs := b.now().UTC().UnixMilli()
	switch p.Target {
	case TargetHub:
		if b.hubActiveJob == p.JobID {
			b.hubActiveJob = ""
		}
	case TargetNode:
		if b.activeByNode[p.NodeID] == p.JobID {
			delete(b.activeByNode, p.NodeID)
		}
		if n, ok := b.nodes[p.NodeID]; ok {
			n.CompletedCount++
			if succeeded {
				if p.ProjectID != "" {
					n.WarmProjects[p.ProjectID] = nowMs
				}
				n.HealthScore = math.Min(100.0, n.HealthScore+1.0)
			} else {
				n.FailedCount++
				n.HealthScore = math.Max(10.0, n.HealthScore-5.0)
			}
		}
	case TargetCloud:
		if active := b.activeByCloud[p.CloudRunnerID]; active != nil {
			delete(active, p.JobID)
		}
	}
}

// Stats returns a snapshot of concurrency bounds and load distribution across all slots.
func (b *NodePoolBalancer) Stats() PoolStats {
	b.mu.Lock()
	defer b.mu.Unlock()

	activeNodes := make(map[string]string, len(b.activeByNode))
	for k, v := range b.activeByNode {
		activeNodes[k] = v
	}
	maxNode := make(map[string]int, len(b.maxConcurrentPerNode))
	for k, v := range b.maxConcurrentPerNode {
		maxNode[k] = v
	}
	dispNode := make(map[string]int64, len(b.dispatchesByNode))
	for k, v := range b.dispatchesByNode {
		dispNode[k] = v
	}
	dispCloud := make(map[string]int64, len(b.cloudDispatches))
	for k, v := range b.cloudDispatches {
		dispCloud[k] = v
	}
	activeHub := 0
	if b.hubActiveJob != "" {
		activeHub = 1
	}
	return PoolStats{
		Topology:             b.topology,
		ActiveHubJobs:        activeHub,
		MaxConcurrentHub:     b.maxConcurrentHub,
		HubDispatches:        b.hubDispatches,
		ActiveNodeJobs:       activeNodes,
		MaxConcurrentPerNode: maxNode,
		DispatchesByNode:     dispNode,
		CloudDispatches:      dispCloud,
		DoubleBookViolations: b.doubleBookViolations,
		TotalDispatches:      b.totalDispatches,
	}
}

func (b *NodePoolBalancer) reserveNodeLocked(
	n *PoolNode,
	job *buildq.Job,
	score float64,
	reasons []string,
	nowMs int64,
) Placement {
	if b.activeByNode[n.Info.ID] != "" {
		b.doubleBookViolations++
	}
	b.activeByNode[n.Info.ID] = job.ID
	if b.maxConcurrentPerNode[n.Info.ID] < 1 {
		b.maxConcurrentPerNode[n.Info.ID] = 1
	}
	b.dispatchesByNode[n.Info.ID]++
	b.totalDispatches++

	name := n.Info.Name
	if name == "" {
		name = n.Info.ID
	}
	return Placement{
		JobID:      job.ID,
		ProjectID:  job.ProjectID,
		Target:     TargetNode,
		Route:      buildq.RouteNodePrefix + n.Info.ID,
		NodeID:     n.Info.ID,
		NodeName:   name,
		Score:      score,
		Reasons:    reasons,
		ReservedAt: nowMs,
	}
}

func (b *NodePoolBalancer) reserveHubLocked(job *buildq.Job, nowMs int64) (Placement, error) {
	if b.hubActiveJob != "" {
		return Placement{}, wrapWire(ErrNoSlotAvailable, "hub build slot is currently busy", nil)
	}
	b.hubActiveJob = job.ID
	if b.maxConcurrentHub < 1 {
		b.maxConcurrentHub = 1
	}
	b.hubDispatches++
	b.totalDispatches++
	return Placement{
		JobID:      job.ID,
		ProjectID:  job.ProjectID,
		Target:     TargetHub,
		Route:      buildq.RouteHub,
		Score:      100.0,
		Reasons:    []string{"hub_slot"},
		ReservedAt: nowMs,
	}, nil
}

func (b *NodePoolBalancer) reserveTrustedControlNodeLocked(job *buildq.Job, nowMs int64) (Placement, error) {
	var (
		capable   int
		bestNode  *PoolNode
		bestScore = math.Inf(-1)
	)
	nodeIDs := make([]string, 0, len(b.nodes))
	for id := range b.nodes {
		nodeIDs = append(nodeIDs, id)
	}
	sort.Strings(nodeIDs)

	for _, id := range nodeIDs {
		n := b.nodes[id]
		if !n.Info.IsAssignable() || !n.Info.CanSign() || strings.EqualFold(n.Info.OS, "linux") {
			continue
		}
		if n.Info.DiskLow || n.DiskFreePercent <= MinNodeDiskFreePercent || n.Info.BusyLocal {
			continue
		}
		capable++
		if b.activeByNode[id] != "" {
			continue
		}
		score, _ := b.scoreNodeLocked(n, job, nowMs)
		if score > bestScore {
			bestScore = score
			bestNode = n
		}
	}
	if bestNode != nil {
		return b.reserveNodeLocked(bestNode, job, bestScore, []string{"control_only_trusted_node"}, nowMs), nil
	}
	if capable > 0 {
		return Placement{}, wrapWire(ErrNoSlotAvailable, "trusted signing node busy in control_only mode", nil)
	}
	return Placement{}, wrapWire(ErrNoCapableNode, "control_only mode requires a trusted_signing build node for hub-only control jobs", nil)
}

func (b *NodePoolBalancer) hubCanRunJobLocked(job *buildq.Job) bool {
	if job.PinnedNode != "" || job.NodeRequired {
		return false
	}
	if buildq.NormalizeKind(job.Kind) == buildq.KindWindows && !b.hubWindowsVM {
		return false
	}
	return true
}

func (b *NodePoolBalancer) scoreNodeLocked(n *PoolNode, job *buildq.Job, nowMs int64) (float64, []string) {
	var (
		score   float64
		reasons []string
	)

	// 1. Project cache affinity (warm Gradle/Xcode/Go cache).
	if job.ProjectID != "" {
		if lastAt, ok := n.WarmProjects[job.ProjectID]; ok {
			ageMs := nowMs - lastAt
			ttlMs := b.warmAffinityTTL.Milliseconds()
			if ageMs >= 0 && ageMs <= ttlMs {
				freshness := 1.0 - (float64(ageMs) / float64(ttlMs))
				affScore := b.weights.ProjectAffinity * (0.5 + 0.5*freshness)
				score += affScore
				reasons = append(reasons, "project_affinity")
			}
		}
	}

	// 2. Disk headroom above 15% R26 floor.
	headroom := (n.DiskFreePercent - MinNodeDiskFreePercent) / (100.0 - MinNodeDiskFreePercent)
	if headroom < 0 {
		headroom = 0
	}
	if headroom > 1 {
		headroom = 1
	}
	score += b.weights.DiskHeadroom * headroom
	if headroom >= 0.5 {
		reasons = append(reasons, "disk_headroom")
	}

	// 3. Health score (0..100).
	healthNorm := n.HealthScore / 100.0
	if healthNorm < 0 {
		healthNorm = 0
	}
	if healthNorm > 1 {
		healthNorm = 1
	}
	score += b.weights.HealthScore * healthNorm
	if healthNorm >= 0.85 {
		reasons = append(reasons, "healthy")
	}

	// 4. Queue depth penalty (lower pending depth scores higher).
	depthFactor := 1.0 / (1.0 + float64(maxInt(n.PendingDepth, 0)))
	score += b.weights.QueueDepth * depthFactor

	// 5. Capability specificity fit: preserve scarce trusted_signing nodes for signing jobs when
	//    non-signing nodes can serve regular builds.
	extraCaps := len(n.Info.Capabilities) - len(job.Requires)
	if extraCaps < 0 {
		extraCaps = 0
	}
	fitFactor := 1.0 / (1.0 + 0.25*float64(extraCaps))
	if n.Info.TrustedSigning && !job.NeedsSigning {
		fitFactor *= 0.5
	}
	score += b.weights.CapabilityFit * fitFactor

	// 6. Fair load spreading across equivalent nodes.
	dispatched := b.dispatchesByNode[n.Info.ID]
	score -= b.weights.LoadBalancePenalty * float64(dispatched)

	return score, reasons
}

func matchesNodePinStrict(n buildq.NodeInfo, pin string) bool {
	p := strings.TrimSpace(pin)
	if p == "" || strings.EqualFold(p, "any") {
		return true
	}
	p = strings.TrimPrefix(p, buildq.RouteNodePrefix)
	return n.ID == p || strings.EqualFold(n.Name, p)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ScaleTriggerMetrics captures the four Master Plan 13.6 scale-out trigger metrics.
type ScaleTriggerMetrics struct {
	QueueP95WaitMinutes          float64
	QueueWaitConsecutiveWorkdays int
	MemoryPressureWarnHoursDay   float64
	DiskPercentAfterL2Cleanup    float64
	DiskHighConsecutiveDays      int
	ActiveMembers                int
	CurrentHubRAMGiB             int
	OnlineBuildNodes             int
	Topology                     TopologyMode
}

// ScaleAction identifies the recommended Master Plan 13.6 scale-out step.
type ScaleAction string

const (
	ScaleActionNone                   ScaleAction = "none"
	ScaleActionAddBuildNodeOrCloud    ScaleAction = "add_build_node_or_cloud_runner"
	ScaleActionUpgradeHub16GB         ScaleAction = "upgrade_hub_16gb"
	ScaleActionSeparateControlMachine ScaleAction = "separate_control_machine"
	ScaleActionActiveStandbyControl   ScaleAction = "active_standby_control"
)

// ScaleRecommendation summarizes triggered Master Plan 13.6 rules and the next operational step.
type ScaleRecommendation struct {
	Triggered bool
	Reasons   []string
	Action    ScaleAction
}

// EvaluateScaleTriggers evaluates the four Master Plan 13.6 scale-out triggers and returns the
// next recommended step in the canonical order:
//  1. Add a build node (`overflow: true`) or enable a cloud runner.
//  2. Upgrade an 8 GB hub to 16 GB+ (keeping the 8 GB machine as WP-034 reference/node).
//  3. Move guildd + database to a separate `topology: control_only` control machine.
//  4. Move to active/standby control plane if triggers persist on a dedicated control machine.
func EvaluateScaleTriggers(m ScaleTriggerMetrics) ScaleRecommendation {
	var reasons []string
	if m.QueueP95WaitMinutes > 15.0 && m.QueueWaitConsecutiveWorkdays >= 5 {
		reasons = append(reasons, fmt.Sprintf("build queue p95 wait %.1fm > 15m for %d working days",
			m.QueueP95WaitMinutes, m.QueueWaitConsecutiveWorkdays))
	}
	if m.MemoryPressureWarnHoursDay > 2.0 {
		reasons = append(reasons, fmt.Sprintf("memory pressure warn %.1fh/day > 2h/day",
			m.MemoryPressureWarnHoursDay))
	}
	if m.DiskPercentAfterL2Cleanup > 80.0 && m.DiskHighConsecutiveDays >= 3 {
		reasons = append(reasons, fmt.Sprintf("disk %.1f%% > 80%% after L2 clean-up for %d days",
			m.DiskPercentAfterL2Cleanup, m.DiskHighConsecutiveDays))
	}
	if m.ActiveMembers > 10 {
		reasons = append(reasons, fmt.Sprintf("active members %d > 10", m.ActiveMembers))
	}

	if len(reasons) == 0 {
		return ScaleRecommendation{
			Triggered: false,
			Action:    ScaleActionNone,
		}
	}

	var action ScaleAction
	switch {
	case m.OnlineBuildNodes == 0:
		action = ScaleActionAddBuildNodeOrCloud
	case m.CurrentHubRAMGiB > 0 && m.CurrentHubRAMGiB <= 8 && m.Topology != TopologyControlOnly:
		action = ScaleActionUpgradeHub16GB
	case m.Topology != TopologyControlOnly:
		action = ScaleActionSeparateControlMachine
	default:
		action = ScaleActionActiveStandbyControl
	}

	return ScaleRecommendation{
		Triggered: true,
		Reasons:   reasons,
		Action:    action,
	}
}
