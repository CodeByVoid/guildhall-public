package turns

import (
	"maps"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// slotRequest describes the pools required to admit one turn or run.
type slotRequest struct {
	priority    PriorityClass
	backend     string
	profile     string
	initiatorID string
	isReporter  bool
}

// slotGrant records the exact tokens reserved by slotPools.tryAcquire so release is symmetric.
type slotGrant struct {
	agentTurn   bool
	hermesRun   bool
	reporterRun bool
	execTotal   bool
	claude      bool
	codex       bool
	acp         bool
	memberID    string
	codingTurn  bool
	backend     string
}

// slotPools enforces every concurrency cap strictly from limits.Caps (Master Plan 5.3, Part 20 C4,
// Part 21.5, Dev Plan §0.2 item 17). All checks happen under the scheduler's mutex and reserve
// all required pools atomically or hold none.
type slotPools struct {
	caps          limits.Caps
	memberTurnCap int

	agentTurnsUsed   int
	hermesRunsUsed   int
	reporterRunsUsed int
	execTotalUsed    int
	claudeUsed       int
	codexUsed        int
	acpUsed          int
	runningCoding    int
	byMember         map[string]int
	runningByBackend map[string]int
}

func newSlotPools(caps limits.Caps, memberTurnCap int) *slotPools {
	return &slotPools{
		caps:             caps,
		memberTurnCap:    memberTurnCap,
		byMember:         make(map[string]int),
		runningByBackend: make(map[string]int),
	}
}

// canAcquire checks whether all pools required by req have capacity.
// Returns (true, "", "") when all required pools can be reserved; otherwise returns
// (false, waitReason, blockingDetail) without modifying any counters.
//
// Pool order matches Master Plan C4 & Part 21.5:
//  1. optional per-member fairness cap
//  2. agent_turns (non-reporter turns & automations)
//  3. backend pools (reporter_runs + hermes_runs, or exec_total BEFORE per-kind cap + lean Codex/ACP shared slot)
func (p *slotPools) canAcquire(req slotRequest) (ok bool, reason string, detail string) {
	if !req.isReporter {
		if p.memberTurnCap > 0 && req.initiatorID != "" && p.byMember[req.initiatorID] >= p.memberTurnCap {
			return false, WaitReasonAgentSlot, "member_turns"
		}
		if p.agentTurnsUsed >= p.caps.AgentTurnsTotal() {
			return false, WaitReasonAgentSlot, "agent_turns"
		}
	}

	if req.isReporter {
		if p.reporterRunsUsed >= p.caps.ReporterRuns() {
			return false, WaitReasonAgentSlot, "reporter_runs"
		}
		if p.hermesRunsUsed >= p.caps.HermesRuns() {
			return false, WaitReasonAgentSlot, "hermes_runs"
		}
		return true, "", ""
	}

	switch req.backend {
	case adapters.KindHermes:
		if p.hermesRunsUsed >= p.caps.HermesRuns() {
			return false, WaitReasonAgentSlot, "hermes_runs"
		}
		return true, "", ""

	case adapters.KindClaudeCode:
		// Master Plan Part 21.5: total live coding executor processes checked BEFORE per-kind cap.
		if p.execTotalUsed >= p.caps.ExecutorProcessesTotal() {
			return false, WaitReasonAgentSlot, "exec_total"
		}
		if p.claudeUsed >= p.caps.ClaudeProcesses() {
			return false, WaitReasonAgentSlot, "claude_processes"
		}
		return true, "", ""

	case adapters.KindCodex:
		if p.execTotalUsed >= p.caps.ExecutorProcessesTotal() {
			return false, WaitReasonAgentSlot, "exec_total"
		}
		if p.caps.CodexACPShareSlot() && p.acpUsed > 0 {
			return false, WaitReasonAgentSlot, "shared_slot:acp"
		}
		if p.codexUsed >= p.caps.CodexProcesses() {
			return false, WaitReasonAgentSlot, "codex_processes"
		}
		return true, "", ""

	case adapters.KindACP:
		if p.execTotalUsed >= p.caps.ExecutorProcessesTotal() {
			return false, WaitReasonAgentSlot, "exec_total"
		}
		if p.caps.CodexACPShareSlot() && p.codexUsed > 0 {
			return false, WaitReasonAgentSlot, "shared_slot:codex"
		}
		if p.acpUsed >= p.caps.ACPProcesses() {
			return false, WaitReasonAgentSlot, "acp_processes"
		}
		return true, "", ""

	default:
		// Any other coding executor obeys the total coding executor cap.
		if p.execTotalUsed >= p.caps.ExecutorProcessesTotal() {
			return false, WaitReasonAgentSlot, "exec_total"
		}
		return true, "", ""
	}
}

// tryAcquire reserves every pool required by req all-or-nothing.
func (p *slotPools) tryAcquire(req slotRequest) (slotGrant, bool, string, string) {
	ok, reason, detail := p.canAcquire(req)
	if !ok {
		return slotGrant{}, false, reason, detail
	}

	g := slotGrant{
		codingTurn: isCodingTurn(req.backend, req.profile),
		backend:    req.backend,
	}
	if !req.isReporter {
		p.agentTurnsUsed++
		g.agentTurn = true
		if req.initiatorID != "" {
			p.byMember[req.initiatorID]++
			g.memberID = req.initiatorID
		}
	}
	if req.isReporter {
		p.reporterRunsUsed++
		p.hermesRunsUsed++
		g.reporterRun = true
		g.hermesRun = true
	} else {
		switch req.backend {
		case adapters.KindHermes:
			p.hermesRunsUsed++
			g.hermesRun = true
		case adapters.KindClaudeCode:
			p.execTotalUsed++
			p.claudeUsed++
			g.execTotal = true
			g.claude = true
		case adapters.KindCodex:
			p.execTotalUsed++
			p.codexUsed++
			g.execTotal = true
			g.codex = true
		case adapters.KindACP:
			p.execTotalUsed++
			p.acpUsed++
			g.execTotal = true
			g.acp = true
		default:
			p.execTotalUsed++
			g.execTotal = true
		}
	}
	if g.codingTurn {
		p.runningCoding++
	}
	if g.backend != "" {
		p.runningByBackend[g.backend]++
	}
	return g, true, "", ""
}

// release frees every pool token held by g.
func (p *slotPools) release(g slotGrant) {
	if g.agentTurn && p.agentTurnsUsed > 0 {
		p.agentTurnsUsed--
	}
	if g.hermesRun && p.hermesRunsUsed > 0 {
		p.hermesRunsUsed--
	}
	if g.reporterRun && p.reporterRunsUsed > 0 {
		p.reporterRunsUsed--
	}
	if g.execTotal && p.execTotalUsed > 0 {
		p.execTotalUsed--
	}
	if g.claude && p.claudeUsed > 0 {
		p.claudeUsed--
	}
	if g.codex && p.codexUsed > 0 {
		p.codexUsed--
	}
	if g.acp && p.acpUsed > 0 {
		p.acpUsed--
	}
	if g.memberID != "" {
		if n := p.byMember[g.memberID]; n <= 1 {
			delete(p.byMember, g.memberID)
		} else {
			p.byMember[g.memberID] = n - 1
		}
	}
	if g.codingTurn && p.runningCoding > 0 {
		p.runningCoding--
	}
	if g.backend != "" {
		if n := p.runningByBackend[g.backend]; n <= 1 {
			delete(p.runningByBackend, g.backend)
		} else {
			p.runningByBackend[g.backend] = n - 1
		}
	}
}

// capacityFor returns the effective concurrency capacity relevant to estimating slot wait ETA.
func (p *slotPools) capacityFor(backend string, isReporter bool) int {
	if isReporter {
		return minPositive(p.caps.ReporterRuns(), p.caps.HermesRuns())
	}
	switch backend {
	case adapters.KindHermes:
		return minPositive(p.caps.AgentTurnsTotal(), p.caps.HermesRuns())
	case adapters.KindClaudeCode:
		return minPositive(p.caps.AgentTurnsTotal(), minPositive(p.caps.ExecutorProcessesTotal(), p.caps.ClaudeProcesses()))
	case adapters.KindCodex:
		return minPositive(p.caps.AgentTurnsTotal(), minPositive(p.caps.ExecutorProcessesTotal(), p.caps.CodexProcesses()))
	case adapters.KindACP:
		return minPositive(p.caps.AgentTurnsTotal(), minPositive(p.caps.ExecutorProcessesTotal(), p.caps.ACPProcesses()))
	default:
		return minPositive(p.caps.AgentTurnsTotal(), p.caps.ExecutorProcessesTotal())
	}
}

func minPositive(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

func (p *slotPools) snapshot() PoolUsage {
	return PoolUsage{
		AgentTurnsUsed:     p.agentTurnsUsed,
		AgentTurnsCap:      p.caps.AgentTurnsTotal(),
		HermesRunsUsed:     p.hermesRunsUsed,
		HermesRunsCap:      p.caps.HermesRuns(),
		ReporterRunsUsed:   p.reporterRunsUsed,
		ReporterRunsCap:    p.caps.ReporterRuns(),
		ExecutorTotalUsed:  p.execTotalUsed,
		ExecutorTotalCap:   p.caps.ExecutorProcessesTotal(),
		ClaudeUsed:         p.claudeUsed,
		ClaudeCap:          p.caps.ClaudeProcesses(),
		CodexUsed:          p.codexUsed,
		CodexCap:           p.caps.CodexProcesses(),
		ACPUsed:            p.acpUsed,
		ACPCap:             p.caps.ACPProcesses(),
		CodexACPShareSlot:  p.caps.CodexACPShareSlot(),
		MemberTurnsCap:     p.memberTurnCap,
		RunningByMember:    maps.Clone(p.byMember),
		RunningCodingTurns: p.runningCoding,
	}
}

func (p *slotPools) recordMetrics(m Metrics) {
	if m == nil {
		return
	}
	m.SetSlotPoolCapacity("agent_turns", p.caps.AgentTurnsTotal())
	m.SetSlotPoolCapacity("hermes_runs", p.caps.HermesRuns())
	m.SetSlotPoolCapacity("reporter_runs", p.caps.ReporterRuns())
	m.SetSlotPoolCapacity("exec_total", p.caps.ExecutorProcessesTotal())
	m.SetSlotPoolCapacity("claude_live", p.caps.ClaudeProcesses())
	m.SetSlotPoolCapacity("codex_live", p.caps.CodexProcesses())
	m.SetSlotPoolCapacity("acp_live", p.caps.ACPProcesses())

	m.SetSlotPoolUsed("agent_turns", p.agentTurnsUsed)
	m.SetSlotPoolUsed("hermes_runs", p.hermesRunsUsed)
	m.SetSlotPoolUsed("reporter_runs", p.reporterRunsUsed)
	m.SetSlotPoolUsed("exec_total", p.execTotalUsed)
	m.SetSlotPoolUsed("claude_live", p.claudeUsed)
	m.SetSlotPoolUsed("codex_live", p.codexUsed)
	m.SetSlotPoolUsed("acp_live", p.acpUsed)

	for _, b := range []string{adapters.KindHermes, adapters.KindClaudeCode, adapters.KindCodex, adapters.KindACP} {
		m.SetTurnsRunning(b, p.runningByBackend[b])
	}
}
