package nodes

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// SetRequiredToolchains configures per-OS required toolchain capabilities (e.g. from
// `ops/toolchains.lock.yaml`) evaluated against each node's advertised capabilities (WP-190).
func (m *Manager) SetRequiredToolchains(reqs map[string][]string) {
	m.mu.Lock()
	m.requiredToolchains = cloneRequiredToolchains(reqs)
	m.mu.Unlock()
}

// EvaluateHealth runs one deterministic pass of all WP-190 node health alert rules
// (disk free < 15%, toolchain lockfile mismatch, >= 3 consecutive failed jobs) across all nodes.
func (m *Manager) EvaluateHealth(ctx context.Context) error {
	nowMs := m.now().UTC().UnixMilli()
	records, err := m.listNodeRecords(ctx)
	if err != nil {
		return err
	}
	summary := buildHealthSummary(records)
	m.evaluateAllHealthRules(ctx, records, summary, nowMs)
	return nil
}

// RecordJobOutcome updates a node's consecutive job failure counter in SQLite (`health_json`)
// and raises or auto-resolves the `node_unhealthy` (`repeated_failures`) alert (WP-190, §20.18).
// A passing job (`NODE_JOB_OUTCOME_SUCCEEDED`) resets the counter to 0 and resolves any open alert.
func (m *Manager) RecordJobOutcome(ctx context.Context, nodeID string, outcome v1.NodeJobOutcome, endReason string) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return
	}
	// Cancelled jobs do not count as node infrastructure/build failures.
	if outcome == v1.NodeJobOutcome_NODE_JOB_OUTCOME_CANCELLED {
		return
	}

	var updated NodeRecord
	var valid bool
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		cur, serr := scanBuildNodeRow(row)
		if serr != nil || cur.State == StateRevoked {
			return nil
		}

		if outcome == v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
			cur.Meta.ConsecutiveFailures = 0
			cur.Meta.LastFailureReason = ""
		} else {
			cur.Meta.ConsecutiveFailures++
			reason := strings.TrimSpace(endReason)
			if reason == "" {
				reason = strings.ToLower(strings.TrimPrefix(outcome.String(), "NODE_JOB_OUTCOME_"))
			}
			cur.Meta.LastFailureReason = reason
		}
		cur.Meta.Health = computeHealthReasons(cur.Meta)

		if _, uerr := w.ExecContext(ctx, `UPDATE build_nodes SET health_json = ? WHERE id = ?`,
			marshalNodeHealthMeta(cur.Meta), nodeID); uerr != nil {
			return uerr
		}
		m.enrichLiveState(&cur)
		updated = cur
		valid = true
		return appendNodeStateEventTx(ctx, w, cur.ToProto(), "")
	})
	if err != nil {
		m.logger.Warn("nodes: record job outcome failed", "node_id", nodeID, "err", err)
		return
	}
	if !valid {
		return
	}

	records, rerr := m.listNodeRecords(ctx)
	if rerr != nil {
		records = []NodeRecord{updated}
	}
	summary := buildHealthSummary(records)
	nowMs := m.now().UTC().UnixMilli()
	m.evaluateRepeatedFailuresRule(ctx, &updated, summary, nowMs)
}

func (m *Manager) evaluateSingleNodeHealth(ctx context.Context, nodeID string) {
	rec, err := m.GetNodeRecord(ctx, nodeID)
	if err != nil || rec.State == StatePending || rec.State == StateRevoked {
		return
	}
	records, rerr := m.listNodeRecords(ctx)
	if rerr != nil {
		records = []NodeRecord{rec}
	}
	summary := buildHealthSummary(records)
	nowMs := m.now().UTC().UnixMilli()

	m.evaluateDiskRule(ctx, &rec, summary, nowMs)
	m.evaluateToolchainRule(ctx, &rec, summary, nowMs)
	m.evaluateRepeatedFailuresRule(ctx, &rec, summary, nowMs)
}

func (m *Manager) evaluateAllHealthRules(ctx context.Context, records []NodeRecord, summary NodesHealthSummary, nowMs int64) {
	for i := range records {
		rec := &records[i]
		if rec.State == StatePending || rec.State == StateRevoked {
			continue
		}
		m.evaluateDiskRule(ctx, rec, summary, nowMs)
		m.evaluateToolchainRule(ctx, rec, summary, nowMs)
		m.evaluateRepeatedFailuresRule(ctx, rec, summary, nowMs)
	}
}

// Rule 2 (WP-190): Disk free < 15% raises `node_unhealthy` (warning; critical < 5% free).
// Clears automatically via AlertResolver when free space >= 20% (hysteresis per §20.18).
func (m *Manager) evaluateDiskRule(ctx context.Context, rec *NodeRecord, summary NodesHealthSummary, nowMs int64) {
	if rec.Resources == nil || rec.Resources.DiskTotalBytes <= 0 {
		return
	}
	dedupeKey := "node_unhealthy:" + rec.ID + ":disk"
	freePct := rec.Resources.DiskFreePercent()

	if freePct < DiskLowFreePercent {
		sev := "warning"
		if freePct < DiskCriticalFreePercent {
			sev = "critical"
		}
		m.raiseNodeUnhealthyAlert(ctx, rec, summary, nowMs, dedupeKey, sev, "disk_low", map[string]any{
			"disk_free_pct": round2(freePct),
			"disk_used_pct": round2(rec.Resources.DiskUsedPercent()),
		})
		return
	}

	if freePct >= DiskRecoverFreePercent {
		m.resolveHealthAlert(ctx, dedupeKey)
	}
}

