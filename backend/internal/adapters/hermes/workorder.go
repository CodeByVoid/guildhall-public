package hermes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// Canonical Work Order lifecycle states (Master Plan 3.4, migration 0002_v5.sql, WP-106).
const (
	WorkOrderStateQueued     = "queued"
	WorkOrderStateHeld       = "held"
	WorkOrderStateInProgress = "in_progress"
	WorkOrderStateCompleted  = "completed"
	WorkOrderStateFailed     = "failed"
	WorkOrderStateCancelled  = "cancelled"

	// ActorChipCoder and RoleCoder tag every coder run event mapped into the parent thread (WP-106).
	ActorChipCoder = "Coder"
	RoleCoder      = "coder"

	runKindWorkOrder      = "work_order"
	runKindWorkOrderCoder = "work_order_coder"
)

// WorkOrderFileEdit records one file modified by a Work Order coder run.
type WorkOrderFileEdit struct {
	Path      string `json:"path"`
	Change    string `json:"change"` // added | modified | deleted | renamed
	Additions int32  `json:"additions,omitempty"`
	Deletions int32  `json:"deletions,omitempty"`
}

// WorkOrderTestSummary captures verification command output from a coder run.
type WorkOrderTestSummary struct {
	Command       string `json:"command,omitempty"`
	Passed        bool   `json:"passed"`
	ExitCode      *int32 `json:"exit_code,omitempty"`
	OutputSummary string `json:"output_summary,omitempty"`
}

// WorkOrderStep captures one step executed during a Work Order coder run.
type WorkOrderStep struct {
	Index    int    `json:"index"`
	CallID   string `json:"call_id,omitempty"`
	Tool     string `json:"tool"`
	Title    string `json:"title,omitempty"`
	State    string `json:"state"`
	ExitCode *int32 `json:"exit_code,omitempty"`
}

// WorkOrderStatus is the live operational view returned by `CreateWorkOrder`, `HandleKanbanDispatch`,
// and `GetWorkOrderStatus` (backing MCP `guildhall.work_order.status`, WP-106).
type WorkOrderStatus struct {
	WorkOrderID     string                `json:"work_order_id"`
	ContractID      string                `json:"contract_id,omitempty"`
	TurnID          string                `json:"turn_id,omitempty"`
	ThreadID        string                `json:"thread_id"`
	ProjectID       string                `json:"project_id,omitempty"`
	OrgID           string                `json:"org_id,omitempty"`
	InitiatorID     string                `json:"initiator_id"`
	KanbanRef       string                `json:"kanban_ref"`
	Title           string                `json:"title"`
	Goal            string                `json:"goal"`
	ExecutorProfile string                `json:"executor_profile"`
	Worktree        string                `json:"worktree,omitempty"`
	Branch          string                `json:"branch,omitempty"`
	Status          string                `json:"status"`
	CoderRunID      string                `json:"coder_run_id,omitempty"`
	ActorChip       string                `json:"actor_chip"`
	Role            string                `json:"role"`
	EditedFiles     []WorkOrderFileEdit   `json:"edited_files,omitempty"`
	TestSummary     *WorkOrderTestSummary `json:"test_summary,omitempty"`
	StepsCompleted  int                   `json:"steps_completed"`
	MaxSteps        int                   `json:"max_steps"`
	StepProgress    []WorkOrderStep       `json:"step_progress,omitempty"`
	Error           string                `json:"error,omitempty"`
	CreatedAt       int64                 `json:"created_at"`
	StartedAt       int64                 `json:"started_at,omitempty"`
	EndedAt         int64                 `json:"ended_at,omitempty"`
	YAML            string                `json:"yaml,omitempty"`
}

// WorkOrderThreadEvent is emitted for every Work Order lifecycle and coder-run stream event mapped
// onto the parent thread, explicitly carrying `ActorChip = "Coder"` and `Role = "coder"`.
type WorkOrderThreadEvent struct {
	ThreadID    string        `json:"thread_id"`
	WorkOrderID string        `json:"work_order_id"`
	CoderRunID  string        `json:"coder_run_id,omitempty"`
	ActorChip   string        `json:"actor_chip"` // "Coder"
	Role        string        `json:"role"`       // "coder"
	EventType   string        `json:"event_type"`
	Payload     proto.Message `json:"-"`
	At          int64         `json:"at"`
}

// WorkOrderEventSink observes structured Work Order thread events (e.g. for UI chip rendering tests
// or live telemetry alongside SQLite `event` persistence).
type WorkOrderEventSink interface {
	OnWorkOrderEvent(ctx context.Context, ev WorkOrderThreadEvent)
}

// WorkOrderEventSinkFunc adapts a plain function to WorkOrderEventSink.
type WorkOrderEventSinkFunc func(ctx context.Context, ev WorkOrderThreadEvent)

// OnWorkOrderEvent implements WorkOrderEventSink.
func (f WorkOrderEventSinkFunc) OnWorkOrderEvent(ctx context.Context, ev WorkOrderThreadEvent) {
	if f != nil {
		f(ctx, ev)
	}
}

// CreateWorkOrderRequest supplies input to `WorkOrderService.CreateWorkOrder`.
type CreateWorkOrderRequest struct {
	TurnID      string
	ThreadID    string
	ProjectID   string
	OrgID       string
	InitiatorID string
	Title       string
	Worktree    string
	Branch      string
	YAML        string
}

// WorkOrderServiceConfig configures `WorkOrderService` (WP-106).
type WorkOrderServiceConfig struct {
	Store        *store.Store
	Kanban       KanbanClient
	CoderAdapter adapters.Adapter            // default coder adapter (e.g. *hermes.Adapter)
	Adapters     map[string]adapters.Adapter // optional map keyed by executor_profile ("coder", "claudecode", "codex", "acp")
	Providers    ProviderResolver            // optional provider resolver for coder profile
	Usage        UsageRecorder               // optional usage recorder
	DefaultOrgID string
	DefaultModel string
	MCPURL       string
	// MCPTokenForRun mints an opaque per-run MCP token bound to the initiator inside guildd
	// without exposing sender identity to the coder agent (§0.2 item 5).
	MCPTokenForRun          func(runID, workOrderID, initiatorID string) secrets.Secret
	IsExclusiveWindowActive func(ctx context.Context) bool
	EventSink               WorkOrderEventSink
	Audit                   AuditSink
	Logger                  *slog.Logger
	Now                     func() time.Time
}

