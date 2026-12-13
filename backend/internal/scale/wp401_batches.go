package scale

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// L3 Batch lifecycle states (WP-401).
const (
	BatchStateDraft            = "draft"
	BatchStateApproved         = "approved"
	BatchStateRunning          = "running"
	BatchStatePaused           = "paused"
	BatchStateCompleted        = "completed"
	BatchStateCompletedPartial = "completed_partial"
	BatchStateRolledBack       = "rolled_back"
	BatchStateHaltedKillSwitch = "halted_kill_switch"
	BatchStateBlockedRedLine   = "blocked_red_line"
	BatchStateBlockedBudgetCap = "blocked_budget_cap"
)

// Individual L3 batch item states.
const (
	ItemStatePending        = "pending"
	ItemStateRunning        = "running"
	ItemStateSucceeded      = "succeeded"
	ItemStateFailed         = "failed"
	ItemStateRolledBack     = "rolled_back"
	ItemStateHalted         = "halted"
	ItemStateBlockedRedLine = "blocked_red_line"
)

// RollbackPolicy controls rollback isolation when an item fails during ExecuteBatch.
type RollbackPolicy string

const (
	// RollbackPolicyItemOnly rolls back only the failed item, keeping already-succeeded sibling
	// items intact (isolated per-item rollback).
	RollbackPolicyItemOnly RollbackPolicy = "item_only"
	// RollbackPolicyWholeBatch rolls back the failed item and all previously succeeded items in
	// reverse execution order.
	RollbackPolicyWholeBatch RollbackPolicy = "whole_batch"
)

// KillSwitchChecker checks whether the P13 kill switch currently blocks execution for the given
// project or member scope.
type KillSwitchChecker interface {
	IsKillSwitchActive(ctx context.Context, projectID, memberID string) (active bool, reason string)
}

// KillSwitchFunc adapts a function to KillSwitchChecker.
type KillSwitchFunc func(ctx context.Context, projectID, memberID string) (bool, string)

// IsKillSwitchActive invokes f.
func (f KillSwitchFunc) IsKillSwitchActive(ctx context.Context, projectID, memberID string) (bool, string) {
	if f == nil {
		return false, ""
	}
	return f(ctx, projectID, memberID)
}

// ItemOutcome reports the result of executing one L3 batch item.
type ItemOutcome struct {
	Output         string `json:"output,omitempty"`
	ProducedEffect bool   `json:"produced_effect,omitempty"` // when true and err != nil, triggers isolated rollback
	SpentMicro     int64  `json:"spent_micro,omitempty"`
	TokensUsed     int64  `json:"tokens_used,omitempty"`
}

// BatchItemExecutor runs and rolls back individual items inside an L3 autonomy batch.
type BatchItemExecutor interface {
	ExecuteItem(ctx context.Context, batch *L3Batch, item *BatchItem) (ItemOutcome, error)
	RollbackItem(ctx context.Context, batch *L3Batch, item *BatchItem) error
}

// BatchItemSpec defines one item when creating an L3 batch.
type BatchItemSpec struct {
	ID              string                 `json:"id,omitempty"`
	Title           string                 `json:"title"`
	Action          string                 `json:"action"`
	TargetRef       string                 `json:"target_ref"`
	PayloadText     string                 `json:"payload_text"`
	RedLineCategory policy.RedLineCategory `json:"red_line_category,omitempty"`
	RedLineApproved bool                   `json:"red_line_approved,omitempty"` // true ONLY after Chairman Feishu approval
	ApprovalRefID   string                 `json:"approval_ref_id,omitempty"`
	Attributes      map[string]string      `json:"attributes,omitempty"`
}

// BatchItem is the persisted state of one item inside an L3Batch.
type BatchItem struct {
	ID              string                 `json:"id"`
	BatchID         string                 `json:"batch_id"`
	Index           int                    `json:"index"`
	Title           string                 `json:"title"`
	Action          string                 `json:"action"`
	TargetRef       string                 `json:"target_ref"`
	PayloadText     string                 `json:"payload_text"`
	RedLineMatched  bool                   `json:"red_line_matched"`
	RedLineCategory policy.RedLineCategory `json:"red_line_category,omitempty"`
	RedLineApproved bool                   `json:"red_line_approved"`
	ApprovalRefID   string                 `json:"approval_ref_id,omitempty"`
	State           string                 `json:"state"`
	Output          string                 `json:"output,omitempty"`
	Error           string                 `json:"error,omitempty"`
	RolledBack      bool                   `json:"rolled_back"`
	RollbackError   string                 `json:"rollback_error,omitempty"`
	SpentMicro      int64                  `json:"spent_micro,omitempty"`
	TokensUsed      int64                  `json:"tokens_used,omitempty"`
	StartedAt       *int64                 `json:"started_at,omitempty"`
	EndedAt         *int64                 `json:"ended_at,omitempty"`
}

