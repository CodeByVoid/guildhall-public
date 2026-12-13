package buildq

import (
	"strings"
	"time"
)

// routeDecision captures the projected execution route and wait reason for a queued job.
type routeDecision struct {
	Route           string
	RouteLabel      string
	RouteReasonKey  string
	NodeID          string
	NodeName        string
	CloudRunnerID   string
	CloudRunnerName string
	WaitReason      string
	Detached        bool
	EarlyFailErr    error
}

func cloudRouteID(r CloudRunnerInfo) string {
	if r.ID != "" {
		return RouteCloudPrefix + r.ID
	}
	return RouteCloudPrefix + r.Name
}

func cloudDisplayName(r CloudRunnerInfo) string {
	if r.Name != "" {
		return r.Name
	}
	return r.ID
}

func nodeDisplayName(n NodeInfo) string {
	if n.Name != "" {
		return n.Name
	}
	return n.ID
}

func isWindowsJob(j *Job) bool {
	if j == nil {
		return false
	}
	if NormalizeKind(j.Kind) == KindWindows || j.HeavyType == HeavyTypeWindows {
		return true
	}
	for _, r := range j.Requires {
		low := strings.ToLower(r)
		if low == "os:windows" || low == "windows:msbuild" || strings.HasPrefix(low, "windows:") {
			return true
		}
	}
	return false
}

// NodeMatchesJob reports whether node n advertises the kinds, capabilities, and signing trust
// required to execute job j (R7, R9, R27, Master Plan Part 21.8).
func NodeMatchesJob(n NodeInfo, j *Job) bool {
	if j == nil {
		return false
	}
	// Dev Plan §0.2 item 19 & C12: upload, maintenance, and devinfo_verify never run on a node.
	if j.Kind.IsHubOnly() {
		return false
	}
	// R9: signing kinds run only on hub or a node with trusted_signing: true.
	if j.NeedsSigning && !n.CanSign() {
		return false
	}
	// R27: nodes add slots only for the kinds they advertise when Kinds is explicitly set.
	if len(n.Kinds) > 0 {
		matchedKind := false
		wantKind := NormalizeKind(j.Kind)
		for _, k := range n.Kinds {
			if NormalizeKind(k) == wantKind {
				matchedKind = true
				break
			}
		}
		if !matchedKind {
			return false
		}
	}

	have := nodeCapabilities(n)
	for _, req := range j.Requires {
		if !capCovers(have, req) {
			return false
		}
	}
	return true
}

func nodeCapabilities(n NodeInfo) []string {
	out := make([]string, 0, len(n.Capabilities)+len(n.Labels)+1)
	if n.OS != "" {
		out = append(out, "os:"+strings.ToLower(strings.TrimSpace(n.OS)))
	}
	out = append(out, n.Capabilities...)
	out = append(out, n.Labels...)
	return out
}

// CloudRunnerMatchesJob reports whether cloud runner r can execute job j (Dev Plan §4.10, R42, §0.2 item 19).
func CloudRunnerMatchesJob(r CloudRunnerInfo, j *Job) bool {
	if j == nil {
		return false
	}
	// §0.2 item 19 & R42: signing jobs and upload/hub-only jobs NEVER route to a cloud runner.
	if j.NeedsSigning || j.Kind.IsHubOnly() {
		return false
	}
	have := cloudCapabilities(r)
	for _, req := range j.Requires {
		if !capCovers(have, req) {
			return false
		}
	}
	return true
}

// cloudCapabilities derives capabilities from GitHub Actions runner labels (Dev Plan §4.10) plus
// any explicit runner capabilities.
func cloudCapabilities(r CloudRunnerInfo) []string {
	out := make([]string, 0, len(r.Labels)*4+len(r.Capabilities))
	for _, lbl := range r.Labels {
		low := strings.ToLower(strings.TrimSpace(lbl))
		if low == "" {
			continue
		}
		out = append(out, low)
		switch {
		case strings.HasPrefix(low, "macos"):
			out = append(out, "os:macos", "xcode", "sim:iOS", "sim:tvOS")
		case strings.HasPrefix(low, "windows"):
			out = append(out, "os:windows", "windows:msbuild")
		case strings.HasPrefix(low, "ubuntu") || strings.HasPrefix(low, "linux"):
			out = append(out, "os:linux", "jdk", "android-emulator")
		}
	}
	out = append(out, r.Capabilities...)
	return out
}