type activeCoderRun struct {
	workOrderID string
	coderRunID  string
	adapter     adapters.Adapter
	handle      adapters.TurnHandle
	cancel      context.CancelFunc
}

// WorkOrderService implements WP-106 (Work Orders through Hermes Kanban):
//   - Strict YAML contract parsing & validation
//   - Kanban item creation & SQLite `work_order` + `run` persistence with initiator attribution
//   - Kanban dispatch handling & coder execution inside the thread's worktree (ZERO sender identity!)
//   - Streaming every coder step/edit/diff/output into the parent thread tagged with the "Coder" chip
//   - Live status queries for `guildhall.work_order.status`
type WorkOrderService struct {
	cfg WorkOrderServiceConfig

	mu         sync.Mutex
	activeRuns map[string]*activeCoderRun // workOrderID -> activeCoderRun
}

// NewWorkOrderService constructs a WorkOrderService backed by SQLite store and Hermes Kanban.
func NewWorkOrderService(cfg WorkOrderServiceConfig) (*WorkOrderService, error) {
	if cfg.Store == nil {
		return nil, errors.New("hermes: WorkOrderService requires Store")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Kanban == nil {
		cfg.Kanban = NewLocalKanbanClient(cfg.Now)
	}
	if cfg.Audit == nil {
		cfg.Audit = nopAuditSink{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if strings.TrimSpace(cfg.DefaultModel) == "" {
		cfg.DefaultModel = DefaultModelName
	}
	if strings.TrimSpace(cfg.MCPURL) == "" {
		cfg.MCPURL = DefaultMCPURL
	}
	return &WorkOrderService{
		cfg:        cfg,
		activeRuns: make(map[string]*activeCoderRun),
	}, nil
}

// workOrderRunMeta is persisted as JSON inside `run.summary` (where `run.kind = 'work_order'` and
// `run.ref_id = workOrderID`) so every rich status field survives restarts without requiring new
// SQLite migrations outside store/migrations/.
type workOrderRunMeta struct {
	WorkOrderID     string                `json:"work_order_id"`
	ContractID      string                `json:"contract_id,omitempty"`
	TurnID          string                `json:"turn_id,omitempty"`
	ThreadID        string                `json:"thread_id"`
	ProjectID       string                `json:"project_id,omitempty"`
	OrgID           string                `json:"org_id,omitempty"`
	InitiatorID     string                `json:"initiator_id"`
	KanbanRef       string                `json:"kanban_ref"`
	Title           string                `json:"title"`
	Goal            string                `json:"goal"`
	ExecutorProfile string                `json:"executor_profile"`
	Worktree        string                `json:"worktree,omitempty"`
	Branch          string                `json:"branch,omitempty"`
	CoderRunID      string                `json:"coder_run_id,omitempty"`
	ActorChip       string                `json:"actor_chip"`
	Role            string                `json:"role"`
	EditedFiles     []WorkOrderFileEdit   `json:"edited_files,omitempty"`
	TestSummary     *WorkOrderTestSummary `json:"test_summary,omitempty"`
	StepsCompleted  int                   `json:"steps_completed"`
	MaxSteps        int                   `json:"max_steps"`
	StepProgress    []WorkOrderStep       `json:"step_progress,omitempty"`
	Error           string                `json:"error,omitempty"`
	CreatedAt       int64                 `json:"created_at"`
	StartedAt       int64                 `json:"started_at,omitempty"`
	EndedAt         int64                 `json:"ended_at,omitempty"`
}

func (m workOrderRunMeta) toStatus(state, rawYAML string) WorkOrderStatus {
	chip := m.ActorChip
	if chip == "" {
		chip = ActorChipCoder
	}
	role := m.Role
	if role == "" {
		role = RoleCoder
	}
	return WorkOrderStatus{
		WorkOrderID:     m.WorkOrderID,
		ContractID:      m.ContractID,
		TurnID:          m.TurnID,
		ThreadID:        m.ThreadID,
		ProjectID:       m.ProjectID,
		OrgID:           m.OrgID,
		InitiatorID:     m.InitiatorID,
		KanbanRef:       m.KanbanRef,
		Title:           m.Title,
		Goal:            m.Goal,
		ExecutorProfile: m.ExecutorProfile,
		Worktree:        m.Worktree,
		Branch:          m.Branch,
		Status:          state,
		CoderRunID:      m.CoderRunID,
		ActorChip:       chip,
		Role:            role,
		EditedFiles:     append([]WorkOrderFileEdit(nil), m.EditedFiles...),
		TestSummary:     cloneTestSummary(m.TestSummary),
		StepsCompleted:  m.StepsCompleted,
		MaxSteps:        m.MaxSteps,
		StepProgress:    append([]WorkOrderStep(nil), m.StepProgress...),
		Error:           m.Error,
		CreatedAt:       m.CreatedAt,
		StartedAt:       m.StartedAt,
		EndedAt:         m.EndedAt,
		YAML:            rawYAML,
	}
}

func cloneTestSummary(ts *WorkOrderTestSummary) *WorkOrderTestSummary {
	if ts == nil {
		return nil
	}
	cp := *ts
	if ts.ExitCode != nil {
		ec := *ts.ExitCode
		cp.ExitCode = &ec
	}
	return &cp
}

// CreateWorkOrder validates the YAML contract, creates the Hermes Kanban item (with zero sender
// identity), records the SQLite `work_order` and tracking `run` row with `initiator_id`, and emits
// a stream event on the parent thread.
func (s *WorkOrderService) CreateWorkOrder(ctx context.Context, req CreateWorkOrderRequest) (WorkOrderStatus, error) {
	spec, err := ParseWorkOrderContract(req.YAML)
	if err != nil {
		return WorkOrderStatus{}, err
	}
	threadID := strings.TrimSpace(req.ThreadID)
	if threadID == "" {
		return WorkOrderStatus{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"thread_id is required to create a work order", nil)
	}
	initiatorID := strings.TrimSpace(req.InitiatorID)
	if initiatorID == "" {
		return WorkOrderStatus{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"initiator_id is required to record work order attribution", nil)
	}

	// Load parent thread coordinates from SQLite so worktree/branch/project/org stay authoritative.
	thrInfo, err := s.loadThreadWorkContext(ctx, threadID)
	if err != nil {
		return WorkOrderStatus{}, err
	}
	projectID := firstNonEmpty(req.ProjectID, thrInfo.projectID)
	orgID := firstNonEmpty(req.OrgID, thrInfo.orgID, s.cfg.DefaultOrgID)
	worktree := firstNonEmpty(req.Worktree, thrInfo.worktreePath, spec.Worktree)
	branch := firstNonEmpty(req.Branch, thrInfo.branch, spec.Branch)

	// Guardrail: if the YAML explicitly requests a worktree while the thread already has one,
	// ensure the requested worktree stays strictly within the thread's worktree!
	if thrInfo.worktreePath != "" && spec.Worktree != "" {
		if !isPathWithinWorktree(thrInfo.worktreePath, spec.Worktree) {
			return WorkOrderStatus{}, &ContractValidationError{
				Errors: []FieldError{{
					Field:   "worktree",
					Message: "specified worktree must stay inside the thread's worktree",
				}},
			}
		}
		worktree = resolveWithinWorktree(thrInfo.worktreePath, spec.Worktree)
	}

	woID := "wo_" + ulid.Make().String()
	title := firstNonEmpty(req.Title, spec.Title)

	// 1. Create Hermes Kanban item (STRICTLY ZERO sender identity!).
	kanbanItem, err := s.cfg.Kanban.CreateItem(ctx, KanbanItemRequest{
		WorkOrderID:     woID,
		ThreadID:        threadID,
		ProjectID:       projectID,
		Title:           title,
		Goal:            spec.Goal,
		ExecutorProfile: spec.ExecutorProfile,
		Worktree:        worktree,
		Branch:          branch,
		Priority:        spec.Priority,
		YAML:            req.YAML,
	})
	if err != nil {
		return WorkOrderStatus{}, fmt.Errorf("hermes workorder: create kanban item: %w", err)
	}

	initialState := WorkOrderStateQueued
	if s.cfg.IsExclusiveWindowActive != nil && s.cfg.IsExclusiveWindowActive(ctx) {
		initialState = WorkOrderStateHeld
		_ = s.cfg.Kanban.UpdateItemState(ctx, kanbanItem.Ref, initialState, "held for exclusive heavy-job window")
	}

	nowMs := s.cfg.Now().UTC().UnixMilli()
	meta := workOrderRunMeta{
		WorkOrderID:     woID,
		ContractID:      spec.ID,
		TurnID:          strings.TrimSpace(req.TurnID),
		ThreadID:        threadID,
		ProjectID:       projectID,
		OrgID:           orgID,
		InitiatorID:     initiatorID,
		KanbanRef:       kanbanItem.Ref,
		Title:           title,
		Goal:            spec.Goal,
		ExecutorProfile: spec.ExecutorProfile,
		Worktree:        worktree,
		Branch:          branch,
		ActorChip:       ActorChipCoder,
		Role:            RoleCoder,
		MaxSteps:        spec.MaxSteps,
		CreatedAt:       nowMs,
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return WorkOrderStatus{}, fmt.Errorf("hermes workorder: marshal metadata: %w", err)
	}

	toolEv := &v1.AgentTool{
		TurnId:       firstNonEmpty(meta.TurnID, woID),
		CallId:       woID,
		Tool:         "guildhall.create_work_order",
		Title:        coderChipTitle(title),
		InputSummary: fmt.Sprintf("work_order_id=%s kanban_ref=%s state=%s", woID, kanbanItem.Ref, initialState),
		State:        "running",
	}
	rawEv, err := stream.EncodePayload("agent.tool.started", toolEv, "")
	if err != nil {
		return WorkOrderStatus{}, fmt.Errorf("hermes workorder: encode creation event: %w", err)
	}

	// 2. Atomically persist SQLite `work_order` row + `run` attribution row + parent thread stream event.
	topic := "thread:" + threadID
	trackRunID := "wrun_" + woID
	if err := s.cfg.Store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO work_order (id, turn_id, kanban_ref, yaml, state) VALUES (?, ?, ?, ?, ?)`,
			woID, nullIfEmpty(meta.TurnID), kanbanItem.Ref, req.YAML, initialState,
		); err != nil {
			return fmt.Errorf("insert work_order: %w", err)
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, summary) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			trackRunID, runKindWorkOrder, woID, initiatorID, initialState, nowMs, string(metaJSON),
		); err != nil {
			return fmt.Errorf("insert work_order tracking run: %w", err)
		}
		seq, err := w.AppendEvent(ctx, topic, "agent.tool.started", rawEv)
		if err != nil {
			return fmt.Errorf("append work_order event: %w", err)
		}
		_, err = w.ExecContext(ctx, `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`, seq, nowMs, threadID)
		return err
	}); err != nil {
		return WorkOrderStatus{}, fmt.Errorf("hermes workorder: persist %s: %w", woID, err)
	}

	s.notifyEvent(ctx, WorkOrderThreadEvent{
		ThreadID:    threadID,
		WorkOrderID: woID,
		ActorChip:   ActorChipCoder,
		Role:        RoleCoder,
		EventType:   "agent.tool.started",
		Payload:     toolEv,
		At:          nowMs,
	})

	_ = s.cfg.Audit.Record(ctx, AuditEvent{
		Actor:  initiatorID,
		Action: "work_order.created",
		Target: woID,
		Details: map[string]any{
			"work_order_id":    woID,
			"turn_id":          meta.TurnID,
			"thread_id":        threadID,
			"project_id":       projectID,
			"kanban_ref":       kanbanItem.Ref,
			"executor_profile": spec.ExecutorProfile,
			"state":            initialState,
		},
	})

	return meta.toStatus(initialState, req.YAML), nil
}

// GetWorkOrderStatus returns live Work Order state, assigned coder run ID, edited files, test
// summary, and step progress (backing MCP `guildhall.work_order.status`).
func (s *WorkOrderService) GetWorkOrderStatus(ctx context.Context, workOrderID string) (WorkOrderStatus, error) {
	id := strings.TrimSpace(workOrderID)
	if id == "" {
		return WorkOrderStatus{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"work_order_id is required", nil)
	}
	row, meta, err := s.loadWorkOrder(ctx, id, "")
	if err != nil {
		return WorkOrderStatus{}, err
	}
	return meta.toStatus(row.state, row.rawYAML), nil
}

// HandleKanbanDispatch handles a Kanban dispatch callback for a Work Order: transitions state to
// `in_progress`, runs the coder executor in the thread's worktree with ZERO sender identity,
// streams every step/edit/diff/output back into the SAME parent thread explicitly tagged with the
// `"Coder"` chip (`actor_chip = "Coder"`, `role = "coder"`), and updates SQLite + Kanban on end.
func (s *WorkOrderService) HandleKanbanDispatch(ctx context.Context, ev KanbanDispatchEvent) (WorkOrderStatus, error) {
	row, meta, err := s.loadWorkOrder(ctx, ev.WorkOrderID, ev.KanbanRef)
	if err != nil {
		return WorkOrderStatus{}, err
	}
	if row.state == WorkOrderStateCompleted || row.state == WorkOrderStateFailed || row.state == WorkOrderStateCancelled {
		return meta.toStatus(row.state, row.rawYAML), nil
	}
	if row.state == WorkOrderStateInProgress {
		return WorkOrderStatus{}, adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", fmt.Sprintf("work order %s is already in_progress", row.id), nil)
	}

	spec, err := ParseWorkOrderContract(row.rawYAML)
	if err != nil {
		return WorkOrderStatus{}, err
	}

	coderAdp, err := s.resolveCoderAdapter(spec.ExecutorProfile)
	if err != nil {
		return WorkOrderStatus{}, err
	}

	coderRunID := strings.TrimSpace(ev.CoderRunID)
	if coderRunID == "" {
		coderRunID = "run_" + ulid.Make().String()
	}

	// Resolve provider credentials & model for the coder role (ZERO sender identity).
	orgID := firstNonEmpty(meta.OrgID, s.cfg.DefaultOrgID)
	model := firstNonEmpty(ev.Model, s.cfg.DefaultModel)
	effort := strings.TrimSpace(ev.Effort)
	var creds adapters.ProviderCreds
	if s.cfg.Providers != nil {
		role := ProfileCoder
		if spec.ExecutorProfile != ProfileCoder {
			role = spec.ExecutorProfile
		}
		if resolved, rerr := s.cfg.Providers.Resolve(ctx, meta.ProjectID, meta.ThreadID, role); rerr == nil {
			if resolved.OrgID != "" {
				orgID = resolved.OrgID
			}
			if resolved.Model != "" && strings.TrimSpace(ev.Model) == "" {
				model = resolved.Model
			}
			if resolved.Effort != "" && effort == "" {
				effort = resolved.Effort
			}
			creds = resolved.Creds
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	active := &activeCoderRun{
		workOrderID: row.id,
		coderRunID:  coderRunID,
		adapter:     coderAdp,
		cancel:      cancel,
	}
	s.mu.Lock()
	if _, dup := s.activeRuns[row.id]; dup {
		s.mu.Unlock()
		return WorkOrderStatus{}, adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", fmt.Sprintf("work order %s already has a running coder run", row.id), nil)
	}
	s.activeRuns[row.id] = active
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if cur, ok := s.activeRuns[row.id]; ok && cur == active {
			delete(s.activeRuns, row.id)
		}
		s.mu.Unlock()
	}()

	startedMs := s.cfg.Now().UTC().UnixMilli()
	meta.CoderRunID = coderRunID
	meta.StartedAt = startedMs
	meta.OrgID = orgID
	meta.ActorChip = ActorChipCoder
	meta.Role = RoleCoder

	// Transition queued|held -> in_progress in SQLite, Kanban, and parent thread stream.
	if err := s.persistWorkOrderState(ctx, row.id, meta, WorkOrderStateInProgress, &v1.AgentTool{
		TurnId:        coderRunID,
		CallId:        row.id,
		Tool:          "guildhall.create_work_order",
		Title:         coderChipTitle(meta.Title),
		OutputSummary: fmt.Sprintf("chip=%s role=%s status=%s coder_run_id=%s", ActorChipCoder, RoleCoder, WorkOrderStateInProgress, coderRunID),
		State:         "running",
	}, "agent.tool.updated", true); err != nil {
		return WorkOrderStatus{}, err
	}
	_ = s.cfg.Kanban.UpdateItemState(ctx, meta.KanbanRef, WorkOrderStateInProgress, "coder_run_id="+coderRunID)

	var mcpToken secrets.Secret
	if s.cfg.MCPTokenForRun != nil {
		mcpToken = s.cfg.MCPTokenForRun(coderRunID, row.id, meta.InitiatorID)
	}

	// Ensure coder session & start coder turn with ZERO sender identity!
	sessRef, err := coderAdp.EnsureSession(runCtx, adapters.SessionSpec{
		ThreadID:        meta.ThreadID,
		ProjectID:       meta.ProjectID,
		OrgID:           orgID,
		Role:            ProfileCoder,
		Profile:         ProfileCoder,
		Model:           model,
		Effort:          effort,
		ProviderAccount: creds,
		WorkDir:         meta.Worktree,
		MCPURL:          s.cfg.MCPURL,
		MCPToken:        mcpToken,
	})
	if err != nil {
		meta.Error = err.Error()
		meta.EndedAt = s.cfg.Now().UTC().UnixMilli()
		_ = s.finishWorkOrder(context.Background(), row.id, meta, WorkOrderStateFailed)
		return meta.toStatus(WorkOrderStateFailed, row.rawYAML), err
	}

	handle, err := coderAdp.StartTurn(runCtx, sessRef, adapters.TurnInput{
		TurnID:        coderRunID,
		Text:          RenderCoderPrompt(row.id, spec),
		MCPURL:        s.cfg.MCPURL,
		MCPToken:      mcpToken,
		Model:         model,
		Effort:        effort,
		WorkOrderChip: ActorChipCoder,
	})
	if err != nil {
		meta.Error = err.Error()
		meta.EndedAt = s.cfg.Now().UTC().UnixMilli()
		_ = s.finishWorkOrder(context.Background(), row.id, meta, WorkOrderStateFailed)
		return meta.toStatus(WorkOrderStateFailed, row.rawYAML), err
	}

	s.mu.Lock()
	active.handle = handle
	s.mu.Unlock()

	// Pump every coder AdapterEvent into the SAME parent thread tagged with the "Coder" chip!
	finalState := s.pumpCoderEvents(runCtx, row.id, spec, &meta, coderAdp, handle)
	meta.EndedAt = s.cfg.Now().UTC().UnixMilli()

	if err := s.finishWorkOrder(context.Background(), row.id, meta, finalState); err != nil {
		return meta.toStatus(finalState, row.rawYAML), err
	}
	return meta.toStatus(finalState, row.rawYAML), nil
}

// DispatchCoderRunAsync starts HandleKanbanDispatch in a background goroutine and returns a single-element
// channel carrying the terminal WorkOrderStatus.
func (s *WorkOrderService) DispatchCoderRunAsync(ctx context.Context, ev KanbanDispatchEvent) (<-chan WorkOrderStatus, error) {
	if _, _, err := s.loadWorkOrder(ctx, ev.WorkOrderID, ev.KanbanRef); err != nil {
		return nil, err
	}
	done := make(chan WorkOrderStatus, 1)
	go func() {
		status, err := s.HandleKanbanDispatch(ctx, ev)
		if err != nil && status.WorkOrderID == "" {
			status = WorkOrderStatus{
				WorkOrderID: ev.WorkOrderID,
				KanbanRef:   ev.KanbanRef,
				Status:      WorkOrderStateFailed,
				ActorChip:   ActorChipCoder,
				Role:        RoleCoder,
				Error:       err.Error(),
			}
		}
		done <- status
		close(done)
	}()
	return done, nil
}

// KanbanWebhookHandler returns an http.Handler accepting Hermes Kanban dispatch callbacks
// (`POST /` with JSON KanbanDispatchEvent) and invoking HandleKanbanDispatch.
func (s *WorkOrderService) KanbanWebhookHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		if err != nil {
			http.Error(w, "failed to read body", http.StatusBadRequest)
			return
		}
		var ev KanbanDispatchEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			http.Error(w, "invalid dispatch payload", http.StatusBadRequest)
			return
		}
		status, err := s.HandleKanbanDispatch(r.Context(), ev)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	})
}

// CancelWorkOrder cancels a queued, held, or in-progress Work Order and interrupts its active coder run.
func (s *WorkOrderService) CancelWorkOrder(ctx context.Context, workOrderID, reason string) (WorkOrderStatus, error) {
	row, meta, err := s.loadWorkOrder(ctx, workOrderID, "")
	if err != nil {
		return WorkOrderStatus{}, err
	}
	if row.state == WorkOrderStateCompleted || row.state == WorkOrderStateFailed || row.state == WorkOrderStateCancelled {
		return meta.toStatus(row.state, row.rawYAML), nil
	}

	s.mu.Lock()
	active := s.activeRuns[row.id]
	s.mu.Unlock()
	if active != nil {
		if active.handle.TurnID != "" && active.adapter != nil {
			_ = active.adapter.Interrupt(ctx, active.handle)
		}
		active.cancel()
	}

	meta.Error = firstNonEmpty(reason, "cancelled")
	meta.EndedAt = s.cfg.Now().UTC().UnixMilli()
	if err := s.finishWorkOrder(ctx, row.id, meta, WorkOrderStateCancelled); err != nil {
		return WorkOrderStatus{}, err
	}
	return meta.toStatus(WorkOrderStateCancelled, row.rawYAML), nil
}

func (s *WorkOrderService) pumpCoderEvents(
	ctx context.Context,
	woID string,
	spec WorkOrderSpec,
	meta *workOrderRunMeta,
	adp adapters.Adapter,
	handle adapters.TurnHandle,
) string {
	eventsCh := adp.Events(handle)
	editedIdx := make(map[string]int)
	stepByCall := make(map[string]int)
	var (
		finalState     = WorkOrderStateCompleted
		sawTerminal    bool
		pathViolation  string
		maxStepsHit    bool
		accText        strings.Builder
		lastItemID     = "coder_msg_0"
		finalTextSaved bool
		testTermOut    strings.Builder
		lastShellCmd   string
	)

	for ev := range eventsCh {
		if ev.Kind == adapters.EventKindUnmapped || ev.Kind == "" {
			continue
		}

		if ev.Usage != nil && s.cfg.Usage != nil {
			_ = s.cfg.Usage.RecordUsage(context.Background(), providers.UsageRecord{
				RunID:             meta.CoderRunID,
				OrgID:             meta.OrgID,
				ProjectID:         meta.ProjectID,
				ThreadID:          meta.ThreadID,
				MemberID:          meta.InitiatorID,
				ProviderAccountID: ev.Usage.AccountID,
				Model:             firstNonEmpty(ev.Usage.Model, handle.Session.Model),
				TokensIn:          ev.Usage.TokensIn,
				TokensOut:         ev.Usage.TokensOut,
				CostMicro:         ev.Usage.CostMicro,
				At:                s.cfg.Now().UTC().UnixMilli(),
			})
		}

		switch ev.Kind {
		case "agent.tool.started":
			if at, ok := ev.Payload.(*v1.AgentTool); ok {
				cp := proto.Clone(at).(*v1.AgentTool)
				cp.TurnId = meta.CoderRunID
				cp.Title = coderChipTitle(firstNonEmpty(cp.GetTitle(), cp.GetTool()))
				stepIdx := len(meta.StepProgress) + 1
				meta.StepProgress = append(meta.StepProgress, WorkOrderStep{
					Index:  stepIdx,
					CallID: cp.GetCallId(),
					Tool:   cp.GetTool(),
					Title:  at.GetTitle(),
					State:  cp.GetState(),
				})
				if cp.GetCallId() != "" {
					stepByCall[cp.GetCallId()] = len(meta.StepProgress) - 1
				}
				if isShellOrTestTool(cp.GetTool()) {
					lastShellCmd = firstNonEmpty(cp.GetInputSummary(), spec.TestCommand, cp.GetTitle())
				}
				s.appendCoderThreadEvent(ctx, woID, meta, "agent.tool.started", cp)

				if spec.MaxSteps > 0 && len(meta.StepProgress) > spec.MaxSteps && !maxStepsHit {
					maxStepsHit = true
					meta.Error = fmt.Sprintf("max_steps (%d) exceeded", spec.MaxSteps)
					_ = adp.Interrupt(context.Background(), handle)
				}
			}

		case "agent.tool.updated":
			if at, ok := ev.Payload.(*v1.AgentTool); ok {
				cp := proto.Clone(at).(*v1.AgentTool)
				cp.TurnId = meta.CoderRunID
				cp.Title = coderChipTitle(firstNonEmpty(cp.GetTitle(), cp.GetTool()))
				s.appendCoderThreadEvent(ctx, woID, meta, "agent.tool.updated", cp)
			}

		case "agent.tool.ended":
			if at, ok := ev.Payload.(*v1.AgentTool); ok {
				cp := proto.Clone(at).(*v1.AgentTool)
				cp.TurnId = meta.CoderRunID
				cp.Title = coderChipTitle(firstNonEmpty(cp.GetTitle(), cp.GetTool()))
				meta.StepsCompleted++
				if idx, found := stepByCall[cp.GetCallId()]; found {
					meta.StepProgress[idx].State = cp.GetState()
					if cp.ExitCode != nil {
						ec := cp.GetExitCode()
						meta.StepProgress[idx].ExitCode = &ec
					}
				}
				if isShellOrTestTool(cp.GetTool()) || (spec.TestCommand != "" && strings.Contains(strings.ToLower(cp.GetTitle()), "test")) {
					passed := cp.GetState() == "succeeded" && (cp.ExitCode == nil || cp.GetExitCode() == 0)
					var ecPtr *int32
					if cp.ExitCode != nil {
						ec := cp.GetExitCode()
						ecPtr = &ec
					}
					meta.TestSummary = &WorkOrderTestSummary{
						Command:       firstNonEmpty(lastShellCmd, spec.TestCommand, cp.GetTool()),
						Passed:        passed,
						ExitCode:      ecPtr,
						OutputSummary: firstNonEmpty(cp.GetOutputSummary(), strings.TrimSpace(testTermOut.String())),
					}
				}
				s.appendCoderThreadEvent(ctx, woID, meta, "agent.tool.ended", cp)
				s.saveMetadataSnapshot(ctx, woID, *meta, WorkOrderStateInProgress)
			}

		case "agent.file.changed":
			if fc, ok := ev.Payload.(*v1.AgentFileChanged); ok {
				cp := proto.Clone(fc).(*v1.AgentFileChanged)
				cp.TurnId = meta.CoderRunID
				if verr := ValidateEditedPath(spec, meta.Worktree, cp.GetPath()); verr != nil && pathViolation == "" {
					pathViolation = verr.Error()
					meta.Error = pathViolation
					_ = adp.Interrupt(context.Background(), handle)
				}
				relPath := normalizeRelPath(meta.Worktree, cp.GetPath())
				if relPath == "" {
					relPath = cp.GetPath()
				}
				edit := WorkOrderFileEdit{
					Path:      relPath,
					Change:    firstNonEmpty(cp.GetChange(), "modified"),
					Additions: cp.GetAdditions(),
					Deletions: cp.GetDeletions(),
				}
				if idx, exists := editedIdx[relPath]; exists {
					meta.EditedFiles[idx].Change = edit.Change
					meta.EditedFiles[idx].Additions += edit.Additions
					meta.EditedFiles[idx].Deletions += edit.Deletions
				} else {
					editedIdx[relPath] = len(meta.EditedFiles)
					meta.EditedFiles = append(meta.EditedFiles, edit)
				}
				s.appendCoderThreadEvent(ctx, woID, meta, "agent.file.changed", cp)
				s.saveMetadataSnapshot(ctx, woID, *meta, WorkOrderStateInProgress)
			}

		case "agent.terminal.output":
			if to, ok := ev.Payload.(*v1.AgentTerminalOutput); ok {
				cp := proto.Clone(to).(*v1.AgentTerminalOutput)
				cp.TurnId = meta.CoderRunID
				if testTermOut.Len() < 4096 {
					testTermOut.Write(cp.GetData())
				}
				s.appendCoderThreadEvent(ctx, woID, meta, "agent.terminal.output", cp)
			}

		case "agent.text.delta":
			if at, ok := ev.Payload.(*v1.AgentText); ok {
				cp := proto.Clone(at).(*v1.AgentText)
				cp.TurnId = meta.CoderRunID
				accText.WriteString(cp.GetText())
				if cp.GetItemId() != "" {
					lastItemID = cp.GetItemId()
				}
				s.appendCoderThreadEvent(ctx, woID, meta, "agent.text.delta", cp)
			}

		case "agent.text.final":
			if at, ok := ev.Payload.(*v1.AgentText); ok {
				finalTextSaved = true
				s.persistCoderFinalText(ctx, woID, meta, firstNonEmpty(at.GetItemId(), lastItemID), at.GetText())
			}

		case "turn.ended":
			sawTerminal = true
			if !finalTextSaved && accText.Len() > 0 {
				s.persistCoderFinalText(ctx, woID, meta, lastItemID, accText.String())
				finalTextSaved = true
			}
			if ev.Outcome != nil {
				switch ev.Outcome.State {
				case "completed":
					finalState = WorkOrderStateCompleted
				case "stopped":
					finalState = WorkOrderStateCancelled
					if meta.Error == "" {
						meta.Error = firstNonEmpty(ev.Outcome.EndReason, "stopped")
					}
				default:
					finalState = WorkOrderStateFailed
					if meta.Error == "" {
						meta.Error = firstNonEmpty(ev.Outcome.ErrorMessage, ev.Outcome.EndReason, "coder_run_failed")
					}
				}
			}

		default:
			if ev.Payload != nil {
				s.appendCoderThreadEvent(ctx, woID, meta, ev.Kind, stampCoderTurnID(ev.Payload, meta.CoderRunID))
			}
		}
	}

	if !sawTerminal {
		if !finalTextSaved && accText.Len() > 0 {
			s.persistCoderFinalText(ctx, woID, meta, lastItemID, accText.String())
		}
		if ctx.Err() != nil {
			finalState = WorkOrderStateCancelled
			if meta.Error == "" {
				meta.Error = "cancelled"
			}
		} else {
			finalState = WorkOrderStateFailed
			if meta.Error == "" {
				meta.Error = "coder_stream_closed"
			}
		}
	}
	if pathViolation != "" || maxStepsHit {
		finalState = WorkOrderStateFailed
	}
	return finalState
}

func (s *WorkOrderService) appendCoderThreadEvent(ctx context.Context, woID string, meta *workOrderRunMeta, evType string, payload proto.Message) {
	raw, err := stream.EncodePayload(evType, payload, "")
	if err != nil {
		s.cfg.Logger.Error("hermes workorder encode event failed", "work_order_id", woID, "type", evType, "err", err)
		return
	}
	nowMs := s.cfg.Now().UTC().UnixMilli()
	topic := "thread:" + meta.ThreadID
	_ = s.cfg.Store.Tx(context.Background(), func(w *store.Writer) error {
		seq, err := w.AppendEvent(context.Background(), topic, evType, raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(context.Background(), `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			seq, nowMs, meta.ThreadID)
		return err
	})
	s.notifyEvent(ctx, WorkOrderThreadEvent{
		ThreadID:    meta.ThreadID,
		WorkOrderID: woID,
		CoderRunID:  meta.CoderRunID,
		ActorChip:   ActorChipCoder,
		Role:        RoleCoder,
		EventType:   evType,
		Payload:     payload,
		At:          nowMs,
	})
}