// L3Batch is a multi-item Phase 4 L3 autonomy batch (WP-401).
type L3Batch struct {
	ID                string         `json:"id"`
	ProjectID         string         `json:"project_id"`
	DepartmentID      string         `json:"department_id,omitempty"`
	Name              string         `json:"name"`
	CreatedBy         string         `json:"created_by"`
	ApprovedBy        string         `json:"approved_by,omitempty"`
	ApprovedAt        *int64         `json:"approved_at,omitempty"`
	State             string         `json:"state"`
	RollbackPolicy    RollbackPolicy `json:"rollback_policy"`
	StopOnItemFailure bool           `json:"stop_on_item_failure"`
	HasRedLineItems   bool           `json:"has_red_line_items"`
	PauseReason       string         `json:"pause_reason,omitempty"`
	HaltReason        string         `json:"halt_reason,omitempty"`
	CreatedAt         int64          `json:"created_at"`
	UpdatedAt         int64          `json:"updated_at"`
	Items             []BatchItem    `json:"items"`
}

// CreateBatchInput configures L3BatchEngine.CreateBatch.
type CreateBatchInput struct {
	ActorID           string
	Actor             *policy.Actor
	ProjectID         string
	DepartmentID      string
	Name              string
	RollbackPolicy    RollbackPolicy
	StopOnItemFailure bool
	Items             []BatchItemSpec
}

// ApproveBatchInput configures L3BatchEngine.ApproveBatch.
type ApproveBatchInput struct {
	BatchID string
	ActorID string
	Actor   *policy.Actor
	Note    string
}

// PauseBatchInput configures L3BatchEngine.PauseBatch.
type PauseBatchInput struct {
	BatchID string
	ActorID string
	Actor   *policy.Actor
	Reason  string
}

// BatchReport summarizes one ExecuteBatch run.
type BatchReport struct {
	BatchID         string      `json:"batch_id"`
	FinalState      string      `json:"final_state"`
	TotalItems      int         `json:"total_items"`
	Succeeded       int         `json:"succeeded"`
	Failed          int         `json:"failed"`
	RolledBack      int         `json:"rolled_back"`
	Halted          int         `json:"halted"`
	BlockedRedLine  int         `json:"blocked_red_line"`
	KillSwitchHalt  bool        `json:"kill_switch_halt"`
	KillSwitchWhy   string      `json:"kill_switch_reason,omitempty"`
	TotalSpentMicro int64       `json:"total_spent_micro"`
	TotalTokensUsed int64       `json:"total_tokens_used"`
	Items           []BatchItem `json:"items"`
}

// L3BatchOptions configures L3BatchEngine.
type L3BatchOptions struct {
	Store      *store.Store
	Policy     *policy.Engine
	Roles      *RoleSplitEngine
	Audit      *audit.Log
	Quotas     *DepartmentQuotaManager
	KillSwitch KillSwitchChecker
	Now        func() time.Time
}

// L3BatchEngine manages creation, approval, pausing, red-line gating, P13 kill-switch immediate
// halt, per-item audit logging, and isolated rollback for Phase 4 L3 autonomy batches (WP-401).
type L3BatchEngine struct {
	store  *store.Store
	policy *policy.Engine
	roles  *RoleSplitEngine
	audit  *audit.Log
	quotas *DepartmentQuotaManager
	ks     KillSwitchChecker
	now    func() time.Time

	mu     sync.Mutex
	paused map[string]string // batchID -> pause reason (live pause flag for running batches)
	schema bool
}

// NewL3BatchEngine creates an L3BatchEngine backed by SQLite st.
func NewL3BatchEngine(ctx context.Context, opts L3BatchOptions) (*L3BatchEngine, error) {
	if opts.Store == nil {
		return nil, errors.New("scale: store is required for L3 batch engine")
	}
	if opts.Policy == nil {
		return nil, errors.New("scale: policy engine is required for L3 batch engine")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	e := &L3BatchEngine{
		store:  opts.Store,
		policy: opts.Policy,
		roles:  opts.Roles,
		audit:  opts.Audit,
		quotas: opts.Quotas,
		ks:     opts.KillSwitch,
		now:    nowFn,
		paused: make(map[string]string),
	}
	if err := e.ensureSchema(ctx); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *L3BatchEngine) ensureSchema(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.schema {
		return nil
	}
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS scale_l3_batch (
				id TEXT PRIMARY KEY,
				project_id TEXT NOT NULL,
				department_id TEXT NOT NULL DEFAULT '',
				name TEXT NOT NULL,
				created_by TEXT NOT NULL,
				approved_by TEXT NOT NULL DEFAULT '',
				approved_at INTEGER,
				state TEXT NOT NULL,
				rollback_policy TEXT NOT NULL,
				stop_on_failure INTEGER NOT NULL DEFAULT 0,
				has_redline INTEGER NOT NULL DEFAULT 0,
				pause_reason TEXT NOT NULL DEFAULT '',
				halt_reason TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL
			)`); err != nil {
			return fmt.Errorf("scale: create scale_l3_batch: %w", err)
		}
		if _, err := w.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS scale_l3_batch_item (
				id TEXT PRIMARY KEY,
				batch_id TEXT NOT NULL REFERENCES scale_l3_batch(id),
				idx INTEGER NOT NULL,
				title TEXT NOT NULL,
				action TEXT NOT NULL,
				target_ref TEXT NOT NULL,
				payload_text TEXT NOT NULL DEFAULT '',
				redline_matched INTEGER NOT NULL DEFAULT 0,
				redline_category TEXT NOT NULL DEFAULT '',
				redline_approved INTEGER NOT NULL DEFAULT 0,
				approval_ref_id TEXT NOT NULL DEFAULT '',
				state TEXT NOT NULL,
				output TEXT NOT NULL DEFAULT '',
				error_text TEXT NOT NULL DEFAULT '',
				rolled_back INTEGER NOT NULL DEFAULT 0,
				rollback_error TEXT NOT NULL DEFAULT '',
				spent_micro INTEGER NOT NULL DEFAULT 0,
				tokens_used INTEGER NOT NULL DEFAULT 0,
				started_at INTEGER,
				ended_at INTEGER,
				UNIQUE (batch_id, idx)
			)`); err != nil {
			return fmt.Errorf("scale: create scale_l3_batch_item: %w", err)
		}
		return nil
	})
	if err == nil {
		e.schema = true
	}
	return err
}

