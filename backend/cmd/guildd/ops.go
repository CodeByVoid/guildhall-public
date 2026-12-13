package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// ---------- Late-binding hubstatus adapters (break startup ordering cycles) ----------

type lateHubBroadcaster struct {
	hub atomic.Pointer[stream.Hub]
}

func (b *lateHubBroadcaster) Set(h *stream.Hub) {
	b.hub.Store(h)
}

func (b *lateHubBroadcaster) UpdateHubStatus(status *v1.HubStatus) {
	if h := b.hub.Load(); h != nil {
		h.UpdateHubStatus(status)
	}
}

func (b *lateHubBroadcaster) Publish(ctx context.Context, topic, event string, payload any) error {
	if h := b.hub.Load(); h != nil {
		return h.Publish(ctx, topic, event, payload)
	}
	return nil
}

type lateMemSource struct {
	guard func() *mempressure.Guard
}

func (s lateMemSource) MemorySnapshot(ctx context.Context) hubstatus.MemorySnapshot {
	if s.guard == nil {
		return hubstatus.MemorySnapshot{}
	}
	g := s.guard()
	if g == nil {
		return hubstatus.MemorySnapshot{}
	}
	return hubstatus.MemGuardSource{Guard: g}.MemorySnapshot(ctx)
}

type lateDiskSource struct {
	mon   func() *disk.Monitor
	class limits.DiskClass
}

func (s lateDiskSource) DiskSnapshot(ctx context.Context) hubstatus.DiskSnapshot {
	if s.mon == nil {
		return hubstatus.DiskSnapshot{Class: s.class}
	}
	m := s.mon()
	if m == nil {
		return hubstatus.DiskSnapshot{Class: s.class}
	}
	return hubstatus.DiskMonitorSource{Monitor: m, Class: s.class}.DiskSnapshot(ctx)
}

// ---------- Runtime stats source for GetHubStatus & /local-admin ----------

type daemonRuntimeSource struct {
	d *daemon
}