func (s *WorkOrderService) persistCoderFinalText(ctx context.Context, woID string, meta *workOrderRunMeta, itemID, text string) {
	msgID := "msg_" + ulid.Make().String()
	nowMs := s.cfg.Now().UTC().UnixMilli()
	topic := "thread:" + meta.ThreadID
	payload := &v1.AgentText{
		TurnId:    meta.CoderRunID,
		ItemId:    itemID,
		Text:      text,
		MessageId: msgID,
	}
	raw, err := stream.EncodePayload("agent.text.final", payload, "")
	if err != nil {
		return
	}
	_ = s.cfg.Store.Tx(context.Background(), func(w *store.Writer) error {
		nextSeq, err := nextTopicSeqTx(context.Background(), w, topic)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(), `INSERT INTO message
			(id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, 'agent:hermes:coder', ?, 'agent', '', 'answered', ?, '[]', ?, ?)`,
			msgID, meta.ThreadID, nextSeq, "coder_"+meta.CoderRunID+"_"+msgID, text, meta.CoderRunID, nowMs); err != nil {
			return err
		}
		seq, err := w.AppendEvent(context.Background(), topic, "agent.text.final", raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(context.Background(), `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			seq, nowMs, meta.ThreadID)
		return err
	})
	s.notifyEvent(ctx, WorkOrderThreadEvent{
		ThreadID:    meta.ThreadID,
		WorkOrderID: woID,
		CoderRunID:  meta.CoderRunID,
		ActorChip:   ActorChipCoder,
		Role:        RoleCoder,
		EventType:   "agent.text.final",
		Payload:     payload,
		At:          nowMs,
	})
}

func (s *WorkOrderService) saveMetadataSnapshot(ctx context.Context, woID string, meta workOrderRunMeta, state string) {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return
	}
	_ = s.cfg.Store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE run SET state = ?, summary = ? WHERE id = ?`,
			state, string(metaJSON), "wrun_"+woID)
		return err
	})
}