// Rule 3 (WP-190): Toolchain report mismatch vs lockfile raises `node_unhealthy` (`toolchain_mismatch`).
// Persists `ToolchainMismatch` / `MissingToolchains` in `health_json` and auto-resolves when covered.
func (m *Manager) evaluateToolchainRule(ctx context.Context, rec *NodeRecord, summary NodesHealthSummary, nowMs int64) {
	required := m.requiredToolchainsForOS(rec.OS)
	if len(required) == 0 {
		return
	}
	// Only evaluate once the node has sent at least one capability report (online/draining/offline after hello).
	if rec.State == StateRegistered && len(rec.Capabilities) == 0 {
		return
	}

	have := NodeEffectiveCapabilities(*rec)
	var missing []string
	for _, req := range required {
		if !CapabilitiesCover(have, req) {
			missing = append(missing, req)
		}
	}
	sort.Strings(missing)
	mismatch := len(missing) > 0

	if rec.Meta.ToolchainMismatch != mismatch || !equalStringSlices(rec.Meta.MissingToolchains, missing) {
		rec.Meta.ToolchainMismatch = mismatch
		rec.Meta.MissingToolchains = missing
		rec.Meta.Health = computeHealthReasons(rec.Meta)
		_ = m.store.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `UPDATE build_nodes SET health_json = ? WHERE id = ?`,
				marshalNodeHealthMeta(rec.Meta), rec.ID)
			return err
		})
	}

	dedupeKey := "node_unhealthy:" + rec.ID + ":toolchain"
	if mismatch {
		m.raiseNodeUnhealthyAlert(ctx, rec, summary, nowMs, dedupeKey, "warning", "toolchain_mismatch", map[string]any{
			"missing_toolchains": missing,
			"required":           required,
		})
	} else {
		m.resolveHealthAlert(ctx, dedupeKey)
	}
}

// Rule 4 (WP-190): 3 consecutive failed jobs on a node raises `node_unhealthy` (`repeated_failures`).
// Resets and auto-resolves when a passing job completes on that node.
func (m *Manager) evaluateRepeatedFailuresRule(ctx context.Context, rec *NodeRecord, summary NodesHealthSummary, nowMs int64) {
	threshold := m.cfg.ConsecutiveFailureThreshold
	if threshold <= 0 {
		threshold = DefaultConsecutiveFailureThreshold
	}
	dedupeKey := "node_unhealthy:" + rec.ID + ":failures"
	if rec.Meta.ConsecutiveFailures >= threshold {
		m.raiseNodeUnhealthyAlert(ctx, rec, summary, nowMs, dedupeKey, "warning", "repeated_failures", map[string]any{
			"consecutive_failures": rec.Meta.ConsecutiveFailures,
			"last_failure_reason":  rec.Meta.LastFailureReason,
		})
		return
	}
	if rec.Meta.ConsecutiveFailures == 0 {
		m.resolveHealthAlert(ctx, dedupeKey)
	}
}

func (m *Manager) raiseNodeUnhealthyAlert(
	ctx context.Context,
	rec *NodeRecord,
	summary NodesHealthSummary,
	nowMs int64,
	dedupeKey string,
	severity string,
	reason string,
	extra map[string]any,
) {
	m.mu.Lock()
	lastRaised := m.healthAlerts[dedupeKey]
	lastSev := m.healthAlertSev[dedupeKey]
	m.mu.Unlock()

	severityRose := severity == "critical" && lastSev != "critical"
	if lastRaised > 0 && nowMs-lastRaised < alertDedupeWindow.Milliseconds() && !severityRose {
		return
	}

	waitingJobs := 0
	if st, err := m.inspectQueuedJobsForNode(ctx, rec.ID); err == nil {
		waitingJobs = st.Total
	}
	nodeSummary := buildNodeAlertSummary(*rec, waitingJobs)

	params := map[string]any{
		"node_id":       rec.ID,
		"name":          rec.Name,
		"os":            rec.OS,
		"state":         rec.State,
		"reason":        reason,
		"last_seen_at":  rec.LastSeenAt,
		"waiting_jobs":  waitingJobs,
		"last_checks":   nodeSummary.LastChecks,
		"node_summary":  nodeSummary,
		"nodes_summary": summary,
	}
	for k, v := range extra {
		params[k] = v
	}

	alert := Alert{
		Kind:       "node_unhealthy",
		Severity:   severity,
		Source:     "nodes",
		SubjectRef: rec.ID,
		TitleKey:   "alert.node_unhealthy.title",
		DedupeKey:  dedupeKey,
		Params:     params,
	}
	if err := m.alerts.Raise(ctx, alert); err != nil {
		m.logger.Warn("nodes: raise node_unhealthy alert failed", "node_id", rec.ID, "reason", reason, "err", err)
		return
	}
	m.mu.Lock()
	m.healthAlerts[dedupeKey] = nowMs
	m.healthAlertSev[dedupeKey] = severity
	m.mu.Unlock()
}

