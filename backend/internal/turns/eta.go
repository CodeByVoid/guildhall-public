package turns

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// etaTracker keeps bounded rolling duration samples (last 20) for completed turns and critical
// memory-guard episodes (R48, Dev Plan §19.19, Master Plan C4, WP-196).
// Invariant: estimates are emitted ONLY when >= minSamples (3) exist.
type etaTracker struct {
	windowSize int
	minSamples int

	allTurnDurations []time.Duration
	byBackend        map[string][]time.Duration
	memEpisodes      []time.Duration
}

func newETATracker(windowSize, minSamples int) *etaTracker {
	if windowSize <= 0 {
		windowSize = DefaultETASampleWindow
	}
	if minSamples <= 0 {
		minSamples = DefaultETAMinSamples
	}
	return &etaTracker{
		windowSize: windowSize,
		minSamples: minSamples,
		byBackend:  make(map[string][]time.Duration),
	}
}

// recordTurnDuration appends one completed turn duration sample (ignoring non-positive durations).
func (e *etaTracker) recordTurnDuration(backend string, d time.Duration) {
	if d <= 0 {
		return
	}
	e.allTurnDurations = appendBounded(e.allTurnDurations, d, e.windowSize)
	if backend != "" {
		e.byBackend[backend] = appendBounded(e.byBackend[backend], d, e.windowSize)
	}
}

// recordMemoryEpisode appends one critical memory-guard episode duration.
func (e *etaTracker) recordMemoryEpisode(d time.Duration) {
	if d <= 0 {
		return
	}
	e.memEpisodes = appendBounded(e.memEpisodes, d, e.windowSize)
}

// medianTurnDuration returns the median duration of the last <=20 turns when at least 3 samples exist.
func (e *etaTracker) medianTurnDuration(backend string) (time.Duration, bool) {
	if s := e.byBackend[backend]; len(s) >= e.minSamples {
		return medianDuration(s), true
	}
	if len(e.allTurnDurations) >= e.minSamples {
		return medianDuration(e.allTurnDurations), true
	}
	return 0, false
}

// memoryExpectedSeconds returns the median duration of the last <=20 critical memory episodes
// rounded up to whole minutes (minimum 60 s) when >= 3 samples exist, or (0, false) otherwise.
func (e *etaTracker) memoryExpectedSeconds() (int64, bool) {
	if len(e.memEpisodes) < e.minSamples {
		return 0, false
	}
	med := medianDuration(e.memEpisodes)
	mins := math.Ceil(med.Seconds() / 60.0)
	if mins < 1 {
		mins = 1
	}
	return int64(mins) * 60, true
}

// estimateAgentSlotETA simulates slot availability for a waiting turn at 1-based position nAhead
// across `capacity` slots given the start times of currently running turns on those slots.
// Returns (0, false) whenever fewer than 3 duration samples exist (R48, WP-196).
func (e *etaTracker) estimateAgentSlotETA(
	now time.Time,
	backend string,
	nAhead int,
	capacity int,
	runningStarts []time.Time,
) (int64, bool) {
	median, ok := e.medianTurnDuration(backend)
	if !ok {
		return 0, false
	}
	if capacity <= 0 {
		capacity = 1
	}
	if nAhead <= 0 {
		nAhead = 1
	}

	// Build simulated slot completion times relative to now.
	slots := make([]time.Duration, 0, capacity)
	for _, st := range runningStarts {
		elapsed := now.Sub(st)
		if elapsed < 0 {
			elapsed = 0
		}
		rem := median - elapsed
		if rem < 0 {
			rem = 0
		}
		slots = append(slots, rem)
	}
	// If fewer running turns were passed than capacity (e.g., blocked on another shared pool),
	// treat remaining slots as finishing in one median turn.
	for len(slots) < capacity {
		slots = append(slots, median)
	}
	if len(slots) > capacity {
		slices.Sort(slots)
		slots = slots[:capacity]
	}

	// Assign the (nAhead - 1) earlier waiting candidates to whichever slot frees first.
	for i := 0; i < nAhead-1; i++ {
		minIdx := 0
		for j := 1; j < len(slots); j++ {
			if slots[j] < slots[minIdx] {
				minIdx = j
			}
		}
		slots[minIdx] += median
	}

	// Our candidate starts as soon as the earliest slot frees.
	best := slots[0]
	for j := 1; j < len(slots); j++ {
		if slots[j] < best {
			best = slots[j]
		}
	}
	return now.UTC().Add(best).UnixMilli(), true
}