func (s *WorkOrderService) persistWorkOrderState(
	ctx context.Context,
	woID string,
	meta workOrderRunMeta,
	state string,
	toolPayload *v1.AgentTool,
	evType string,
	insertCoderRun bool,
) error {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	rawEv, err := stream.EncodePayload(evType, toolPayload, "")
	if err != nil {
		return err
	}
	nowMs := s.cfg.Now().UTC().UnixMilli()
	topic := "thread:" + meta.ThreadID
	if err := s.cfg.Store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `UPDATE work_order SET state = ? WHERE id = ?`, state, woID); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `UPDATE run SET state = ?, ended_at = ?, summary = ? WHERE id = ?`,
			state, nullInt64(meta.EndedAt), string(metaJSON), "wrun_"+woID); err != nil {
			return err
		}
		if insertCoderRun && meta.CoderRunID != "" {
			if _, err := w.ExecContext(ctx,
				`INSERT OR REPLACE INTO run (id, kind, ref_id, initiator_id, state, started_at, summary) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				meta.CoderRunID, runKindWorkOrderCoder, woID, meta.InitiatorID, state, meta.StartedAt, string(metaJSON),
			); err != nil {
				return err
			}
		} else if meta.CoderRunID != "" {
			if _, err := w.ExecContext(ctx,
				`UPDATE run SET state = ?, ended_at = ?, summary = ? WHERE id = ?`,
				state, nullInt64(meta.EndedAt), string(metaJSON), meta.CoderRunID,
			); err != nil {
				return err
			}
		}
		seq, err := w.AppendEvent(ctx, topic, evType, rawEv)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`, seq, nowMs, meta.ThreadID)
		return err
	}); err != nil {
		return err
	}
	s.notifyEvent(ctx, WorkOrderThreadEvent{
		ThreadID:    meta.ThreadID,
		WorkOrderID: woID,
		CoderRunID:  meta.CoderRunID,
		ActorChip:   ActorChipCoder,
		Role:        RoleCoder,
		EventType:   evType,
		Payload:     toolPayload,
		At:          nowMs,
	})
	return nil
}