func (m *Manager) resolveHealthAlert(ctx context.Context, dedupeKey string) {
	m.mu.Lock()
	_, had := m.healthAlerts[dedupeKey]
	delete(m.healthAlerts, dedupeKey)
	delete(m.healthAlertSev, dedupeKey)
	m.mu.Unlock()
	if !had {
		return
	}
	if resolver, ok := m.alerts.(AlertResolver); ok {
		if err := resolver.Resolve(ctx, dedupeKey, "system"); err != nil {
			m.logger.Warn("nodes: resolve node_unhealthy alert failed", "dedupe_key", dedupeKey, "err", err)
		}
	}
}

func (m *Manager) requiredToolchainsForOS(osName string) []string {
	key := strings.ToLower(strings.TrimSpace(osName))
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requiredToolchains) == 0 {
		return nil
	}
	return append([]string(nil), m.requiredToolchains[key]...)
}

func buildNodeAlertSummary(rec NodeRecord, waitingJobs int) NodeAlertSummary {
	checks := NodeCheckSummary{
		DiskLow:             rec.Meta.DiskLow,
		ToolchainOK:         !rec.Meta.ToolchainMismatch,
		MissingToolchains:   append([]string(nil), rec.Meta.MissingToolchains...),
		ConsecutiveFailures: rec.Meta.ConsecutiveFailures,
		LastFailureReason:   rec.Meta.LastFailureReason,
		ClockSkewMs:         rec.Meta.ClockSkewMs,
		HealthReasons:       append([]string(nil), rec.Meta.Health...),
	}
	if rec.Resources != nil && rec.Resources.DiskTotalBytes > 0 {
		checks.DiskFreePct = round2(rec.Resources.DiskFreePercent())
		checks.DiskUsedPct = round2(rec.Resources.DiskUsedPercent())
		if checks.DiskFreePct < DiskLowFreePercent {
			checks.DiskLow = true
		}
	}
	return NodeAlertSummary{
		NodeID:      rec.ID,
		Name:        rec.Name,
		OS:          rec.OS,
		State:       rec.State,
		LastSeenAt:  rec.LastSeenAt,
		JobsWaiting: waitingJobs,
		LastChecks:  checks,
	}
}

func cloneRequiredToolchains(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for k, v := range in {
		osKey := strings.ToLower(strings.TrimSpace(k))
		if osKey == "" || len(v) == 0 {
			continue
		}
		out[osKey] = SanitizeCapabilities(v)
	}
	return out
}

// loadRequiredToolchainsFromLockfile parses per-OS required toolchain capabilities from a
// `toolchains.lock.yaml` file (supporting `required_by_os`, `tools`, and `toolchains` sections).
func loadRequiredToolchainsFromLockfile(path string) (map[string][]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read toolchain lockfile %q: %w", path, err)
	}
	var doc struct {
		RequiredByOS map[string][]string `yaml:"required_by_os"`
		Tools        map[string]struct {
			Version string `yaml:"version"`
		} `yaml:"tools"`
		Toolchains []struct {
			Name    string `yaml:"name"`
			Version string `yaml:"version"`
		} `yaml:"toolchains"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse toolchain lockfile %q: %w", path, err)
	}
	if len(doc.RequiredByOS) > 0 {
		return cloneRequiredToolchains(doc.RequiredByOS), nil
	}

	reqs := map[string][]string{}
	addCap := func(osKey, capTok string) {
		if ValidateCapability(capTok) {
			reqs[osKey] = append(reqs[osKey], capTok)
		}
	}
	processTool := func(name, ver string) {
		n := strings.ToLower(strings.TrimSpace(name))
		v := strings.TrimSpace(ver)
		if n == "" || v == "" {
			return
		}
		switch n {
		case "xcode":
			addCap(OSMacOS, "xcode:"+v)
		case "jdk", "java":
			addCap(OSMacOS, "jdk:"+v)
			addCap(OSLinux, "jdk:"+v)
		case "android-sdk", "android_sdk":
			addCap(OSLinux, "android-sdk:"+v)
		case "dotnet":
			addCap(OSWindows, "windows:msbuild")
			addCap(OSWindows, "dotnet:"+v)
		case "windows-sdk", "windows_sdk":
			addCap(OSWindows, "windows-sdk:"+v)
		}
	}
	for k, e := range doc.Tools {
		processTool(k, e.Version)
	}
	for _, e := range doc.Toolchains {
		processTool(e.Name, e.Version)
	}
	return cloneRequiredToolchains(reqs), nil
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