// CreateBatch creates a new L3 batch in state `draft`, scanning every item through the V6 red-line
// classifier and recording an atomic `batch.created` audit row.
func (e *L3BatchEngine) CreateBatch(ctx context.Context, in CreateBatchInput) (*L3Batch, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" && in.Actor != nil {
		actorID = strings.TrimSpace(in.Actor.MemberID)
	}
	if actorID == "" || strings.TrimSpace(in.ProjectID) == "" || strings.TrimSpace(in.Name) == "" {
		return nil, wrapWire(ErrInvalidArgument, "actor_id, project_id, and name are required", nil)
	}
	if len(in.Items) == 0 {
		return nil, wrapWire(ErrInvalidArgument, "batch must contain at least one item", nil)
	}
	if err := e.authorizeBatchAction(ctx, actorID, in.Actor, ActionDeptBatchCreate, in.ProjectID, in.DepartmentID); err != nil {
		return nil, err
	}

	rbPolicy := in.RollbackPolicy
	if rbPolicy == "" {
		rbPolicy = RollbackPolicyItemOnly
	}
	if rbPolicy != RollbackPolicyItemOnly && rbPolicy != RollbackPolicyWholeBatch {
		return nil, wrapWire(ErrInvalidArgument, fmt.Sprintf("invalid rollback_policy %q", rbPolicy), nil)
	}

	nowMs := e.now().UTC().UnixMilli()
	batch := &L3Batch{
		ID:                "bat_" + ulid.Make().String(),
		ProjectID:         strings.TrimSpace(in.ProjectID),
		DepartmentID:      strings.TrimSpace(in.DepartmentID),
		Name:              strings.TrimSpace(in.Name),
		CreatedBy:         actorID,
		State:             BatchStateDraft,
		RollbackPolicy:    rbPolicy,
		StopOnItemFailure: in.StopOnItemFailure,
		CreatedAt:         nowMs,
		UpdatedAt:         nowMs,
		Items:             make([]BatchItem, 0, len(in.Items)),
	}

	for i, spec := range in.Items {
		itemID := strings.TrimSpace(spec.ID)
		if itemID == "" {
			itemID = fmt.Sprintf("bit_%03d_%s", i+1, ulid.Make().String())
		}
		scanText := strings.TrimSpace(spec.Title + " " + spec.Action + " " + spec.PayloadText)
		rl := e.policy.ClassifyRedLine(scanText, policy.WithProject(batch.ProjectID))
		rlMatched := rl.Matched || spec.RedLineCategory != ""
		rlCat := spec.RedLineCategory
		if rlCat == "" && rl.Matched {
			rlCat = rl.HighestCategory
		}
		if rlMatched {
			batch.HasRedLineItems = true
		}

		// Chairman Feishu approval requires an explicit approval_ref_id alongside RedLineApproved.
		approvedRL := spec.RedLineApproved && strings.TrimSpace(spec.ApprovalRefID) != ""

		batch.Items = append(batch.Items, BatchItem{
			ID:              itemID,
			BatchID:         batch.ID,
			Index:           i,
			Title:           strings.TrimSpace(spec.Title),
			Action:          strings.TrimSpace(spec.Action),
			TargetRef:       strings.TrimSpace(spec.TargetRef),
			PayloadText:     spec.PayloadText,
			RedLineMatched:  rlMatched,
			RedLineCategory: rlCat,
			RedLineApproved: approvedRL,
			ApprovalRefID:   strings.TrimSpace(spec.ApprovalRefID),
			State:           ItemStatePending,
		})
	}

	err := e.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO scale_l3_batch (
				id, project_id, department_id, name, created_by, state,
				rollback_policy, stop_on_failure, has_redline, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			batch.ID, batch.ProjectID, batch.DepartmentID, batch.Name, batch.CreatedBy, batch.State,
			string(batch.RollbackPolicy), boolInt(batch.StopOnItemFailure), boolInt(batch.HasRedLineItems),
			batch.CreatedAt, batch.UpdatedAt,
		); err != nil {
			return fmt.Errorf("scale: insert batch: %w", err)
		}
		for _, it := range batch.Items {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO scale_l3_batch_item (
					id, batch_id, idx, title, action, target_ref, payload_text,
					redline_matched, redline_category, redline_approved, approval_ref_id, state
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				it.ID, it.BatchID, it.Index, it.Title, it.Action, it.TargetRef, it.PayloadText,
				boolInt(it.RedLineMatched), string(it.RedLineCategory), boolInt(it.RedLineApproved),
				it.ApprovalRefID, it.State,
			); err != nil {
				return fmt.Errorf("scale: insert batch item %s: %w", it.ID, err)
			}
		}
		if e.audit != nil {
			if _, err := e.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  actorID,
				Action: "batch.created",
				Target: batch.ID,
				Details: map[string]any{
					"batch_id":          batch.ID,
					"project_id":        batch.ProjectID,
					"department_id":     batch.DepartmentID,
					"item_count":        len(batch.Items),
					"rollback_policy":   string(batch.RollbackPolicy),
					"has_redline_items": batch.HasRedLineItems,
				},
			}); err != nil {
				return fmt.Errorf("scale: audit batch.created: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return batch, nil
}

// ApproveBatch approves a draft L3 batch for autonomous execution.
// Any batch containing unapproved red-line items cannot bypass Chairman Feishu approval: ApproveBatch
// refuses with ErrRedLineBlocked (Feishu-only governance preserved, Dev Plan §0.2 item 13).
func (e *L3BatchEngine) ApproveBatch(ctx context.Context, in ApproveBatchInput) (*L3Batch, error) {
	batch, err := e.GetBatch(ctx, in.BatchID)
	if err != nil {
		return nil, err
	}
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" && in.Actor != nil {
		actorID = strings.TrimSpace(in.Actor.MemberID)
	}
	if actorID == "" {
		return nil, wrapWire(ErrInvalidArgument, "actor_id is required", nil)
	}
	if err := e.authorizeBatchAction(ctx, actorID, in.Actor, ActionDeptBatchApprove, batch.ProjectID, batch.DepartmentID); err != nil {
		return nil, err
	}
	if batch.State != BatchStateDraft {
		return nil, wrapWire(ErrBatchState, fmt.Sprintf("cannot approve batch in state %q", batch.State), nil)
	}

	// Enforce V6 red-line rule: unapproved red-line items require Chairman Feishu approval first.
	for _, it := range batch.Items {
		if it.RedLineMatched && !it.RedLineApproved {
			return nil, wrapWire(ErrRedLineBlocked,
				fmt.Sprintf("item %s (%s) requires Chairman Feishu red-line approval before L3 execution", it.ID, it.RedLineCategory),
				nil)
		}
	}

	nowMs := e.now().UTC().UnixMilli()
	batch.ApprovedBy = actorID
	batch.ApprovedAt = &nowMs
	batch.State = BatchStateApproved
	batch.UpdatedAt = nowMs

	err = e.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			UPDATE scale_l3_batch
			SET state = ?, approved_by = ?, approved_at = ?, updated_at = ?
			WHERE id = ?`,
			batch.State, batch.ApprovedBy, nowMs, nowMs, batch.ID,
		); err != nil {
			return fmt.Errorf("scale: approve batch: %w", err)
		}
		if e.audit != nil {
			if _, err := e.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  actorID,
				Action: "batch.approved",
				Target: batch.ID,
				Details: map[string]any{
					"batch_id":   batch.ID,
					"project_id": batch.ProjectID,
					"note":       strings.TrimSpace(in.Note),
				},
			}); err != nil {
				return fmt.Errorf("scale: audit batch.approved: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return batch, nil
}

// PauseBatch pauses a draft, approved, or currently running L3 batch.
func (e *L3BatchEngine) PauseBatch(ctx context.Context, in PauseBatchInput) (*L3Batch, error) {
	batch, err := e.GetBatch(ctx, in.BatchID)
	if err != nil {
		return nil, err
	}
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" && in.Actor != nil {
		actorID = strings.TrimSpace(in.Actor.MemberID)
	}
	if actorID == "" {
		return nil, wrapWire(ErrInvalidArgument, "actor_id is required", nil)
	}
	if err := e.authorizeBatchAction(ctx, actorID, in.Actor, ActionDeptBatchPause, batch.ProjectID, batch.DepartmentID); err != nil {
		return nil, err
	}

	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "paused_by_operator"
	}
	e.mu.Lock()
	e.paused[batch.ID] = reason
	e.mu.Unlock()

	nowMs := e.now().UTC().UnixMilli()
	batch.State = BatchStatePaused
	batch.PauseReason = reason
	batch.UpdatedAt = nowMs

	err = e.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`UPDATE scale_l3_batch SET state = ?, pause_reason = ?, updated_at = ? WHERE id = ?`,
			batch.State, reason, nowMs, batch.ID,
		); err != nil {
			return fmt.Errorf("scale: pause batch: %w", err)
		}
		if e.audit != nil {
			if _, err := e.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  actorID,
				Action: "batch.paused",
				Target: batch.ID,
				Details: map[string]any{
					"batch_id": batch.ID,
					"reason":   reason,
				},
			}); err != nil {
				return fmt.Errorf("scale: audit batch.paused: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return batch, nil
}

// ExecuteBatch runs an approved L3 batch item by item with:
//   - Per-item V6 red-line verification
//   - Immediate P13 kill-switch halt before every item (and mid-run cancellation)
//   - Optional nullable department quota check (zero effect when Unlimited/nil)
//   - Isolated per-item (or whole-batch) rollback on item failure
//   - Full per-item hash-chained audit trail verifiable via audit.Verify
func (e *L3BatchEngine) ExecuteBatch(ctx context.Context, batchID string, exec BatchItemExecutor) (BatchReport, error) {
	if exec == nil {
		return BatchReport{}, wrapWire(ErrInvalidArgument, "batch item executor is required", nil)
	}
	batch, err := e.GetBatch(ctx, batchID)
	if err != nil {
		return BatchReport{}, err
	}
	if batch.State != BatchStateApproved {
		return BatchReport{}, wrapWire(ErrBatchState, fmt.Sprintf("batch %s must be approved before execution (state=%s)", batch.ID, batch.State), nil)
	}

	// Clear any stale in-memory pause marker if batch was re-approved.
	e.mu.Lock()
	delete(e.paused, batch.ID)
	e.mu.Unlock()

	if err := e.setBatchState(ctx, batch, BatchStateRunning, "", ""); err != nil {
		return BatchReport{}, err
	}

	report := BatchReport{
		BatchID:    batch.ID,
		TotalItems: len(batch.Items),
	}

	var (
		succeededIndices []int
		cumSpentMicro    int64
		cumTokensUsed    int64
	)

	for i := range batch.Items {
		item := &batch.Items[i]
		if item.State != ItemStatePending {
			continue
		}

		// 1. P13 Kill switch check BEFORE every item (immediate halt!).
		if e.ks != nil {
			if active, why := e.ks.IsKillSwitchActive(ctx, batch.ProjectID, batch.CreatedBy); active {
				if why == "" {
					why = "kill_switch_active"
				}
				e.haltRemainingItems(ctx, batch, i, why)
				report.KillSwitchHalt = true
				report.KillSwitchWhy = why
				if err := e.finalizeBatch(ctx, batch, BatchStateHaltedKillSwitch, "", why, "batch.halted_kill_switch"); err != nil {
					return report, err
				}
				return populateReportCounts(batch, report), wrapWire(ErrKillSwitch, fmt.Sprintf("L3 batch %s halted by kill switch: %s", batch.ID, why), nil)
			}
		}

		// 2. Live Pause check before every item.
		if paused, reason := e.isPaused(batch.ID); paused {
			if err := e.finalizeBatch(ctx, batch, BatchStatePaused, reason, "", "batch.paused"); err != nil {
				return report, err
			}
			return populateReportCounts(batch, report), nil
		}

		// 3. Per-item V6 red-line gate (defense in depth).
		scanText := strings.TrimSpace(item.Title + " " + item.Action + " " + item.PayloadText)
		rl := e.policy.ClassifyRedLine(scanText, policy.WithProject(batch.ProjectID))
		if (item.RedLineMatched || rl.Matched) && !item.RedLineApproved {
			item.RedLineMatched = true
			if item.RedLineCategory == "" {
				item.RedLineCategory = rl.HighestCategory
			}
			item.State = ItemStateBlockedRedLine
			item.Error = "red-line requires Chairman Feishu approval"
			nowMs := e.now().UTC().UnixMilli()
			item.EndedAt = &nowMs
			if err := e.persistItemAndAudit(ctx, batch, item, "batch.item_blocked_redline", map[string]any{
				"batch_id": batch.ID,
				"item_id":  item.ID,
				"category": string(item.RedLineCategory),
			}); err != nil {
				return report, err
			}
			if batch.StopOnItemFailure {
				if err := e.finalizeBatch(ctx, batch, BatchStateBlockedRedLine, "", "red_line_blocked", "batch.completed"); err != nil {
					return report, err
				}
				return populateReportCounts(batch, report), wrapWire(ErrRedLineBlocked, item.Error, nil)
			}
			continue
		}

		// 4. Optional department quota check (0 effect when nil / Unlimited!).
		if e.quotas != nil && batch.DepartmentID != "" {
			qDec, qErr := e.quotas.EvaluateDepartmentUsage(ctx, DepartmentUsage{
				DepartmentID:      batch.DepartmentID,
				Period:            DefaultQuotaPeriod,
				SpentMicro:        cumSpentMicro,
				TokensUsed:        cumTokensUsed,
				ActiveConcurrency: 1,
			})
			if qErr != nil && !qDec.Allowed {
				e.haltRemainingItems(ctx, batch, i, policy.ReasonBudgetCap)
				if err := e.finalizeBatch(ctx, batch, BatchStateBlockedBudgetCap, "", policy.ReasonBudgetCap, "batch.completed"); err != nil {
					return report, err
				}
				return populateReportCounts(batch, report), qErr
			}
		}

		// 5. Mark item running and audit start.
		startMs := e.now().UTC().UnixMilli()
		item.State = ItemStateRunning
		item.StartedAt = &startMs
		if err := e.persistItemAndAudit(ctx, batch, item, "batch.item_started", map[string]any{
			"batch_id":   batch.ID,
			"item_id":    item.ID,
			"index":      item.Index,
			"target_ref": item.TargetRef,
		}); err != nil {
			return report, err
		}

		// 6. Execute item.
		outcome, execErr := exec.ExecuteItem(ctx, batch, item)
		endMs := e.now().UTC().UnixMilli()
		item.EndedAt = &endMs
		item.Output = outcome.Output
		item.SpentMicro = outcome.SpentMicro
		item.TokensUsed = outcome.TokensUsed
		cumSpentMicro += outcome.SpentMicro
		cumTokensUsed += outcome.TokensUsed
		report.TotalSpentMicro = cumSpentMicro
		report.TotalTokensUsed = cumTokensUsed

		if execErr == nil {
			item.State = ItemStateSucceeded
			succeededIndices = append(succeededIndices, i)
			if err := e.persistItemAndAudit(ctx, batch, item, "batch.item_completed", map[string]any{
				"batch_id":    batch.ID,
				"item_id":     item.ID,
				"spent_micro": item.SpentMicro,
				"tokens_used": item.TokensUsed,
			}); err != nil {
				return report, err
			}
			continue
		}

		// Item failed: audit failure and perform isolated or whole-batch rollback.
		item.State = ItemStateFailed
		item.Error = execErr.Error()
		if err := e.persistItemAndAudit(ctx, batch, item, "batch.item_failed", map[string]any{
			"batch_id": batch.ID,
			"item_id":  item.ID,
			"error":    item.Error,
		}); err != nil {
			return report, err
		}

		if outcome.ProducedEffect || batch.RollbackPolicy == RollbackPolicyWholeBatch {
			if rbErr := exec.RollbackItem(ctx, batch, item); rbErr != nil {
				item.RollbackError = rbErr.Error()
			} else {
				item.RolledBack = true
				item.State = ItemStateRolledBack
			}
			if err := e.persistItemAndAudit(ctx, batch, item, "batch.item_rolled_back", map[string]any{
				"batch_id":       batch.ID,
				"item_id":        item.ID,
				"rolled_back":    item.RolledBack,
				"rollback_error": item.RollbackError,
				"policy":         string(batch.RollbackPolicy),
			}); err != nil {
				return report, err
			}
		}

		if batch.RollbackPolicy == RollbackPolicyWholeBatch {
			for k := len(succeededIndices) - 1; k >= 0; k-- {
				si := succeededIndices[k]
				prev := &batch.Items[si]
				if rbErr := exec.RollbackItem(ctx, batch, prev); rbErr != nil {
					prev.RollbackError = rbErr.Error()
				} else {
					prev.RolledBack = true
					prev.State = ItemStateRolledBack
				}
				if err := e.persistItemAndAudit(ctx, batch, prev, "batch.item_rolled_back", map[string]any{
					"batch_id":       batch.ID,
					"item_id":        prev.ID,
					"rolled_back":    prev.RolledBack,
					"rollback_error": prev.RollbackError,
					"policy":         string(batch.RollbackPolicy),
				}); err != nil {
					return report, err
				}
			}
			e.haltRemainingItems(ctx, batch, i+1, "whole_batch_rollback")
			if err := e.finalizeBatch(ctx, batch, BatchStateRolledBack, "", "item_failed_whole_batch_rollback", "batch.completed"); err != nil {
				return report, err
			}
			return populateReportCounts(batch, report), nil
		}

		if batch.StopOnItemFailure {
			e.haltRemainingItems(ctx, batch, i+1, "stopped_on_item_failure")
			break
		}
	}

	finalState := BatchStateCompleted
	for _, it := range batch.Items {
		if it.State != ItemStateSucceeded {
			finalState = BatchStateCompletedPartial
			break
		}
	}
	if err := e.finalizeBatch(ctx, batch, finalState, "", "", "batch.completed"); err != nil {
		return report, err
	}
	return populateReportCounts(batch, report), nil
}

// GetBatch loads one L3Batch and all of its ordered items from SQLite.
func (e *L3BatchEngine) GetBatch(ctx context.Context, batchID string) (*L3Batch, error) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return nil, wrapWire(ErrInvalidArgument, "batch_id is required", nil)
	}
	var batch L3Batch
	err := e.store.Read(ctx, func(r *store.Reader) error {
		var (
			approvedAt sql.NullInt64
			rbPolicy   string
			stopFail   int
			hasRL      int
		)
		err := r.QueryRowContext(ctx, `
			SELECT id, project_id, department_id, name, created_by, approved_by, approved_at,
			       state, rollback_policy, stop_on_failure, has_redline, pause_reason, halt_reason,
			       created_at, updated_at
			FROM scale_l3_batch
			WHERE id = ?`, batchID,
		).Scan(
			&batch.ID, &batch.ProjectID, &batch.DepartmentID, &batch.Name, &batch.CreatedBy,
			&batch.ApprovedBy, &approvedAt, &batch.State, &rbPolicy, &stopFail, &hasRL,
			&batch.PauseReason, &batch.HaltReason, &batch.CreatedAt, &batch.UpdatedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return wrapWire(ErrNotFound, fmt.Sprintf("batch %q not found", batchID), nil)
		}
		if err != nil {
			return fmt.Errorf("scale: read batch %s: %w", batchID, err)
		}
		batch.RollbackPolicy = RollbackPolicy(rbPolicy)
		batch.StopOnItemFailure = stopFail != 0
		batch.HasRedLineItems = hasRL != 0
		if approvedAt.Valid {
			v := approvedAt.Int64
			batch.ApprovedAt = &v
		}

		rows, err := r.QueryContext(ctx, `
			SELECT id, batch_id, idx, title, action, target_ref, payload_text,
			       redline_matched, redline_category, redline_approved, approval_ref_id,
			       state, output, error_text, rolled_back, rollback_error,
			       spent_micro, tokens_used, started_at, ended_at
			FROM scale_l3_batch_item
			WHERE batch_id = ?
			ORDER BY idx ASC`, batchID)
		if err != nil {
			return fmt.Errorf("scale: read batch items for %s: %w", batchID, err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				it            BatchItem
				rlMatch, rlOk int
				rlCat         string
				rb            int
				stAt, enAt    sql.NullInt64
			)
			if err := rows.Scan(
				&it.ID, &it.BatchID, &it.Index, &it.Title, &it.Action, &it.TargetRef, &it.PayloadText,
				&rlMatch, &rlCat, &rlOk, &it.ApprovalRefID,
				&it.State, &it.Output, &it.Error, &rb, &it.RollbackError,
				&it.SpentMicro, &it.TokensUsed, &stAt, &enAt,
			); err != nil {
				return err
			}
			it.RedLineMatched = rlMatch != 0
			it.RedLineCategory = policy.RedLineCategory(rlCat)
			it.RedLineApproved = rlOk != 0
			it.RolledBack = rb != 0
			if stAt.Valid {
				v := stAt.Int64
				it.StartedAt = &v
			}
			if enAt.Valid {
				v := enAt.Int64
				it.EndedAt = &v
			}
			batch.Items = append(batch.Items, it)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &batch, nil
}

func (e *L3BatchEngine) isPaused(batchID string) (bool, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	why, ok := e.paused[batchID]
	return ok, why
}

func (e *L3BatchEngine) haltRemainingItems(ctx context.Context, batch *L3Batch, fromIdx int, reason string) {
	nowMs := e.now().UTC().UnixMilli()
	for j := fromIdx; j < len(batch.Items); j++ {
		if batch.Items[j].State != ItemStatePending {
			continue
		}
		batch.Items[j].State = ItemStateHalted
		batch.Items[j].Error = reason
		batch.Items[j].EndedAt = &nowMs
		_ = e.persistItemOnly(ctx, &batch.Items[j])
	}
}

func (e *L3BatchEngine) persistItemOnly(ctx context.Context, item *BatchItem) error {
	return e.store.Tx(ctx, func(w *store.Writer) error {
		return updateBatchItemTx(ctx, w, item)
	})
}

func (e *L3BatchEngine) persistItemAndAudit(
	ctx context.Context,
	batch *L3Batch,
	item *BatchItem,
	action string,
	details map[string]any,
) error {
	return e.store.Tx(ctx, func(w *store.Writer) error {
		if err := updateBatchItemTx(ctx, w, item); err != nil {
			return err
		}
		if e.audit != nil {
			if _, err := e.audit.AppendTx(ctx, w, audit.Entry{
				Actor:      "system",
				OnBehalfOf: batch.CreatedBy,
				Action:     action,
				Target:     item.ID,
				Details:    details,
			}); err != nil {
				return fmt.Errorf("scale: audit %s: %w", action, err)
			}
		}
		return nil
	})
}

func (e *L3BatchEngine) setBatchState(ctx context.Context, batch *L3Batch, state, pauseReason, haltReason string) error {
	nowMs := e.now().UTC().UnixMilli()
	batch.State = state
	batch.PauseReason = pauseReason
	batch.HaltReason = haltReason
	batch.UpdatedAt = nowMs
	return e.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`UPDATE scale_l3_batch SET state = ?, pause_reason = ?, halt_reason = ?, updated_at = ? WHERE id = ?`,
			state, pauseReason, haltReason, nowMs, batch.ID,
		)
		return err
	})
}

func (e *L3BatchEngine) finalizeBatch(
	ctx context.Context,
	batch *L3Batch,
	state, pauseReason, haltReason, auditAction string,
) error {
	nowMs := e.now().UTC().UnixMilli()
	batch.State = state
	batch.PauseReason = pauseReason
	batch.HaltReason = haltReason
	batch.UpdatedAt = nowMs

	return e.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`UPDATE scale_l3_batch SET state = ?, pause_reason = ?, halt_reason = ?, updated_at = ? WHERE id = ?`,
			state, pauseReason, haltReason, nowMs, batch.ID,
		); err != nil {
			return fmt.Errorf("scale: update batch final state: %w", err)
		}
		if e.audit != nil && auditAction != "" {
			if _, err := e.audit.AppendTx(ctx, w, audit.Entry{
				Actor:      "system",
				OnBehalfOf: batch.CreatedBy,
				Action:     auditAction,
				Target:     batch.ID,
				Details: map[string]any{
					"batch_id":     batch.ID,
					"final_state":  state,
					"pause_reason": pauseReason,
					"halt_reason":  haltReason,
				},
			}); err != nil {
				return fmt.Errorf("scale: audit %s: %w", auditAction, err)
			}
		}
		return nil
	})
}

func updateBatchItemTx(ctx context.Context, w *store.Writer, item *BatchItem) error {
	var stAt, enAt any
	if item.StartedAt != nil {
		stAt = *item.StartedAt
	}
	if item.EndedAt != nil {
		enAt = *item.EndedAt
	}
	_, err := w.ExecContext(ctx, `
		UPDATE scale_l3_batch_item
		SET redline_matched = ?, redline_category = ?, state = ?, output = ?, error_text = ?,
		    rolled_back = ?, rollback_error = ?, spent_micro = ?, tokens_used = ?,
		    started_at = ?, ended_at = ?
		WHERE id = ?`,
		boolInt(item.RedLineMatched), string(item.RedLineCategory), item.State, item.Output, item.Error,
		boolInt(item.RolledBack), item.RollbackError, item.SpentMicro, item.TokensUsed,
		stAt, enAt, item.ID,
	)
	if err != nil {
		return fmt.Errorf("scale: update batch item %s: %w", item.ID, err)
	}
	return nil
}

func (e *L3BatchEngine) authorizeBatchAction(
	ctx context.Context,
	actorID string,
	actor *policy.Actor,
	action, projectID, deptID string,
) error {
	req := policy.Request{
		Action: action,
		Target: policy.Target{
			Kind:         "automation",
			ProjectID:    projectID,
			DepartmentID: deptID,
		},
	}
	if actor != nil {
		req.Actors = []policy.Actor{*actor}
	} else {
		req.ActorIDs = []string{actorID}
	}

	var dec policy.Decision
	if e.roles != nil {
		dec = e.roles.Evaluate(ctx, req)
	} else {
		baseReq := req
		baseReq.Action = mapOperationalToBaseAction(action)
		dec = e.policy.Evaluate(ctx, baseReq)
	}
	if dec.Allowed {
		return nil
	}
	if isHardInvariantOrGate(dec) {
		return dec.Err()
	}

	// Hub admins / super_admins (`hub.operate`) may also create, approve (non-red-line), and
	// pause L3 batches operationally while still bound by all V6 hard invariants and red lines.
	adminReq := req
	adminReq.Action = "hub.operate"
	adminDec := e.policy.Evaluate(ctx, adminReq)
	if adminDec.Allowed {
		return nil
	}
	return dec.Err()
}

func populateReportCounts(batch *L3Batch, rep BatchReport) BatchReport {
	rep.FinalState = batch.State
	rep.TotalItems = len(batch.Items)
	rep.Items = append([]BatchItem(nil), batch.Items...)
	rep.Succeeded = 0
	rep.Failed = 0
	rep.RolledBack = 0
	rep.Halted = 0
	rep.BlockedRedLine = 0
	for _, it := range batch.Items {
		switch it.State {
		case ItemStateSucceeded:
			rep.Succeeded++
		case ItemStateFailed:
			rep.Failed++
		case ItemStateRolledBack:
			rep.RolledBack++
		case ItemStateHalted:
			rep.Halted++
		case ItemStateBlockedRedLine:
			rep.BlockedRedLine++
		}
	}
	return rep
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// MarshalBatchReportJSON marshals BatchReport into deterministic JSON for reporting/artifacts.
func MarshalBatchReportJSON(rep BatchReport) ([]byte, error) {
	return json.MarshalIndent(rep, "", "  ")
}
