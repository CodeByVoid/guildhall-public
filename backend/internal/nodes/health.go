package nodes

import (
	"context"
	"fmt"
	"time"

	"github.com/coder/websocket"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const alertDedupeWindow = 30 * time.Minute

// EvaluateLiveness runs one deterministic pass of the heartbeat, job-grace, and offline-alert
// evaluator using the Manager's injectable clock (Dev Plan §20.9, §20.18, WP-115 steps 3 & 6):
//  1. Nodes with no heartbeat/frame for >= OfflineTimeout (30 s) transition to offline.
//  2. Running jobs on nodes offline > JobGraceTimeout (120 s) are marked Interrupted via
//     JobCallbacks.OnJobInterrupted (never auto-replayed).
//  3. Nodes offline > OfflineAlertTimeout (5 min) while queued jobs are pinned/routed to them
//     emit a `node_offline` alert via AlertRaiser.
func (m *Manager) EvaluateLiveness(ctx context.Context) error {
	nowMs := m.now().UTC().UnixMilli()
	records, err := m.listNodeRecords(ctx)
	if err != nil {
		return err
	}

	offlineAfterMs := m.cfg.OfflineTimeout.Milliseconds()
	jobGraceMs := m.cfg.JobGraceTimeout.Milliseconds()
	alertAfterMs := m.cfg.OfflineAlertTimeout.Milliseconds()

	// 1. Detect missed heartbeats (>= 30 s) and transition online/draining nodes to offline.
	for i := range records {
		rec := &records[i]
		if rec.State != StateOnline && rec.State != StateDraining {
			continue
		}

		var lastSeenMs int64
		if rec.LastSeenAt != nil {
			lastSeenMs = *rec.LastSeenAt
		}
		m.mu.Lock()
		sess := m.sessions[rec.ID]
		m.mu.Unlock()
		if sess != nil {
			if sLast := sess.lastSeen(); sLast > lastSeenMs {
				lastSeenMs = sLast
			}
		}

		if lastSeenMs > 0 && nowMs-lastSeenMs >= offlineAfterMs {
			if m.markNodeOffline(ctx, rec.ID, nowMs) {
				rec.State = StateOffline
				off := nowMs
				rec.Meta.OfflineSince = &off
			}
			// Close stale session without double-marking offline.
			if sess != nil {
				m.mu.Lock()
				if m.sessions[rec.ID] == sess {
					delete(m.sessions, rec.ID)
				}
				m.mu.Unlock()
				sess.close(websocket.StatusGoingAway, "heartbeat timeout")
			}
		}
	}

	// 2. Interrupt running jobs on nodes that have remained offline > 120 s (no auto-replay).
	for i := range records {
		rec := &records[i]
		if rec.State != StateOffline {
			continue
		}
		m.mu.Lock()
		runningJob := m.nodeRunningJob[rec.ID]
		m.mu.Unlock()
		if runningJob == "" {
			continue
		}
		offlineSince := offlineSinceMs(*rec)
		if offlineSince > 0 && nowMs-offlineSince > jobGraceMs {
			m.interruptNodeJob(ctx, rec.ID, ReasonNodeOffline)
			rec.RunningJobID = ""
		}
	}

	// 3. Raise V6 `node_offline` alert for nodes offline > 5 minutes with queued pinned jobs
	// (warning by default; critical when a release/package/P0 job waits; WP-190, §20.18).
	summary := buildHealthSummary(records)
	for i := range records {
		rec := &records[i]
		if rec.State != StateOffline {
			continue
		}
		offlineSince := offlineSinceMs(*rec)
		if offlineSince <= 0 || nowMs-offlineSince <= alertAfterMs {
			continue
		}
		stats, qerr := m.inspectQueuedJobsForNode(ctx, rec.ID)
		if qerr != nil {
			m.logger.Warn("nodes: count queued jobs for offline node failed", "node_id", rec.ID, "err", qerr)
			continue
		}
		if stats.Total <= 0 {
			continue
		}

		severity := "warning"
		if stats.HasCritical {
			severity = "critical"
		}

		m.mu.Lock()
		lastRaised := m.offlineAlerts[rec.ID]
		lastSev := m.offlineAlertSev[rec.ID]
		m.mu.Unlock()
		severityRose := severity == "critical" && lastSev != "critical"
		if lastRaised > 0 && nowMs-lastRaised < alertDedupeWindow.Milliseconds() && !severityRose {
			continue
		}

		nodeSummary := buildNodeAlertSummary(*rec, stats.Total)
		alert := Alert{
			Kind:       "node_offline",
			Severity:   severity,
			Source:     "nodes",
			SubjectRef: rec.ID,
			TitleKey:   "alert.node_offline.title",
			DedupeKey:  "node_offline:" + rec.ID,
			Params: map[string]any{
				"node_id":       rec.ID,
				"name":          rec.Name,
				"os":            rec.OS,
				"state":         rec.State,
				"waiting_jobs":  stats.Total,
				"has_critical":  stats.HasCritical,
				"offline_since": offlineSince,
				"last_seen_at":  rec.LastSeenAt,
				"last_checks":   nodeSummary.LastChecks,
				"node_summary":  nodeSummary,
				"nodes_summary": summary,
			},
		}
		if err := m.alerts.Raise(ctx, alert); err != nil {
			m.logger.Warn("nodes: raise node_offline alert failed", "node_id", rec.ID, "err", err)
			continue
		}
		m.mu.Lock()
		m.offlineAlerts[rec.ID] = nowMs
		m.offlineAlertSev[rec.ID] = severity
		m.mu.Unlock()
	}

	// 4. Evaluate WP-190 node health alert rules (disk < 15%, toolchain mismatch, 3 consecutive failures).
	m.evaluateAllHealthRules(ctx, records, summary, nowMs)

	return nil
}

// HealthSummary returns the current cluster-wide build-node health summary (§20.18).
func (m *Manager) HealthSummary(ctx context.Context) (NodesHealthSummary, error) {
	records, err := m.listNodeRecords(ctx)
	if err != nil {
		return NodesHealthSummary{}, err
	}
	return buildHealthSummary(records), nil
}

func (m *Manager) markNodeOffline(ctx context.Context, nodeID string, nowMs int64) bool {
	var transitioned bool
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		row := w.QueryRowContext(ctx, selectBuildNodeSQL+` WHERE n.id = ?`, nodeID)
		cur, err := scanBuildNodeRow(row)
		if err != nil {
			return err
		}
		if cur.State == StateRevoked || cur.State == StateDisabled || cur.State == StatePending || cur.State == StateOffline {
			return nil
		}
		cur.State = StateOffline
		if cur.Meta.OfflineSince == nil {
			off := nowMs
			cur.Meta.OfflineSince = &off
		}
		if _, err := w.ExecContext(ctx, `UPDATE build_nodes SET state = ?, health_json = ? WHERE id = ?`,
			StateOffline, marshalNodeHealthMeta(cur.Meta), nodeID); err != nil {
			return err
		}
		transitioned = true
		m.enrichLiveState(&cur)
		return appendNodeStateEventTx(ctx, w, cur.ToProto(), "")
	})
	if err != nil {
		m.logger.Warn("nodes: mark node offline failed", "node_id", nodeID, "err", err)
		return false
	}
	return transitioned
}

