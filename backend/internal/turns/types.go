package turns

import (
	"fmt"
	"slices"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
)

// Turn lifecycle states persisted in SQLite `turn.state` (Master Plan 7.3, C4).
// Title Case matches migration `0002_v5.sql`'s partial unique index `turn_live`
// (`WHERE state IN ('Starting','Running','Steering')`) and `internal/recovery` step 3.
type State string

const (
	StatePending     State = "Pending"
	StateWaiting     State = "Waiting"
	StateStarting    State = "Starting"
	StateRunning     State = "Running"
	StateSteering    State = "Steering"
	StateCompleted   State = "Completed"
	StateFailed      State = "Failed"
	StateStopped     State = "Stopped"
	StateInterrupted State = "Interrupted"
)

// IsLive reports whether the state represents an active turn occupying thread and pool slots.
func (s State) IsLive() bool {
	switch s {
	case StateStarting, StateRunning, StateSteering, StateWaiting:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether the state is final.
func (s State) IsTerminal() bool {
	switch s {
	case StateCompleted, StateFailed, StateStopped, StateInterrupted:
		return true
	default:
		return false
	}
}

// ToProto converts a Turn State into the canonical protobuf TurnState enum.
func (s State) ToProto() v1.TurnState {
	switch s {
	case StatePending:
		return v1.TurnState_TURN_STATE_PENDING
	case StateWaiting:
		return v1.TurnState_TURN_STATE_WAITING
	case StateStarting:
		return v1.TurnState_TURN_STATE_STARTING
	case StateRunning:
		return v1.TurnState_TURN_STATE_RUNNING
	case StateSteering:
		return v1.TurnState_TURN_STATE_STEERING
	case StateCompleted:
		return v1.TurnState_TURN_STATE_COMPLETED
	case StateFailed:
		return v1.TurnState_TURN_STATE_FAILED
	case StateStopped:
		return v1.TurnState_TURN_STATE_STOPPED
	case StateInterrupted:
		return v1.TurnState_TURN_STATE_INTERRUPTED
	default:
		return v1.TurnState_TURN_STATE_UNSPECIFIED
	}
}

// StateFromProto converts a protobuf TurnState to State.
func StateFromProto(ts v1.TurnState) State {
	switch ts {
	case v1.TurnState_TURN_STATE_PENDING:
		return StatePending
	case v1.TurnState_TURN_STATE_WAITING:
		return StateWaiting
	case v1.TurnState_TURN_STATE_STARTING:
		return StateStarting
	case v1.TurnState_TURN_STATE_RUNNING:
		return StateRunning
	case v1.TurnState_TURN_STATE_STEERING:
		return StateSteering
	case v1.TurnState_TURN_STATE_COMPLETED:
		return StateCompleted
	case v1.TurnState_TURN_STATE_FAILED:
		return StateFailed
	case v1.TurnState_TURN_STATE_STOPPED:
		return StateStopped
	case v1.TurnState_TURN_STATE_INTERRUPTED:
		return StateInterrupted
	default:
		return StateFailed
	}
}

// Canonical lower_snake `turn.waiting` reasons (Master Plan C4, R13, contracts/errors.md, WP-102).
const (
	WaitReasonAgentSlot       = "agent_slot"
	WaitReasonExclusiveWindow = "exclusive_window"
	WaitReasonMemoryGuard     = "memory_guard"
	WaitReasonLockHeld        = "lock_held"
	WaitReasonDiskGuard       = "disk_guard"
	WaitReasonKillSwitch      = "kill_switch"
	WaitReasonInterrupted     = "interrupted"
)

// Canonical i18n action/message keys carried on TurnWaitingDetail.action_key (i18n/messages/*.yaml).
const (
	ActionKeyAgentSlot         = "turn.wait.agentSlot.youCan"
	ActionKeySharedSlot        = "turn.wait.sharedSlot"
	ActionKeyHeavyWindow       = "turn.wait.heavyWindow"
	ActionKeyHeavyWindowManual = "turn.wait.heavyWindowManual"
	ActionKeyMemory            = "turn.wait.memory"
	ActionKeyBranchLock        = "turn.wait.branchLock"
	ActionKeyDisk              = "turn.wait.disk.action"
	ActionKeyKillSwitch        = "turn.wait.killSwitch.action"
)

// Canonical turn end reasons (lower_snake per R1, contracts/errors.md, Master Plan C4).
const (
	EndReasonCompleted         = ""
	EndReasonStoppedByUser     = "stopped_by_user"
	EndReasonBudgetCap         = "budget_cap"
	EndReasonInactivityTimeout = "inactivity_timeout"
	EndReasonMaxDuration       = "max_duration"
	EndReasonLockLost          = "lock_lost"
	EndReasonMemberDeactivated = "member_deactivated"
	EndReasonKillSwitch        = "kill_switch"
	EndReasonBackendDown       = "backend_down"
	EndReasonBackendExited     = "backend_exited"
	EndReasonBackendError      = "backend_error"
	EndReasonQuota             = "quota"
	EndReasonHubShutdown       = "hub_shutdown"
)

// PriorityClass defines strict admission ordering (Master Plan 5.3, C4).
// Lower numeric value = strictly higher priority.
type PriorityClass int

const (
	PriorityMember     PriorityClass = 0 // Interactive member thread turns (ALWAYS before reporters)
	PriorityAutomation PriorityClass = 1 // Unattended automation runs
	PriorityReporter   PriorityClass = 2 // Scheduled/on-demand reporter runs
)

func (p PriorityClass) String() string {
	switch p {
	case PriorityMember:
		return "member"
	case PriorityAutomation:
		return "automation"
	case PriorityReporter:
		return "reporter"
	default:
		return fmt.Sprintf("priority(%d)", int(p))
	}
}

// RunKind identifies non-thread Hermes runs submitted via Scheduler.StartRun (Master Plan C4).
type RunKind string

const (
	RunKindReporter   RunKind = "report"
	RunKindAutomation RunKind = "automation"
)

// RunRequest submits a reporter or automation Hermes run through the turn scheduler's
// priority queue and profile caps (Master Plan C4 `StartRun`).
type RunRequest struct {
	Kind         RunKind
	RefID        string // report ID or automation ID
	ProjectID    string
	OrgID        string
	InitiatorID  string // member ID or "system"
	Profile      string // defaults to "reporter" for RunKindReporter, "coordinator" for RunKindAutomation
	Model        string
	Effort       string
	Prompt       string // NEVER contains sender identity (§0.2 item 5)
	SystemPrompt string
	WorkDir      string
}

// RunOutcome summarizes the terminal result of a RunRequest once it completes.
type RunOutcome struct {
	RunID     string
	State     State
	EndReason string
	TokensIn  int64
	TokensOut int64
	CostMicro int64
	Text      string
	Err       error
}

// RunHandle tracks a submitted reporter or automation run.
type RunHandle struct {
	RunID         string
	Started       bool
	WaitingReason string
	NAhead        int
	Done          <-chan RunOutcome
}

// CodingPauseState captures the active coding-turns pause gate used by the exclusive window
// (WP-114) and memory guard critical (`mempressure`).
// WindowStart and WindowEnd carry configured clock placeholders (never hardcoded "01:00"/"05:00").
type CodingPauseState struct {
	Paused        bool
	Reason        string // e.g. "exclusive_window" or "memory_guard"
	WindowStart   string // configured start string (e.g. "22:00"), never hardcoded
	WindowEnd     string // configured end string (e.g. "02:00"), never hardcoded
	WindowStartAt *int64 // optional unix ms UTC
	WindowEndAt   *int64 // optional unix ms UTC
	Manual        bool
	StartedByName string
	StartedAt     *int64
}

// WindowInfo configures an exclusive window transition for WP-114 (`EnterExclusiveWindow`).
type WindowInfo struct {
	Start         string // configured HH:MM in hub local time
	End           string // configured HH:MM in hub local time
	StartAt       *int64 // optional explicit unix ms UTC
	EndAt         *int64 // optional explicit unix ms UTC
	Manual        bool
	StartedByName string
	StartedAt     *int64
}

// TurnTokenBinding is the in-memory metadata bound to the SHA-256 hash of a 32-byte per-turn
// MCP bearer token (Master Plan C6, Dev Plan §3.4 `turns`, WP-102, WP-105, WP-022).
type TurnTokenBinding struct {
	TurnID             string
	RunID              string
	ThreadID           string
	ProjectID          string
	OrgID              string
	InitiatorID        string
	CosenderIDs        []string
	ActorIDs           []string // InitiatorID followed by deduplicated CosenderIDs
	Profile            string
	Backend            string
	RepositoryID       string
	Branch             string
	WorkDir            string
	AllowedPermissions []string // narrowest effective permission intersection across ActorIDs
	IssuedAt           int64    // ms UTC
	ExpiresAt          int64    // ms UTC (0 = expires on turn end / revoke)
}

// Clone returns a deep copy of TurnTokenBinding so callers cannot mutate token store internals.
func (b TurnTokenBinding) Clone() TurnTokenBinding {
	cp := b
	cp.CosenderIDs = slices.Clone(b.CosenderIDs)
	cp.ActorIDs = slices.Clone(b.ActorIDs)
	cp.AllowedPermissions = slices.Clone(b.AllowedPermissions)
	return cp
}

// AllowsPermission reports whether perm is present in AllowedPermissions.
func (b TurnTokenBinding) AllowsPermission(perm string) bool {
	return slices.Contains(b.AllowedPermissions, perm)
}

// WaitingTurnSummary describes one waiting thread turn for HubStatus `affects_me` and P18 inspection.
type WaitingTurnSummary struct {
	ThreadID      string
	InitiatorID   string
	Priority      PriorityClass
	Backend       string
	Profile       string
	Reason        string
	NAhead        int
	EtaAt         *int64
	WindowStart   string
	WindowEnd     string
	WindowStartAt *int64
	WindowEndAt   *int64
	ActionKey     string
	EnqueuedAt    time.Time
}

// PoolUsage reports current in-use and capacity counts for every profile-capped slot pool.
type PoolUsage struct {
	AgentTurnsUsed     int
	AgentTurnsCap      int
	HermesRunsUsed     int
	HermesRunsCap      int
	ReporterRunsUsed   int
	ReporterRunsCap    int
	ExecutorTotalUsed  int
	ExecutorTotalCap   int
	ClaudeUsed         int
	ClaudeCap          int
	CodexUsed          int
	CodexCap           int
	ACPUsed            int
	ACPCap             int
	CodexACPShareSlot  bool
	MemberTurnsCap     int
	RunningByMember    map[string]int
	RunningCodingTurns int
}

// SchedulerStats is a consistent operational snapshot for P18, HubStatus, and tests.
type SchedulerStats struct {
	Profile     string
	Pools       PoolUsage
	CodingPause CodingPauseState
	Waiting     []WaitingTurnSummary
	RunningIDs  []string
}

// normalizeBackend maps backend name variants to canonical adapters.Kind* constants.
// Also recognizes "hermes:coder" / "coder" / "reporter" shorthand overrides.
func normalizeBackendAndProfile(rawBackend, defaultBackend string) (backend, profile string) {
	b := strings.ToLower(strings.TrimSpace(rawBackend))
	if b == "" {
		b = strings.ToLower(strings.TrimSpace(defaultBackend))
	}
	switch b {
	case "", adapters.KindHermes, "hermes:coordinator", "coordinator":
		return adapters.KindHermes, "coordinator"
	case "hermes:coder", "coder":
		return adapters.KindHermes, "coder"
	case "hermes:reporter", "reporter":
		return adapters.KindHermes, "reporter"
	case "hermes:coordinator-staging", "coordinator-staging":
		return adapters.KindHermes, "coordinator-staging"
	case adapters.KindClaudeCode, "claude_code", "claude":
		return adapters.KindClaudeCode, "executor"
	case adapters.KindCodex:
		return adapters.KindCodex, "executor"
	case adapters.KindACP:
		return adapters.KindACP, "executor"
	default:
		if strings.HasPrefix(b, "hermes:") {
			return adapters.KindHermes, strings.TrimPrefix(b, "hermes:")
		}
		return b, "executor"
	}
}

// isCodingExecutor reports whether backend is one of the coding executor backends (claudecode, codex, acp).
func isCodingExecutor(backend string) bool {
	switch backend {
	case adapters.KindClaudeCode, adapters.KindCodex, adapters.KindACP:
		return true
	default:
		return false
	}
}

// isCodingTurn reports whether a (backend, profile) pair is paused by coding_turns_paused
// (exclusive window / memory guard coding gate). Hermes coordinator chat/ask turns return false.
func isCodingTurn(backend, profile string) bool {
	if isCodingExecutor(backend) {
		return true
	}
	return backend == adapters.KindHermes && strings.EqualFold(strings.TrimSpace(profile), "coder")
}

// FormatAgentSlotWaitText renders the English agent_slot waiting line matching i18n/messages/en.yaml
// (`turn.wait.agentSlot`: "Waiting for an agent slot · {n} ahead").
func FormatAgentSlotWaitText(nAhead int) string {
	return fmt.Sprintf("Waiting for an agent slot · %d ahead", nAhead)
}