func (s *WorkOrderService) finishWorkOrder(ctx context.Context, woID string, meta workOrderRunMeta, finalState string) error {
	toolState := "succeeded"
	if finalState != WorkOrderStateCompleted {
		toolState = "failed"
	}
	summary := fmt.Sprintf("chip=%s role=%s status=%s edited_files=%d steps=%d",
		ActorChipCoder, RoleCoder, finalState, len(meta.EditedFiles), meta.StepsCompleted)
	if meta.Error != "" {
		summary += " error=" + meta.Error
	}
	err := s.persistWorkOrderState(ctx, woID, meta, finalState, &v1.AgentTool{
		TurnId:        firstNonEmpty(meta.CoderRunID, meta.TurnID, woID),
		CallId:        woID,
		Tool:          "guildhall.create_work_order",
		Title:         coderChipTitle(meta.Title),
		OutputSummary: summary,
		State:         toolState,
	}, "agent.tool.ended", false)
	if err != nil {
		return err
	}
	_ = s.cfg.Kanban.UpdateItemState(ctx, meta.KanbanRef, finalState, summary)
	_ = s.cfg.Audit.Record(ctx, AuditEvent{
		Actor:  meta.InitiatorID,
		Action: "work_order." + finalState,
		Target: woID,
		Details: map[string]any{
			"work_order_id":   woID,
			"coder_run_id":    meta.CoderRunID,
			"thread_id":       meta.ThreadID,
			"kanban_ref":      meta.KanbanRef,
			"state":           finalState,
			"edited_files":    len(meta.EditedFiles),
			"steps_completed": meta.StepsCompleted,
		},
	})
	return nil
}

