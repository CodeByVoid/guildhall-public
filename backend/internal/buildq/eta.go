package buildq

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type etaKey struct {
	projectID string
	class     ResourceClass
}

// etaEstimator computes V6 median job durations per (project, resource_class) over the last
// sampleLimit (20) finished jobs (Succeeded or Failed), returning no estimate below minSamples (3)
// per Dev Plan §4.3, R48, and Master Plan C12.
type etaEstimator struct {
	sampleLimit int
	minSamples  int
	minRemMs    int64
	samples     map[etaKey][]int64 // newest-last sliding window of durations in ms (len <= sampleLimit)
}

func newETAEstimator(sampleLimit, minSamples int) *etaEstimator {
	if sampleLimit <= 0 {
		sampleLimit = DefaultETASampleLimit
	}
	if minSamples <= 0 {
		minSamples = DefaultETAMinSamples
	}
	return &etaEstimator{
		sampleLimit: sampleLimit,
		minSamples:  minSamples,
		minRemMs:    int64(DefaultMinRemainingETA / time.Millisecond),
		samples:     make(map[etaKey][]int64),
	}
}

// loadFromStore hydrates the per-(project, class) sliding windows from existing completed
// build_job rows in SQLite so ETAs survive guildd restarts without requiring extra tables.
func (e *etaEstimator) loadFromStore(ctx context.Context, st *store.Store) error {
	if st == nil {
		return nil
	}
	var perKey map[etaKey][]int64
	err := st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT COALESCE(project_id, ''), resource_class, started_at, ended_at
			FROM build_job
			WHERE state IN ('Succeeded', 'Failed')
			  AND started_at IS NOT NULL
			  AND ended_at IS NOT NULL
			  AND ended_at > started_at
			ORDER BY ended_at DESC, id DESC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		perKey = make(map[etaKey][]int64)
		for rows.Next() {
			var (
				projID string
				rcStr  string
				start  sql.NullInt64
				end    sql.NullInt64
			)
			if err := rows.Scan(&projID, &rcStr, &start, &end); err != nil {
				return err
			}
			if !start.Valid || !end.Valid || end.Int64 <= start.Int64 {
				continue
			}
			rc := ResourceClass(rcStr)
			if !validResourceClass(rc) {
				rc = ClassStandard
			}
			k := etaKey{projectID: projID, class: rc}
			if len(perKey[k]) >= e.sampleLimit {
				continue
			}
			perKey[k] = append(perKey[k], end.Int64-start.Int64)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	// Rows were read newest-first; reverse each slice so chronological order is oldest->newest.
	for k, desc := range perKey {
		for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
			desc[i], desc[j] = desc[j], desc[i]
		}
		e.samples[k] = desc
	}
	return nil
}

// Record appends one completed job's duration (Succeeded or Failed only) into the sliding window.
func (e *etaEstimator) Record(projectID string, class ResourceClass, state State, durationMs int64) {
	if state != StateSucceeded && state != StateFailed {
		return
	}
	if durationMs <= 0 {
		return
	}
	if !validResourceClass(class) {
		class = ClassStandard
	}
	k := etaKey{projectID: projectID, class: class}
	list := append(e.samples[k], durationMs)
	if len(list) > e.sampleLimit {
		list = append([]int64(nil), list[len(list)-e.sampleLimit:]...)
	}
	e.samples[k] = list
}

// SampleCount returns the number of recorded samples for (projectID, class).
func (e *etaEstimator) SampleCount(projectID string, class ResourceClass) int {
	if !validResourceClass(class) {
		class = ClassStandard
	}
	return len(e.samples[etaKey{projectID: projectID, class: class}])
}

// MedianMs returns the median duration in milliseconds for (projectID, class), or (0, false) when
// fewer than minSamples (3) completed jobs have been observed (R48).
func (e *etaEstimator) MedianMs(projectID string, class ResourceClass) (int64, bool) {
	if !validResourceClass(class) {
		class = ClassStandard
	}
	list := e.samples[etaKey{projectID: projectID, class: class}]
	if len(list) < e.minSamples {
		return 0, false
	}
	cp := make([]int64, len(list))
	copy(cp, list)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2], true
	}
	return (cp[n/2-1] + cp[n/2]) / 2, true
}

// slotCursor models when a single execution slot is next projected to become free.
type slotCursor struct {
	id     string // "hub" | "node:<id>" | "cloud:<id>"
	freeAt int64
	known  bool
}

// etaSimulation holds per-job projected ETAs and estimated hub wait times (used for overflow_after).
type etaSimulation struct {
	jobETA  map[string]*int64
	hubWait map[string]time.Duration
}

