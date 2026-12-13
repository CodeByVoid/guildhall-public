package outbox

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// State is the lifecycle state of a side_effect row in SQLite (Master Plan 7.6, C19).
type State string

const (
	StatePlanned   State = "Planned"
	StateExecuting State = "Executing"
	StateConfirmed State = "Confirmed"
	StateFailed    State = "Failed"
	StateUncertain State = "Uncertain"
	StateDiscarded State = "Discarded"
)

// Valid reports whether s is a defined side effect state.
func (s State) Valid() bool {
	switch s {
	case StatePlanned, StateExecuting, StateConfirmed, StateFailed, StateUncertain, StateDiscarded:
		return true
	default:
		return false
	}
}

// Terminal reports whether s is a terminal state from which no automatic or manual transition is allowed.
func (s State) Terminal() bool {
	return s == StateConfirmed || s == StateDiscarded
}

// Resolvable reports whether a human may resolve an intent in state s via ResolveSideEffect
// (Master Plan 7.6, 11.3, C19: Uncertain, Failed such as duplicate store upload, or Planned of an interrupted turn).
func (s State) Resolvable() bool {
	return s == StateUncertain || s == StateFailed || s == StatePlanned
}

// StateToProto converts State to the wire protobuf enum guildhall.v1.SideEffectState.
func StateToProto(s State) v1.SideEffectState {
	switch s {
	case StatePlanned:
		return v1.SideEffectState_SIDE_EFFECT_STATE_PLANNED
	case StateExecuting:
		return v1.SideEffectState_SIDE_EFFECT_STATE_EXECUTING
	case StateConfirmed:
		return v1.SideEffectState_SIDE_EFFECT_STATE_CONFIRMED
	case StateFailed:
		return v1.SideEffectState_SIDE_EFFECT_STATE_FAILED
	case StateUncertain:
		return v1.SideEffectState_SIDE_EFFECT_STATE_UNCERTAIN
	case StateDiscarded:
		return v1.SideEffectState_SIDE_EFFECT_STATE_DISCARDED
	default:
		return v1.SideEffectState_SIDE_EFFECT_STATE_UNSPECIFIED
	}
}

// StateFromProto converts guildhall.v1.SideEffectState to State.
func StateFromProto(s v1.SideEffectState) (State, error) {
	switch s {
	case v1.SideEffectState_SIDE_EFFECT_STATE_PLANNED:
		return StatePlanned, nil
	case v1.SideEffectState_SIDE_EFFECT_STATE_EXECUTING:
		return StateExecuting, nil
	case v1.SideEffectState_SIDE_EFFECT_STATE_CONFIRMED:
		return StateConfirmed, nil
	case v1.SideEffectState_SIDE_EFFECT_STATE_FAILED:
		return StateFailed, nil
	case v1.SideEffectState_SIDE_EFFECT_STATE_UNCERTAIN:
		return StateUncertain, nil
	case v1.SideEffectState_SIDE_EFFECT_STATE_DISCARDED:
		return StateDiscarded, nil
	default:
		return "", fmt.Errorf("%w: unknown side effect state %v", ErrInvalidRequest, s)
	}
}

// Action is a human resolution action passed to ResolveSideEffect (Master Plan 7.6, 11.3, C19).
type Action string

const (
	ActionCheckAndMarkDone Action = "checked_done"
	ActionRunAgain         Action = "run_again"
	ActionDiscard          Action = "discard"
)

// Valid reports whether a is a defined human resolution action.
func (a Action) Valid() bool {
	switch a {
	case ActionCheckAndMarkDone, ActionRunAgain, ActionDiscard:
		return true
	default:
		return false
	}
}

// ActionFromProto converts guildhall.v1.SideEffectAction to Action.
func ActionFromProto(a v1.SideEffectAction) (Action, error) {
	switch a {
	case v1.SideEffectAction_SIDE_EFFECT_ACTION_CHECKED_DONE:
		return ActionCheckAndMarkDone, nil
	case v1.SideEffectAction_SIDE_EFFECT_ACTION_RUN_AGAIN:
		return ActionRunAgain, nil
	case v1.SideEffectAction_SIDE_EFFECT_ACTION_DISCARD:
		return ActionDiscard, nil
	default:
		return "", fmt.Errorf("%w: unknown side effect action %v", ErrInvalidRequest, a)
	}
}