func (s *WorkOrderService) resolveCoderAdapter(execProfile string) (adapters.Adapter, error) {
	key := strings.ToLower(strings.TrimSpace(execProfile))
	if key == "" {
		key = ProfileCoder
	}
	if s.cfg.Adapters != nil {
		if a, ok := s.cfg.Adapters[key]; ok && a != nil {
			return a, nil
		}
		if key == ProfileCoder {
			if a, ok := s.cfg.Adapters[adapters.KindHermes]; ok && a != nil {
				return a, nil
			}
		}
	}
	if s.cfg.CoderAdapter != nil {
		return s.cfg.CoderAdapter, nil
	}
	return nil, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
		fmt.Sprintf("no coder adapter configured for executor_profile %q", key), nil)
}

type workOrderRow struct {
	id        string
	turnID    string
	kanbanRef string
	rawYAML   string
	state     string
}

func (s *WorkOrderService) loadWorkOrder(ctx context.Context, woID, kanbanRef string) (workOrderRow, workOrderRunMeta, error) {
	var row workOrderRow
	var meta workOrderRunMeta
	err := s.cfg.Store.Read(ctx, func(r *store.Reader) error {
		var turnID, kRef, rawYAML, state sql.NullString
		var qErr error
		if strings.TrimSpace(woID) != "" {
			qErr = r.QueryRowContext(ctx,
				`SELECT id, turn_id, kanban_ref, yaml, state FROM work_order WHERE id = ?`,
				strings.TrimSpace(woID),
			).Scan(&row.id, &turnID, &kRef, &rawYAML, &state)
		} else if strings.TrimSpace(kanbanRef) != "" {
			qErr = r.QueryRowContext(ctx,
				`SELECT id, turn_id, kanban_ref, yaml, state FROM work_order WHERE kanban_ref = ?`,
				strings.TrimSpace(kanbanRef),
			).Scan(&row.id, &turnID, &kRef, &rawYAML, &state)
		} else {
			return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
				"work_order_id or kanban_ref is required", nil)
		}
		if errors.Is(qErr, sql.ErrNoRows) {
			return adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
				fmt.Sprintf("work order %q not found", firstNonEmpty(woID, kanbanRef)), nil)
		}
		if qErr != nil {
			return qErr
		}
		row.turnID = turnID.String
		row.kanbanRef = kRef.String
		row.rawYAML = rawYAML.String
		row.state = state.String

		var runSummary, runInitiator sql.NullString
		var startedAt, endedAt sql.NullInt64
		rErr := r.QueryRowContext(ctx,
			`SELECT initiator_id, started_at, ended_at, summary FROM run WHERE id = ?`,
			"wrun_"+row.id,
		).Scan(&runInitiator, &startedAt, &endedAt, &runSummary)
		if rErr == nil && strings.TrimSpace(runSummary.String) != "" {
			_ = json.Unmarshal([]byte(runSummary.String), &meta)
		}
		if meta.WorkOrderID == "" {
			meta.WorkOrderID = row.id
		}
		if meta.TurnID == "" {
			meta.TurnID = row.turnID
		}
		if meta.KanbanRef == "" {
			meta.KanbanRef = row.kanbanRef
		}
		if meta.InitiatorID == "" {
			meta.InitiatorID = runInitiator.String
		}
		if meta.CreatedAt == 0 && startedAt.Valid {
			meta.CreatedAt = startedAt.Int64
		}
		if meta.EndedAt == 0 && endedAt.Valid {
			meta.EndedAt = endedAt.Int64
		}
		return nil
	})
	return row, meta, err
}