// capCovers checks whether the advertised capability list `have` satisfies requirement `req`.
// Supports exact matches, family-to-versioned matches (e.g. have `sim:iOS-27` satisfies `sim:iOS`
// and `sim:iOS-27`, while `sim:iOS-26` does NOT satisfy `sim:iOS-27`), and generic family wildcards.
func capCovers(have []string, req string) bool {
	want := strings.ToLower(strings.TrimSpace(req))
	if want == "" {
		return true
	}
	wantFam, wantVer := splitCapVersion(want)

	for _, raw := range have {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" {
			continue
		}
		if h == want {
			return true
		}
		// Prefix matches for hierarchical caps: e.g. have "sim:ios-27" covers want "sim:ios";
		// have "xcode:27.2" covers want "xcode"; have "android-emulator:api-36" covers "android-emulator".
		if strings.HasPrefix(h, want+":") || strings.HasPrefix(h, want+"-") || strings.HasPrefix(h, want+".") {
			return true
		}
		// Versioned requirement covered by generic family capability (e.g. cloud runner label
		// `macos-15` advertises generic `sim:ios`, which covers `sim:ios-27`), while conflicting
		// concrete versions (have `sim:ios-26` vs want `sim:ios-27`) are rejected.
		hFam, hVer := splitCapVersion(h)
		if hFam == wantFam {
			if hVer == "" || wantVer == "" {
				return true
			}
			if hVer == wantVer || strings.HasPrefix(hVer, wantVer+".") {
				return true
			}
		}
	}
	return false
}

// splitCapVersion splits capabilities like "sim:ios-27" -> ("sim:ios", "27"),
// "xcode:27.2" -> ("xcode", "27.2"), "android-emulator:api-36" -> ("android-emulator", "api-36"),
// "os:macos" -> ("os:macos", ""), "windows:msbuild" -> ("windows:msbuild", "").
func splitCapVersion(c string) (family, ver string) {
	// Keep fixed 2-part non-versioned namespaces whole.
	if strings.HasPrefix(c, "os:") || strings.HasPrefix(c, "windows:") {
		return c, ""
	}
	if strings.HasPrefix(c, "sim:") {
		rest := strings.TrimPrefix(c, "sim:")
		if idx := strings.IndexByte(rest, '-'); idx > 0 {
			return "sim:" + rest[:idx], rest[idx+1:]
		}
		return c, ""
	}
	if idx := strings.IndexByte(c, ':'); idx > 0 {
		return c[:idx], c[idx+1:]
	}
	return c, ""
}

func matchesNodePin(n NodeInfo, pin string) bool {
	p := strings.TrimSpace(pin)
	if p == "" {
		return false
	}
	if strings.EqualFold(p, "any") {
		return true
	}
	p = strings.TrimPrefix(p, RouteNodePrefix)
	return n.ID == p || strings.EqualFold(n.Name, p)
}

func overflowTriggered(j *Job, nowMs int64, hubBusy bool, estHubWait time.Duration, after time.Duration) bool {
	if after <= 0 {
		return hubBusy
	}
	if estHubWait >= after {
		return true
	}
	if hubBusy && nowMs-j.EnqueuedAt >= int64(after/time.Millisecond) {
		return true
	}
	return false
}

// guardSnapshot captures all guard states sampled outside q.mu for consistent, lock-free routing.
type guardSnapshot struct {
	paused          bool
	killSwitch      bool
	diskGuardNormal bool
	diskGuardMaint  bool
	memoryGuard     bool
	powerGuard      bool
}

func (g guardSnapshot) globalWaitReason() string {
	if g.paused {
		return WaitReasonPaused
	}
	if g.killSwitch {
		return WaitReasonKillSwitch
	}
	return ""
}