func appendBounded(list []time.Duration, d time.Duration, maxLen int) []time.Duration {
	list = append(list, d)
	if len(list) > maxLen {
		list = list[len(list)-maxLen:]
	}
	return list
}

func medianDuration(in []time.Duration) time.Duration {
	cp := slices.Clone(in)
	slices.Sort(cp)
	n := len(cp)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

// resolveWindowTimestamps converts configured window start/end strings (HH:MM in hub local time,
// RFC3339, or unix ms) into UTC millisecond timestamps without ever hardcoding any default clock time.
// Handles windows that cross midnight (e.g. "22:00" to "02:00", Dev Plan §19.18).
func resolveWindowTimestamps(
	now time.Time,
	loc *time.Location,
	startStr, endStr string,
	explicitStartAt, explicitEndAt *int64,
) (*int64, *int64) {
	if explicitStartAt != nil || explicitEndAt != nil {
		return cloneInt64Ptr(explicitStartAt), cloneInt64Ptr(explicitEndAt)
	}
	if loc == nil {
		loc = time.Local
	}
	localNow := now.In(loc)

	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)
	if startStr == "" && endStr == "" {
		return nil, nil
	}

	// Fast-path: RFC3339 or unix ms timestamps.
	if sMs, ok := parseAbsoluteTimeMs(startStr); ok {
		var ePtr *int64
		if eMs, eok := parseAbsoluteTimeMs(endStr); eok {
			ePtr = &eMs
		}
		return &sMs, ePtr
	}

	// Standard HH:MM hub-local clock format (Dev Plan §19.18).
	sh, sm, sok := parseClockHHMM(startStr)
	eh, em, eok := parseClockHHMM(endStr)
	if !sok && !eok {
		return nil, nil
	}

	year, month, day := localNow.Date()
	if sok && eok {
		startToday := time.Date(year, month, day, sh, sm, 0, 0, loc)
		endToday := time.Date(year, month, day, eh, em, 0, 0, loc)

		var winStart, winEnd time.Time
		if !endToday.After(startToday) {
			// Crosses midnight (e.g. 22:00 -> 02:00).
			if localNow.Before(endToday) {
				// Currently in the post-midnight half: started yesterday, ends today.
				winStart = startToday.AddDate(0, 0, -1)
				winEnd = endToday
			} else {
				// Started today (or starting later today), ends tomorrow.
				winStart = startToday
				winEnd = endToday.AddDate(0, 0, 1)
			}
		} else {
			winStart = startToday
			winEnd = endToday
			if !localNow.Before(winEnd) {
				// Today's window already ended; point to next occurrence.
				winStart = winStart.AddDate(0, 0, 1)
				winEnd = winEnd.AddDate(0, 0, 1)
			}
		}
		sMs := winStart.UTC().UnixMilli()
		eMs := winEnd.UTC().UnixMilli()
		return &sMs, &eMs
	}

	if sok {
		t := time.Date(year, month, day, sh, sm, 0, 0, loc).UTC().UnixMilli()
		return &t, nil
	}
	endT := time.Date(year, month, day, eh, em, 0, 0, loc)
	if !endT.After(localNow) {
		endT = endT.AddDate(0, 0, 1)
	}
	eMs := endT.UTC().UnixMilli()
	return nil, &eMs
}

func parseAbsoluteTimeMs(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().UnixMilli(), true
	}
	if len(raw) >= 12 {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 {
			return ms, true
		}
	}
	return 0, false
}

func parseClockHHMM(raw string) (hour, min int, ok bool) {
	parts := strings.Split(raw, ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