type threadWorkContext struct {
	projectID    string
	orgID        string
	worktreePath string
	branch       string
}

func (s *WorkOrderService) loadThreadWorkContext(ctx context.Context, threadID string) (threadWorkContext, error) {
	var out threadWorkContext
	err := s.cfg.Store.Read(ctx, func(r *store.Reader) error {
		var prjID, orgID, wt, br sql.NullString
		err := r.QueryRowContext(ctx, `
			SELECT t.project_id, p.org_id, t.worktree_path, t.branch
			FROM thread t
			LEFT JOIN project p ON p.id = t.project_id
			WHERE t.id = ?`, threadID,
		).Scan(&prjID, &orgID, &wt, &br)
		if errors.Is(err, sql.ErrNoRows) {
			return adapters.NewError(adapters.ErrSessionNotFound, connect.CodeNotFound, "",
				fmt.Sprintf("thread %q not found", threadID), nil)
		}
		if err != nil {
			return err
		}
		out.projectID = prjID.String
		out.orgID = orgID.String
		out.worktreePath = wt.String
		out.branch = br.String
		return nil
	})
	return out, err
}

func (s *WorkOrderService) notifyEvent(ctx context.Context, ev WorkOrderThreadEvent) {
	if s.cfg.EventSink != nil {
		s.cfg.EventSink.OnWorkOrderEvent(ctx, ev)
	}
}