func (g guardSnapshot) hubWaitReason(j *Job) string {
	if r := g.globalWaitReason(); r != "" {
		return r
	}
	if g.powerGuard {
		return WaitReasonPower
	}
	if g.memoryGuard {
		return WaitReasonMemoryGuard
	}
	isMaintOrP0 := j != nil && (NormalizeKind(j.Kind) == KindMaintenance || j.Priority == PriorityP0)
	if isMaintOrP0 {
		if g.diskGuardMaint {
			return WaitReasonDiskGuard
		}
	} else if g.diskGuardNormal {
		return WaitReasonDiskGuard
	}
	return ""
}

// eligibleForHub reports whether the single hub build slot may claim j right now, along with
// any active wait reason if blocked.
func (q *Queue) eligibleForHubLocked(j *Job, g guardSnapshot, win WindowState) (bool, string) {
	if j.State != StateQueued {
		return false, j.WaitReason
	}
	if r := g.hubWaitReason(j); r != "" {
		return false, r
	}
	if j.Kind.IsHubOnly() {
		return true, ""
	}
	if j.PinnedNode != "" {
		return false, ""
	}
	if isWindowsJob(j) {
		return q.cfg.windowsVMAvailable(), ""
	}
	if j.ResourceClass == ClassHeavy && q.cfg.Caps.RouteHeavyOffHub() {
		// R14, R56: `node_required` heavy jobs NEVER run on an 8 GB lean hub.
		if j.NodeRequired {
			return false, ""
		}
		if win.Active {
			return true, ""
		}
		return false, WaitReasonHeavyWindow
	}
	return true, ""
}

// eligibleForNodeLocked reports whether online node n may claim j right now.
func (q *Queue) eligibleForNodeLocked(
	j *Job,
	n NodeInfo,
	g guardSnapshot,
	nowMs int64,
	hubBusy bool,
	estHubWait time.Duration,
) bool {
	if j.State != StateQueued {
		return false
	}
	if g.globalWaitReason() != "" {
		return false
	}
	if !n.IsAssignable() {
		return false
	}
	if !NodeMatchesJob(n, j) {
		return false
	}
	// Project pinned this kind to a node (`guild.yaml` `build.pin.<kind>`): applies in all profiles.
	if j.PinnedNode != "" {
		return matchesNodePin(n, j.PinnedNode)
	}
	// Windows jobs when hub cannot run Windows VM (lean or disk-small).
	if isWindowsJob(j) && !q.cfg.windowsVMAvailable() {
		return true
	}
	// Lean profile routing (Master Plan Part 21.8, R7).
	if q.cfg.Caps.RouteHeavyOffHub() {
		if j.ResourceClass == ClassHeavy {
			return true
		}
		if j.ResourceClass == ClassStandard && q.cfg.NodesTakeStandard && !j.NeedsSigning {
			return true
		}
		if !j.NeedsSigning && q.cfg.OverflowToNodes && n.Overflow {
			return overflowTriggered(j, nowMs, hubBusy, estHubWait, q.cfg.OverflowAfter)
		}
		return false
	}
	// Standard and plus profiles: hub by default unless pinned (above) or R7 overflow triggers.
	if !j.NeedsSigning && q.cfg.OverflowToNodes && n.Overflow {
		return overflowTriggered(j, nowMs, hubBusy, estHubWait, q.cfg.OverflowAfter)
	}
	return false
}

// eligibleForCloudLocked reports whether cloud runner r may claim j right now (Dev Plan §4.10, R42).
func (q *Queue) eligibleForCloudLocked(
	j *Job,
	r CloudRunnerInfo,
	nodes []NodeInfo,
	g guardSnapshot,
	nowMs int64,
) bool {
	if j.State != StateQueued {
		return false
	}
	if g.globalWaitReason() != "" {
		return false
	}
	if !r.IsDispatchable(nowMs) {
		return false
	}
	if j.PinnedNode != "" {
		return false
	}
	if !CloudRunnerMatchesJob(r, j) {
		return false
	}
	// Cloud runners only take heavy/node_required/off-hub-Windows jobs (Dev Plan §4.10, §19.7).
	needsOffHub := (isWindowsJob(j) && !q.cfg.windowsVMAvailable()) ||
		j.NodeRequired ||
		(j.ResourceClass == ClassHeavy && q.cfg.Caps.RouteHeavyOffHub())
	if !needsOffHub {
		return false
	}
	// Capable online build nodes take priority over cloud runners (Dev Plan §4.10, C12).
	for _, n := range nodes {
		if n.IsAssignable() && NodeMatchesJob(n, j) {
			return false
		}
	}
	return true
}