// ActionToProto converts Action to guildhall.v1.SideEffectAction.
func ActionToProto(a Action) v1.SideEffectAction {
	switch a {
	case ActionCheckAndMarkDone:
		return v1.SideEffectAction_SIDE_EFFECT_ACTION_CHECKED_DONE
	case ActionRunAgain:
		return v1.SideEffectAction_SIDE_EFFECT_ACTION_RUN_AGAIN
	case ActionDiscard:
		return v1.SideEffectAction_SIDE_EFFECT_ACTION_DISCARD
	default:
		return v1.SideEffectAction_SIDE_EFFECT_ACTION_UNSPECIFIED
	}
}

// SideEffect represents one row of SQLite table `side_effect`.
type SideEffect struct {
	ID          string
	OriginKind  string
	OriginID    string
	ThreadID    string
	InitiatorID string
	Kind        Kind
	Target      string
	IdemKey     string
	PayloadBlob string // raw stored column value (64-hex blob digest, inline payload, or v1 envelope)
	State       State
	Attempts    int
	Result      string
	CreatedAt   int64 // ms UTC
	UpdatedAt   int64 // ms UTC
	ResolvedBy  string
	Resolution  string

	// Derived metadata extracted from payload_blob (never persisted as extra schema columns).
	Notice       bool   // C19 [V6]: notice=1 feishu intents neither wait for nor block other intents
	LockResource string // optional branch/repo/devinfo lock resource verified before remote execution
	FencingToken int64  // optional fencing token verified against LockResource before remote execution
	RetryOf      string // previous side_effect ID when created by ResolveSideEffect(ActionRunAgain)
}

// ToProto converts SideEffect to its wire protobuf representation (guildhall.v1.SideEffect).
func (se SideEffect) ToProto() *v1.SideEffect {
	return &v1.SideEffect{
		Id:          se.ID,
		OriginKind:  se.OriginKind,
		OriginId:    se.OriginID,
		ThreadId:    se.ThreadID,
		InitiatorId: se.InitiatorID,
		Kind:        string(se.Kind),
		Target:      se.Target,
		State:       StateToProto(se.State),
		Attempts:    int32(se.Attempts), //nolint:gosec // attempt count fits int32
		Result:      se.Result,
		CreatedAt:   se.CreatedAt,
		UpdatedAt:   se.UpdatedAt,
		ResolvedBy:  se.ResolvedBy,
		Resolution:  se.Resolution,
	}
}

// PlanRequest describes a new external side effect to plan atomically inside a caller's store.Writer tx.
type PlanRequest struct {
	// Optional explicit ID (must start with "sfx_"). When empty, Plan generates "sfx_<ULID>".
	ID string

	OriginKind  string // e.g. "turn", "build_job", "automation", "report", "alert", "system"
	OriginID    string // e.g. turn_id, job_id, run_id
	ThreadID    string // optional; when set, side_effect.* events are appended to topic "thread:<id>"
	InitiatorID string // member_id or "system"

	Kind   Kind   // must be registered in the Engine's Registry
	Target string // serialization key (e.g. "chat:<id>", "repo:<id>", "asc:<app>:<build>")

	// Optional explicit idempotency key. When empty, Plan derives a deterministic key from
	// (Kind, Target, OriginKind, OriginID, payload).
	IdemKey string

	// Payload supplies inline payload bytes (typically JSON; never raw secrets).
	// Mutually exclusive with PayloadBlob unless PayloadBlob references a blob already stored
	// via blob.Store.Put / Engine.PreparePayload.
	Payload []byte

	// PayloadBlob is a 64-hex SHA-256 digest of a blob already stored in blob.Store.
	// When Engine has a BlobStore configured, Plan calls AddRef inside the caller's transaction.
	PayloadBlob string

	// Notice marks C19 [V6] notice intents (feishu.message.post / feishu.card.update) so an
	// Uncertain notice neither waits for nor blocks other intents to the same target.
	Notice bool

	// Optional lock fencing verification (Master Plan 7.5, Dev Plan §3.4 locks). When both
	// LockResource != "" and FencingToken > 0, Execute checks the lock before calling the remote.
	LockResource string
	FencingToken int64

	// ManualDispatch prevents Plan's AfterCommit hook from auto-enqueueing the intent into the
	// worker pool (used when an external coordinator like signerd drives BeginExecute/Confirm/Fail).
	ManualDispatch bool
}