// ---------- Helpers ----------

func coderChipTitle(title string) string {
	t := strings.TrimSpace(title)
	if t == "" {
		return "[" + ActorChipCoder + "]"
	}
	prefix := "[" + ActorChipCoder + "]"
	if strings.HasPrefix(t, prefix) {
		return t
	}
	return prefix + " " + t
}

func isShellOrTestTool(tool string) bool {
	norm := strings.ToLower(strings.TrimSpace(tool))
	switch norm {
	case "bash", "shell", "sh", "terminal", "exec", "execute", "run_command", "commandexecution":
		return true
	default:
		return strings.Contains(norm, "test") || strings.Contains(norm, "build")
	}
}

func isPathWithinWorktree(baseWorktree, requested string) bool {
	absBase, err := filepath.Abs(baseWorktree)
	if err != nil {
		return false
	}
	candidate := resolveWithinWorktree(absBase, requested)
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absCand)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveWithinWorktree(baseWorktree, requested string) string {
	if filepath.IsAbs(requested) {
		return filepath.Clean(requested)
	}
	return filepath.Join(baseWorktree, requested)
}

func stampCoderTurnID(payload proto.Message, coderRunID string) proto.Message {
	switch p := payload.(type) {
	case *v1.AgentPlan:
		cp := proto.Clone(p).(*v1.AgentPlan)
		cp.TurnId = coderRunID
		return cp
	case *v1.AgentText:
		cp := proto.Clone(p).(*v1.AgentText)
		cp.TurnId = coderRunID
		return cp
	case *v1.AgentUsage:
		cp := proto.Clone(p).(*v1.AgentUsage)
		cp.TurnId = coderRunID
		return cp
	case *v1.AgentQuestion:
		cp := proto.Clone(p).(*v1.AgentQuestion)
		cp.TurnId = coderRunID
		return cp
	default:
		return payload
	}
}

func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func nullInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