// evaluateJobRoute computes the routing decision, wait reason, and any admission early-failure error
// for job j given the current cluster snapshot (nodes, cloud runners, exclusive window, guards).
func (q *Queue) evaluateJobRouteLocked(
	j *Job,
	nodes []NodeInfo,
	runners []CloudRunnerInfo,
	win WindowState,
	g guardSnapshot,
	nowMs int64,
	hubBusy bool,
	estHubWait time.Duration,
	isAdmission bool,
) routeDecision {
	// Helper to pick an assignable matching node (preferring an idle node over a busy one).
	pickAssignableNode := func(filter func(NodeInfo) bool) (NodeInfo, bool) {
		var fallback NodeInfo
		haveFallback := false
		for _, n := range nodes {
			if !n.IsAssignable() || !NodeMatchesJob(n, j) {
				continue
			}
			if filter != nil && !filter(n) {
				continue
			}
			if q.runningNodeJobs[n.ID] == "" {
				return n, true
			}
			if !haveFallback {
				fallback = n
				haveFallback = true
			}
		}
		return fallback, haveFallback
	}
	pickRegisteredNode := func(filter func(NodeInfo) bool) (NodeInfo, bool) {
		for _, n := range nodes {
			if !n.IsRegistered() || !NodeMatchesJob(n, j) {
				continue
			}
			if filter != nil && !filter(n) {
				continue
			}
			return n, true
		}
		return NodeInfo{}, false
	}
	pickCloudRunner := func() (CloudRunnerInfo, bool) {
		if j.NeedsSigning || j.Kind.IsHubOnly() {
			return CloudRunnerInfo{}, false
		}
		var fallback CloudRunnerInfo
		haveFallback := false
		for _, r := range runners {
			if !r.IsDispatchable(nowMs) || !CloudRunnerMatchesJob(r, j) {
				continue
			}
			if len(q.runningCloudJobs[cloudRouteID(r)]) < r.MaxSlots() {
				return r, true
			}
			if !haveFallback {
				fallback = r
				haveFallback = true
			}
		}
		return fallback, haveFallback
	}

	applyNodeRoute := func(n NodeInfo, online bool) routeDecision {
		name := nodeDisplayName(n)
		d := routeDecision{
			Route:      RouteNodePrefix + n.ID,
			RouteLabel: "node: " + name,
			NodeID:     n.ID,
			NodeName:   name,
		}
		if online {
			d.RouteReasonKey = RouteReasonNode
			if r := g.globalWaitReason(); r != "" {
				d.WaitReason = r
			} else if q.runningNodeJobs[n.ID] != "" {
				d.WaitReason = WaitReasonNodeBusy
			}
		} else {
			d.RouteReasonKey = RouteReasonNodeWaiting
			if r := g.globalWaitReason(); r != "" {
				d.WaitReason = r
			} else {
				d.WaitReason = WaitReasonNodeOffline
			}
		}
		return d
	}

	applyCloudRoute := func(r CloudRunnerInfo) routeDecision {
		rid := cloudRouteID(r)
		name := cloudDisplayName(r)
		d := routeDecision{
			Route:           rid,
			RouteLabel:      "cloud: " + name,
			RouteReasonKey:  RouteReasonCloud,
			CloudRunnerID:   r.ID,
			CloudRunnerName: name,
		}
		if d.CloudRunnerID == "" {
			d.CloudRunnerID = r.Name
		}
		if gr := g.globalWaitReason(); gr != "" {
			d.WaitReason = gr
		} else if len(q.runningCloudJobs[rid]) >= r.MaxSlots() {
			d.WaitReason = WaitReasonCloudBusy
		}
		return d
	}

	applyHubRoute := func() routeDecision {
		d := routeDecision{
			Route:          RouteHub,
			RouteLabel:     RouteHub,
			RouteReasonKey: RouteReasonHub,
		}
		if hr := g.hubWaitReason(j); hr != "" {
			d.WaitReason = hr
		} else if hubBusy {
			d.WaitReason = WaitReasonSlotBusy
		}
		return d
	}

	// 1. Hub-only kinds (`upload`, `maintenance`, `devinfo_verify`) ALWAYS route to hub (§0.2 item 19).
	if j.Kind.IsHubOnly() {
		d := applyHubRoute()
		if j.State == StateHeld {
			d.WaitReason = WaitReasonSignoffRequired
		}
		return d
	}

	// 2. Project pin to a build node (`guild.yaml` `build.pin.<kind>`, all profiles).
	if j.PinnedNode != "" {
		pinFilter := func(n NodeInfo) bool { return matchesNodePin(n, j.PinnedNode) }
		if n, ok := pickAssignableNode(pinFilter); ok {
			d := applyNodeRoute(n, true)
			if j.State == StateHeld {
				d.WaitReason = WaitReasonSignoffRequired
			}
			return d
		}
		if n, ok := pickRegisteredNode(pinFilter); ok {
			d := applyNodeRoute(n, false)
			if j.State == StateHeld {
				d.WaitReason = WaitReasonSignoffRequired
			}
			return d
		}
		// Pinned node not currently registered/online -> wait with node_offline.
		pinID := strings.TrimPrefix(j.PinnedNode, RouteNodePrefix)
		d := routeDecision{
			Route:          RouteNodePrefix + pinID,
			RouteLabel:     "node: " + pinID,
			RouteReasonKey: RouteReasonNodeWaiting,
			NodeID:         pinID,
			NodeName:       pinID,
			WaitReason:     WaitReasonNodeOffline,
		}
		if r := g.globalWaitReason(); r != "" {
			d.WaitReason = r
		}
		if j.State == StateHeld {
			d.WaitReason = WaitReasonSignoffRequired
		}
		return d
	}

	// 3. Windows job without a hub Windows VM (lean profile, disk-small, or VM not installed).
	if isWindowsJob(j) && !q.cfg.windowsVMAvailable() {
		if n, ok := pickAssignableNode(nil); ok {
			d := applyNodeRoute(n, true)
			if j.State == StateHeld {
				d.WaitReason = WaitReasonSignoffRequired
			}
			return d
		}
		if r, ok := pickCloudRunner(); ok {
			d := applyCloudRoute(r)
			if j.State == StateHeld {
				d.WaitReason = WaitReasonSignoffRequired
			}
			return d
		}
		if n, ok := pickRegisteredNode(nil); ok {
			d := applyNodeRoute(n, false)
			if j.State == StateHeld {
				d.WaitReason = WaitReasonSignoffRequired
			}
			return d
		}
		// Fail fast with canonical error reason (Dev Plan §19.7, Part 21.8 item 3).
		failErr := ErrNoWindowsBuilder
		if j.NeedsSigning {
			failErr = ErrNoTrustedWindowsSigner
		}
		return routeDecision{
			Route:        RouteHub,
			RouteLabel:   RouteHub,
			WaitReason:   WaitReasonNodeOffline,
			EarlyFailErr: failErr,
		}
	}

	// 4. Lean profile + heavy class (non-Windows): node -> cloud -> window (or fail fast if node_required).
	if q.cfg.Caps.RouteHeavyOffHub() && j.ResourceClass == ClassHeavy {
		if n, ok := pickAssignableNode(nil); ok {
			d := applyNodeRoute(n, true)
			if j.State == StateHeld {
				d.WaitReason = WaitReasonSignoffRequired
			}
			return d
		}
		if r, ok := pickCloudRunner(); ok {
			d := applyCloudRoute(r)
			if j.State == StateHeld {
				d.WaitReason = WaitReasonSignoffRequired
			}
			return d
		}
		if j.NodeRequired {
			// R14, R56, §4.11: node_required skips exclusive window. Wait only if a capable node is
			// registered (offline/draining); otherwise fail early with `no_heavy_builder`.
			if n, ok := pickRegisteredNode(nil); ok {
				d := applyNodeRoute(n, false)
				if j.State == StateHeld {
					d.WaitReason = WaitReasonSignoffRequired
				}
				return d
			}
			return routeDecision{
				Route:        RouteHub,
				RouteLabel:   RouteHub,
				WaitReason:   WaitReasonNodeOffline,
				EarlyFailErr: ErrNoHeavyBuilder,
			}
		}
		// Regular heavy job on lean: route to exclusive window (detached = true).
		d := routeDecision{
			Route:          RouteWindow,
			RouteLabel:     RouteWindow,
			RouteReasonKey: RouteReasonWindow,
			Detached:       true,
		}
		if !win.Enabled && !win.Active {
			d.RouteReasonKey = RouteReasonManual
		}
		if j.State == StateHeld {
			d.WaitReason = WaitReasonSignoffRequired
		} else if gr := g.globalWaitReason(); gr != "" {
			d.WaitReason = gr
		} else if !win.Active {
			d.WaitReason = WaitReasonHeavyWindow
		} else if hr := g.hubWaitReason(j); hr != "" {
			d.WaitReason = hr
		} else if hubBusy {
			d.WaitReason = WaitReasonSlotBusy
		}
		_ = isAdmission
		return d
	}

	// 5. Lean + standard class with `nodes_take_standard`: if hub is busy and an idle capable node
	// exists, prefer showing the node route.
	if q.cfg.Caps.RouteHeavyOffHub() && j.ResourceClass == ClassStandard && q.cfg.NodesTakeStandard && !j.NeedsSigning {
		if hubBusy {
			if n, ok := pickAssignableNode(nil); ok && q.runningNodeJobs[n.ID] == "" {
				d := applyNodeRoute(n, true)
				if j.State == StateHeld {
					d.WaitReason = WaitReasonSignoffRequired
				}
				return d
			}
		}
	}

	// 6. R7 overflow to idle `overflow: true` node when global `overflow_to_nodes` is enabled and
	// hub wait exceeds `overflow_after` (120 s lean, 300 s standard/plus) for non-signing jobs.
	if !j.NeedsSigning && q.cfg.OverflowToNodes && overflowTriggered(j, nowMs, hubBusy, estHubWait, q.cfg.OverflowAfter) {
		overflowFilter := func(n NodeInfo) bool { return n.Overflow }
		if n, ok := pickAssignableNode(overflowFilter); ok && q.runningNodeJobs[n.ID] == "" {
			d := applyNodeRoute(n, true)
			if j.State == StateHeld {
				d.WaitReason = WaitReasonSignoffRequired
			}
			return d
		}
	}

	// 7. Default hub route.
	d := applyHubRoute()
	if j.State == StateHeld {
		d.WaitReason = WaitReasonSignoffRequired
	}
	return d
}