// ExecRequest is passed to a kind's Executor during Execute / worker pool dispatch.
type ExecRequest struct {
	SideEffect SideEffect
	// Payload is the unwrapped payload bytes (loaded from inline storage or blob.Store).
	Payload []byte
	// IdempotencyKey is the deterministic idempotency key for remotes that support one
	// (matches SideEffect.IdemKey when KindSpec.SupportsRemoteIdemKey is true; empty otherwise).
	IdempotencyKey string
	// Attempt is the 1-based execution attempt number (1 on first try, 2+ on in-process no-effect retry).
	Attempt int
}

// ExecResult is returned by an Executor on successful remote execution.
type ExecResult struct {
	// Summary is stored in side_effect.result (e.g. "pushed sha 9f3c1a2", "pr #42", "msg_id om_...").
	Summary string
}

// CheckResult is returned by a kind's read-only Checker (Master Plan C19 CheckSideEffect).
// Running a check NEVER modifies side_effect.state.
type CheckResult struct {
	SideEffectID string
	Found        bool   // true when the remote confirms the effect already occurred
	Summary      string // human-readable summary, e.g. "Build 214 found in App Store Connect"
	CheckedAt    int64  // ms UTC
}

// Resolution is returned by ResolveSideEffect.
type Resolution struct {
	// SideEffect is the updated original row (Confirmed on CheckAndMarkDone, Discarded on Discard or RunAgain).
	SideEffect SideEffect
	// Retry is non-nil only for ActionRunAgain: the newly Planned row linked to the old row with a fresh idem_key.
	Retry *SideEffect
	// Check is non-nil when ActionCheckAndMarkDone invoked the kind's optional read-only Checker.
	Check *CheckResult
}

// ListFilter filters rows returned by Engine.List.
type ListFilter struct {
	OriginKind string
	OriginID   string
	ThreadID   string
	Target     string
	Kinds      []Kind
	States     []State
	Limit      int
}

// TargetState summarizes whether a target queue is currently blocked by an Uncertain intent.
type TargetState struct {
	Target              string
	Blocked             bool
	BlockingUncertainID string
	ExecutingID         string
	PendingCount        int
}

// Stream event type constants (Dev Plan §2.4, contracts/proto/guildhall/v1/stream.proto).
const (
	EventPlanned   = "side_effect.planned"
	EventConfirmed = "side_effect.confirmed"
	EventFailed    = "side_effect.failed"
	EventUncertain = "side_effect.uncertain"
)

// encodeSideEffectEvent serializes a side_effect.* stream event in the canonical slim v1.Event
// protobuf format consumed directly by internal/stream.DecodeCommittedEvent.
func encodeSideEffectEvent(eventType string, se SideEffect) ([]byte, error) {
	payload := &v1.SideEffectPayload{SideEffect: se.ToProto()}
	ev := &v1.Event{}
	switch eventType {
	case EventPlanned:
		ev.Payload = &v1.Event_SideEffectPlanned{SideEffectPlanned: payload}
	case EventConfirmed:
		ev.Payload = &v1.Event_SideEffectConfirmed{SideEffectConfirmed: payload}
	case EventFailed:
		ev.Payload = &v1.Event_SideEffectFailed{SideEffectFailed: payload}
	case EventUncertain:
		ev.Payload = &v1.Event_SideEffectUncertain{SideEffectUncertain: payload}
	default:
		return nil, fmt.Errorf("outbox: unknown stream event type %q", eventType)
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return nil, fmt.Errorf("outbox: marshal %s event: %w", eventType, err)
	}
	return raw, nil
}

func formatResolution(action Action, detail string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return string(action)
	}
	return string(action) + ":" + detail
}