func (s daemonRuntimeSource) RuntimeSnapshot(ctx context.Context) hubstatus.RuntimeSnapshot {
	var turnsRunning int32
	if s.d.store != nil {
		_ = s.d.store.Read(ctx, func(r *store.Reader) error {
			return r.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM turn WHERE state IN ('Starting', 'Running', 'Steering')`).Scan(&turnsRunning)
		})
	}
	var drainingTurns int32
	if s.d.drainCtrl != nil && s.d.drainCtrl.IsDraining() {
		drainingTurns = turnsRunning
	}
	return hubstatus.RuntimeSnapshot{
		HermesCap:     int32(s.d.caps.HermesProcesses()),        //nolint:gosec // small cap
		ExecutorsCap:  int32(s.d.caps.ExecutorProcessesTotal()), //nolint:gosec // small cap
		TurnsRunning:  turnsRunning,
		TurnsCap:      int32(s.d.caps.AgentTurnsTotal()), //nolint:gosec // small cap
		DrainingTurns: drainingTurns,
		BootID:        s.d.bootID,
		GuilddVersion: s.d.version,
		StartedAt:     s.d.startedAt,
		SafeMode:      s.d.safeMode.Load(),
	}
}

// ---------- Kill switch state (shared between RPC & /local-admin emergency control) ----------

type hubKillSwitchState struct {
	mu                 sync.RWMutex
	on                 bool
	scope              string
	includeBuildIntake bool
	auditLog           *audit.Log
	onChange           func()
}

func (k *hubKillSwitchState) KillSwitchSnapshot(_ context.Context) hubstatus.KillSwitchSnapshot {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return hubstatus.KillSwitchSnapshot{
		On:                 k.on,
		Scope:              k.scope,
		IncludeBuildIntake: k.includeBuildIntake,
	}
}

func (k *hubKillSwitchState) Set(ctx context.Context, actor string, on bool, scope string, includeBuildIntake bool) (hubstatus.KillSwitchSnapshot, error) {
	if scope == "" {
		scope = "all"
	}
	k.mu.Lock()
	k.on = on
	k.scope = scope
	k.includeBuildIntake = includeBuildIntake
	snap := hubstatus.KillSwitchSnapshot{
		On:                 k.on,
		Scope:              k.scope,
		IncludeBuildIntake: k.includeBuildIntake,
	}
	k.mu.Unlock()

	if k.auditLog != nil {
		if actor == "" {
			actor = "system"
		}
		_, _ = k.auditLog.Append(ctx, audit.Entry{
			Actor:  actor,
			Action: "kill_switch.updated",
			Target: scope,
			Details: map[string]any{
				"on":                   on,
				"scope":                scope,
				"include_build_intake": includeBuildIntake,
			},
		})
	}
	if k.onChange != nil {
		k.onChange()
	}
	return snap, nil
}

func (k *hubKillSwitchState) ToggleKillSwitch(ctx context.Context, actor, scope string) (hubstatus.KillSwitchSnapshot, error) {
	k.mu.RLock()
	cur := k.on
	k.mu.RUnlock()
	return k.Set(ctx, actor, !cur, scope, !cur)
}

// ---------- Hub drain controller (for `guildctl upgrade` and /local-admin) ----------

type hubDrainController struct {
	store    *store.Store
	auditLog *audit.Log
	bootID   string
	onChange func()

	mu         sync.RWMutex
	draining   bool
	reason     string
	startedAt  time.Time
	deadlineAt time.Time
}

func (c *hubDrainController) IsDraining() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.draining
}

func (c *hubDrainController) Status(ctx context.Context) (hubstatus.DrainStatus, error) {
	var activeTurns, activeJobs int32
	if c.store != nil {
		if err := c.store.Read(ctx, func(r *store.Reader) error {
			if err := r.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM turn WHERE state IN ('Starting', 'Running', 'Steering')`).Scan(&activeTurns); err != nil {
				return err
			}
			return r.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM build_job WHERE state IN ('Preparing', 'Running')`).Scan(&activeJobs)
		}); err != nil {
			return hubstatus.DrainStatus{}, err
		}
	}
	c.mu.RLock()
	st := hubstatus.DrainStatus{
		Draining:    c.draining,
		Reason:      c.reason,
		ActiveTurns: activeTurns,
		ActiveJobs:  activeJobs,
		BootID:      c.bootID,
	}
	if !c.startedAt.IsZero() {
		st.StartedAt = c.startedAt.UTC().UnixMilli()
	}
	if !c.deadlineAt.IsZero() {
		st.DeadlineAt = c.deadlineAt.UTC().UnixMilli()
	}
	c.mu.RUnlock()
	return st, nil
}

func (c *hubDrainController) StartDrain(ctx context.Context, reason string, timeout time.Duration) (hubstatus.DrainStatus, error) {
	if reason == "" {
		reason = "upgrade"
	}
	now := time.Now().UTC()
	c.mu.Lock()
	if !c.draining {
		c.draining = true
		c.reason = reason
		c.startedAt = now
		if timeout > 0 {
			c.deadlineAt = now.Add(timeout)
		} else {
			c.deadlineAt = time.Time{}
		}
	}
	c.mu.Unlock()

	if c.auditLog != nil {
		_, _ = c.auditLog.Append(ctx, audit.Entry{
			Actor:  "local-admin",
			Action: "hub.drain_started",
			Target: c.bootID,
			Details: map[string]any{
				"reason":    reason,
				"timeout_s": int(timeout.Seconds()),
			},
		})
	}
	if c.onChange != nil {
		c.onChange()
	}
	return c.Status(ctx)
}

func (c *hubDrainController) CancelDrain(ctx context.Context) (hubstatus.DrainStatus, error) {
	c.mu.Lock()
	c.draining = false
	c.reason = ""
	c.startedAt = time.Time{}
	c.deadlineAt = time.Time{}
	c.mu.Unlock()

	if c.auditLog != nil {
		_, _ = c.auditLog.Append(ctx, audit.Entry{
			Actor:  "local-admin",
			Action: "hub.drain_cancelled",
			Target: c.bootID,
		})
	}
	if c.onChange != nil {
		c.onChange()
	}
	return c.Status(ctx)
}

// InterruptLiveTurns marks all live turns (Starting, Running, Steering) Interrupted with end_reason = reason
// (for example "upgrade"), marks affected threads Interrupted, and appends thread.interrupted events.
// Interrupted turns wait for a person and are never auto-replayed (Dev Plan §3.9, Master Plan 11.4).
func (c *hubDrainController) InterruptLiveTurns(ctx context.Context, reason string) (hubstatus.DrainInterruptResult, error) {
	if reason == "" {
		reason = "upgrade"
	}
	nowMs := time.Now().UTC().UnixMilli()
	res := hubstatus.DrainInterruptResult{
		Reason:           reason,
		InterruptedTurns: []string{},
		InterruptedAt:    nowMs,
	}
	if c.store == nil {
		return res, nil
	}

	type liveTurn struct {
		id       string
		threadID string
	}
	var live []liveTurn
	err := c.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, thread_id
			FROM turn
			WHERE state IN ('Starting', 'Running', 'Steering')
			ORDER BY started_at, id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var lt liveTurn
			if err := rows.Scan(&lt.id, &lt.threadID); err != nil {
				return err
			}
			live = append(live, lt)
		}
		return rows.Err()
	})
	if err != nil {
		return res, err
	}

	if len(live) > 0 {
		err = c.store.Tx(ctx, func(w *store.Writer) error {
			for _, lt := range live {
				execRes, err := w.ExecContext(ctx, `
					UPDATE turn
					SET state = 'Interrupted', ended_at = ?, end_reason = ?
					WHERE id = ? AND state IN ('Starting', 'Running', 'Steering')`,
					nowMs, reason, lt.id)
				if err != nil {
					return err
				}
				n, _ := execRes.RowsAffected()
				if n == 0 {
					continue
				}
				res.InterruptedTurns = append(res.InterruptedTurns, lt.id)
				if _, err := w.ExecContext(ctx, `
					UPDATE thread SET status = 'Interrupted', updated_at = ?
					WHERE id = ?`,
					nowMs, lt.threadID); err != nil {
					return err
				}
				payload, err := json.Marshal(map[string]any{
					"thread_id": lt.threadID,
					"turn_id":   lt.id,
					"reason":    reason,
					"confirmed": []string{},
					"uncertain": []string{},
				})
				if err != nil {
					return err
				}
				if _, err := w.AppendEvent(ctx, "thread:"+lt.threadID, "thread.interrupted", payload); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return res, err
		}
	}

	if c.auditLog != nil {
		_, _ = c.auditLog.Append(ctx, audit.Entry{
			Actor:  "local-admin",
			Action: "hub.drain_interrupted",
			Target: c.bootID,
			Details: map[string]any{
				"reason":            reason,
				"interrupted_count": len(res.InterruptedTurns),
				"interrupted_turns": res.InterruptedTurns,
			},
		})
	}
	if c.onChange != nil {
		c.onChange()
	}
	return res, nil
}

// ---------- /healthz handler with C23 power.state & draining status ----------

func (d *daemon) buildHealthzHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()

		resp := hubstatus.HealthzPayload{
			Status:  "ok",
			BootID:  d.bootID,
			Version: d.version,
		}
		code := http.StatusOK

		if d.store != nil {
			checkErr := d.store.Read(ctx, func(rd *store.Reader) error {
				var one int
				return rd.QueryRowContext(ctx, "SELECT 1").Scan(&one)
			})
			if checkErr != nil {
				d.log.Warn("healthz: store read failed", "err", checkErr)
				resp.Status = "unavailable"
				code = http.StatusServiceUnavailable
			}
		}
		if code == http.StatusOK && d.recoveryRun != nil && d.recoveryRun.Recovering() {
			resp.Status = "recovering"
			resp.Recovering = true
		}
		if d.drainCtrl != nil && d.drainCtrl.IsDraining() {
			resp.Draining = true
		}
		if d.statusAgg != nil {
			st := d.statusAgg.Snapshot(ctx)
			if ups := st.GetUps(); ups != nil {
				resp.Power = &hubstatus.HealthPowerPayload{
					State:       hubstatus.UPSStateString(ups.GetState()),
					OnBattery:   ups.GetOnBattery(),
					Percent:     ups.GetPercent(),
					MinutesLeft: ups.GetMinutesLeft(),
				}
			}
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