// eligibleTargetKeysLocked returns the slot target keys ("hub", "window", "node:<id>", "cloud:<id>")
// that job j competes on, used for target-aware queue position & ETA simulation.
func (q *Queue) eligibleTargetKeysLocked(
	j *Job,
	nodes []NodeInfo,
	runners []CloudRunnerInfo,
	win WindowState,
	g guardSnapshot,
	nowMs int64,
	hubBusy bool,
	estHubWait time.Duration,
) []string {
	if j.Route == RouteWindow {
		return []string{RouteWindow}
	}
	var targets []string
	if j.Kind.IsHubOnly() {
		return []string{RouteHub}
	}
	// Check hub eligibility (ignoring transient busy state, respecting profile/pin/window/vm).
	hubCapable := j.PinnedNode == "" && (!isWindowsJob(j) || q.cfg.windowsVMAvailable())
	if hubCapable && j.ResourceClass == ClassHeavy && q.cfg.Caps.RouteHeavyOffHub() {
		hubCapable = !j.NodeRequired && win.Active
	}
	if hubCapable {
		targets = append(targets, RouteHub)
	}
	for _, n := range nodes {
		if q.eligibleForNodeLocked(j, n, guardSnapshot{}, nowMs, hubBusy, estHubWait) {
			targets = append(targets, RouteNodePrefix+n.ID)
		}
	}
	for _, r := range runners {
		if q.eligibleForCloudLocked(j, r, nodes, guardSnapshot{}, nowMs) {
			targets = append(targets, cloudRouteID(r))
		}
	}
	if len(targets) == 0 && j.Route != "" {
		targets = append(targets, j.Route)
	}
	_ = g
	return targets
}