func (m *Manager) resolveOfflineAlert(ctx context.Context, nodeID string) {
	m.mu.Lock()
	_, hadAlert := m.offlineAlerts[nodeID]
	delete(m.offlineAlerts, nodeID)
	delete(m.offlineAlertSev, nodeID)
	m.mu.Unlock()

	if !hadAlert {
		return
	}
	if resolver, ok := m.alerts.(AlertResolver); ok {
		if err := resolver.Resolve(ctx, "node_offline:"+nodeID, "system"); err != nil {
			m.logger.Warn("nodes: resolve node_offline alert failed", "node_id", nodeID, "err", err)
		}
	}
}

func (m *Manager) inspectQueuedJobsForNode(ctx context.Context, nodeID string) (PinnedJobStats, error) {
	if m.pinnedJobCounter != nil {
		if insp, ok := m.pinnedJobCounter.(PinnedJobInspector); ok {
			return insp.InspectQueuedJobsForNode(ctx, nodeID)
		}
		cnt, err := m.pinnedJobCounter.QueuedJobsForNode(ctx, nodeID)
		return PinnedJobStats{Total: cnt}, err
	}
	var (
		total   int
		critCnt int
	)
	err := m.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT COUNT(*),
			       COALESCE(SUM(CASE WHEN lower(kind) IN ('release', 'package') OR priority = 0 THEN 1 ELSE 0 END), 0)
			FROM build_job
			WHERE state = ? AND (node_id = ? OR route = ?)`,
			string(buildq.StateQueued), nodeID, buildq.RouteNodePrefix+nodeID,
		).Scan(&total, &critCnt)
	})
	if err != nil {
		return PinnedJobStats{}, fmt.Errorf("nodes: query queued jobs for %s: %w", nodeID, err)
	}
	return PinnedJobStats{
		Total:       total,
		HasCritical: critCnt > 0,
	}, nil
}

func offlineSinceMs(rec NodeRecord) int64 {
	if rec.Meta.OfflineSince != nil && *rec.Meta.OfflineSince > 0 {
		return *rec.Meta.OfflineSince
	}
	if rec.LastSeenAt != nil && *rec.LastSeenAt > 0 {
		return *rec.LastSeenAt
	}
	return 0
}

func buildHealthSummary(records []NodeRecord) NodesHealthSummary {
	var s NodesHealthSummary
	for _, rec := range records {
		switch rec.State {
		case StateOnline:
			s.Online++
		case StateOffline:
			s.Offline++
		case StateDraining:
			s.Draining++
		case StateDisabled:
			s.Disabled++
		}
		if len(rec.Meta.Health) > 0 || rec.State == StateOffline {
			if len(rec.Meta.Health) > 0 {
				s.Unhealthy++
			}
			if len(s.Details) < 5 {
				reasons := append([]string(nil), rec.Meta.Health...)
				if rec.State == StateOffline && len(reasons) == 0 {
					reasons = []string{"offline"}
				}
				s.Details = append(s.Details, UnhealthyNodeSummary{
					ID:     rec.ID,
					Name:   rec.Name,
					State:  rec.State,
					Reason: reasons,
				})
			}
		}
	}
	return s
}

func (m *Manager) livenessLoop(ctx context.Context) {
	defer m.bgWG.Done()
	ticker := time.NewTicker(m.cfg.LivenessTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.EvaluateLiveness(ctx); err != nil && ctx.Err() == nil {
				m.logger.Warn("nodes: liveness evaluation failed", "err", err)
			}
		}
	}
}