// simulateETAs walks the ordered queue and projects start times per Dev Plan §4.3 and C12:
//   - Running slot becomes free at now + max(30s, median - elapsed) (or unknown if < 3 samples).
//   - Idle slot is free at now.
//   - If a job itself or any job ahead of it on its target lacks >= 3 samples, its eta_at is nil.
//   - Window-routed jobs are clamped to >= window.NextStartAt when the window is not active.
//   - Paused/kill-switched/guarded/held/node_offline jobs have eta_at = nil.
func (e *etaEstimator) simulateETAs(
	nowMs int64,
	globalBlocked bool,
	window WindowState,
	running []*Job,
	queued []*Job,
	nodes []NodeInfo,
	runners []CloudRunnerInfo,
	targetTargets func(j *Job) []string,
) etaSimulation {
	sim := etaSimulation{
		jobETA:  make(map[string]*int64, len(queued)),
		hubWait: make(map[string]time.Duration, len(queued)),
	}
	if globalBlocked {
		return sim
	}

	// Build initial slot cursors from idle targets and currently Preparing/Running jobs.
	hubSlot := &slotCursor{id: RouteHub, freeAt: nowMs, known: true}
	windowHubSlot := &slotCursor{id: RouteWindow, freeAt: nowMs, known: true}

	nodeSlots := make(map[string]*slotCursor, len(nodes))
	for _, n := range nodes {
		if n.IsAssignable() {
			nodeSlots[RouteNodePrefix+n.ID] = &slotCursor{
				id:     RouteNodePrefix + n.ID,
				freeAt: nowMs,
				known:  true,
			}
		}
	}

	cloudSlots := make(map[string][]*slotCursor, len(runners))
	for _, r := range runners {
		if !r.IsDispatchable(nowMs) {
			continue
		}
		slots := make([]*slotCursor, r.MaxSlots())
		for i := range slots {
			slots[i] = &slotCursor{
				id:     cloudRouteID(r),
				freeAt: nowMs,
				known:  true,
			}
		}
		cloudSlots[cloudRouteID(r)] = slots
	}

	// Account for currently Preparing/Running jobs on their active slot.
	remainingFor := func(r *Job) (int64, bool) {
		medMs, ok := e.MedianMs(r.ProjectID, r.ResourceClass)
		if !ok {
			return 0, false
		}
		var elapsed int64
		if r.StartedAt != nil && nowMs > *r.StartedAt {
			elapsed = nowMs - *r.StartedAt
		}
		rem := medMs - elapsed
		if rem < e.minRemMs {
			rem = e.minRemMs
		}
		return nowMs + rem, true
	}

	cloudUsed := make(map[string]int)
	for _, r := range running {
		freeAt, known := remainingFor(r)
		switch {
		case r.RanOn == RouteHub || r.RanOn == "" || r.RanOn == RouteWindow:
			hubSlot.freeAt = freeAt
			hubSlot.known = known
			windowHubSlot.freeAt = freeAt
			windowHubSlot.known = known
		case strings.HasPrefix(r.RanOn, RouteNodePrefix):
			if sc, ok := nodeSlots[r.RanOn]; ok {
				sc.freeAt = freeAt
				sc.known = known
			}
		case strings.HasPrefix(r.RanOn, RouteCloudPrefix):
			if slots, ok := cloudSlots[r.RanOn]; ok {
				idx := cloudUsed[r.RanOn]
				if idx < len(slots) {
					slots[idx].freeAt = freeAt
					slots[idx].known = known
					cloudUsed[r.RanOn] = idx + 1
				}
			}
		}
	}

	for _, j := range queued {
		if j.State != StateQueued {
			continue
		}
		// Jobs blocked by operational guards or offline nodes get no ETA (Master Plan C12).
		if j.WaitReason == WaitReasonPaused ||
			j.WaitReason == WaitReasonKillSwitch ||
			j.WaitReason == WaitReasonDiskGuard ||
			j.WaitReason == WaitReasonMemoryGuard ||
			j.WaitReason == WaitReasonPower ||
			j.WaitReason == WaitReasonNodeOffline ||
			j.WaitReason == WaitReasonSignoffRequired {
			continue
		}

		// Record current projected hub wait for overflow_after checks before advancing hubSlot.
		if hubSlot.known && hubSlot.freeAt > nowMs {
			sim.hubWait[j.ID] = time.Duration(hubSlot.freeAt-nowMs) * time.Millisecond
		}

		jobMedMs, hasJobMed := e.MedianMs(j.ProjectID, j.ResourceClass)
		targets := targetTargets(j)
		if len(targets) == 0 {
			continue
		}

		// Dedicated exclusive-window path: start never earlier than window.NextStartAt (§4.3).
		if len(targets) == 1 && targets[0] == RouteWindow {
			if !window.Active && window.NextStartAt == nil {
				continue
			}
			if !windowHubSlot.known || !hasJobMed {
				windowHubSlot.known = false
				continue
			}
			startAt := windowHubSlot.freeAt
			if !window.Active && window.NextStartAt != nil && startAt < *window.NextStartAt {
				startAt = *window.NextStartAt
			}
			if hubSlot.known && startAt < hubSlot.freeAt {
				startAt = hubSlot.freeAt
			}
			eta := startAt
			sim.jobETA[j.ID] = &eta
			windowHubSlot.freeAt = startAt + jobMedMs
			continue
		}

		// Collect candidate slot cursors for j's eligible targets.
		var candidates []*slotCursor
		for _, t := range targets {
			switch {
			case t == RouteHub:
				candidates = append(candidates, hubSlot)
			case strings.HasPrefix(t, RouteNodePrefix):
				if sc, ok := nodeSlots[t]; ok {
					candidates = append(candidates, sc)
				}
			case strings.HasPrefix(t, RouteCloudPrefix):
				if slots, ok := cloudSlots[t]; ok {
					candidates = append(candidates, slots...)
				}
			}
		}
		if len(candidates) == 0 {
			continue
		}

		// Choose the earliest-available known slot; if none is known or j lacks samples, ETA is nil
		// and the target slot becomes unknown for jobs behind j (§4.3).
		var best *slotCursor
		for _, sc := range candidates {
			if !sc.known {
				continue
			}
			if best == nil || sc.freeAt < best.freeAt {
				best = sc
			}
		}
		if best == nil || !hasJobMed {
			// Mark first candidate unknown if j lacks samples so jobs behind j also get nil ETA.
			if !hasJobMed {
				if best != nil {
					best.known = false
				} else {
					candidates[0].known = false
				}
			}
			continue
		}

		eta := best.freeAt
		sim.jobETA[j.ID] = &eta
		best.freeAt = eta + jobMedMs
		if best == hubSlot && windowHubSlot.known && windowHubSlot.freeAt < hubSlot.freeAt {
			windowHubSlot.freeAt = hubSlot.freeAt
		}
	}

	return sim
}
