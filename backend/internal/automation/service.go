package automation

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	// SchedulerEntryName is the registered periodic entry in internal/scheduler that dispatches
	// due scheduled automations.
	SchedulerEntryName = "automation_schedules"
)

type activeRunHandle struct {
	runID        string
	automationID string
	projectID    string
	ownerID      string
	cancel       context.CancelFunc
}

type automationKillSwitchEntry struct {
	Reason    string
	UpdatedBy string
	UpdatedAt int64
}

// Service implements the WP-302 automation engine, lifecycle state machine, triggers, step
// runner, P13 kill switch pause/resume, V6 Unlimited budgets, V6 handover ownership integration,
// and P8 meeting-notes proposal workflow.
type Service struct {
	store  *store.Store
	cfg    Config
	deps   Deps
	audit  AuditSink
	alerts AlertRaiser
	logger *slog.Logger
	now    func() time.Time
	loc    *time.Location

	// activeRuns tracks in-flight automation runs for immediate P13 kill-switch and Pause cancellation.
	runsMu      sync.Mutex
	activeRuns  map[string]*activeRunHandle
	runningTest map[string]bool // automationID -> test run currently executing

	// autoKS tracks automation-scoped P13 kill switches (`automation:<id>`) alongside hub/project/member
	// kill switches managed by internal/ledger.
	ksMu   sync.RWMutex
	autoKS map[string]automationKillSwitchEntry
}

// New constructs an automation Service backed by SQLite store st.
func New(st *store.Store, cfg Config, deps Deps) (*Service, error) {
	if st == nil {
		return nil, errors.New("automation: store is required")
	}
	c := cfg.withDefaults()
	auditSink := deps.Audit
	if auditSink == nil {
		auditSink = nopAuditSink{}
	}
	alertRaiser := deps.Alerts
	if alertRaiser == nil {
		alertRaiser = nopAlertRaiser{}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	loc := c.Location
	if loc == nil && deps.Scheduler != nil {
		loc = deps.Scheduler.Location()
	}
	if loc == nil {
		loc = time.UTC
	}
	return &Service{
		store:       st,
		cfg:         c,
		deps:        deps,
		audit:       auditSink,
		alerts:      alertRaiser,
		logger:      logger,
		now:         nowFn,
		loc:         loc,
		activeRuns:  make(map[string]*activeRunHandle),
		runningTest: make(map[string]bool),
		autoKS:      make(map[string]automationKillSwitchEntry),
	}, nil
}

// RegisterWithScheduler registers a periodic tick entry on deps.Scheduler so published schedule
// triggers fire automatically through Guild Hall's central scheduler (Master Plan 3.4, C20).
func (s *Service) RegisterWithScheduler() error {
	if s.deps.Scheduler == nil {
		return nil
	}
	err := s.deps.Scheduler.RegisterEntry(scheduler.Entry{
		Name:       SchedulerEntryName,
		Kind:       scheduler.KindMonitor,
		Rule:       scheduler.RuleFixed,
		ActiveWhen: scheduler.ActiveAlways,
		Spec: scheduler.ScheduleSpec{
			Cadence:  scheduler.CadenceInterval,
			Interval: s.cfg.ScheduleTickInterval,
		},
		Owner: "automation",
	})
	if err != nil {
		return fmt.Errorf("automation: register scheduler entry: %w", err)
	}
	return s.deps.Scheduler.RegisterHandler(SchedulerEntryName, func(ctx context.Context, _ scheduler.RunContext) error {
		_, terr := s.TickSchedules(ctx)
		return terr
	})
}

// ---------- Inputs ----------

// ListAutomationsInput lists automations with optional project and state filters.
type ListAutomationsInput struct {
	ActorID   string
	ProjectID string
	States    []string
	PageToken string
	PageSize  int
}

// ListAutomationsResult is the paginated output of ListAutomations.
type ListAutomationsResult struct {
	Automations   []*Automation
	NextPageToken string
}

// SaveDraftInput creates or updates an automation draft with optimistic concurrency.
type SaveDraftInput struct {
	ActorID         string
	IdempotencyKey  string
	ID              string // empty => create new automation
	ProjectID       string
	Name            string
	Autonomy        string // L0 | L1 | L2 | L3
	DefinitionJSON  string
	ExpectedVersion int64
	BudgetCapMicro  *int64 // nil => Unlimited (R50, Q6)
	HasBudgetCap    bool   // true when caller explicitly supplied BudgetCapMicro (even nil to clear)
}

// TestRunInput runs a draft automation once in test mode (Draft -> Testing).
type TestRunInput struct {
	ActorID        string
	IdempotencyKey string
	ID             string
	Variables      map[string]string
}

// PublishInput publishes a tested draft (Testing -> Active, or AwaitingApproval for L1/L2 without dept_lead).
type PublishInput struct {
	ActorID         string
	IdempotencyKey  string
	ID              string
	ExpectedVersion int64
}

// ApprovePublishInput approves an automation waiting in StateAwaitingApproval (dept_lead for L1/L2).
type ApprovePublishInput struct {
	ActorID        string
	IdempotencyKey string
	ID             string
	Note           string
}

// PauseInput pauses an active automation (Active -> Paused).
type PauseInput struct {
	ActorID        string
	IdempotencyKey string
	ID             string
	Reason         string
}

// ResumeInput resumes a paused automation (Paused -> Active).
type ResumeInput struct {
	ActorID        string
	IdempotencyKey string
	ID             string
}

// ListRunsInput lists runs of an automation.
type ListRunsInput struct {
	ActorID      string
	AutomationID string
	PageToken    string
	PageSize     int
}

// ListRunsResult is the paginated output of ListRuns.
type ListRunsResult struct {
	Runs          []AutomationRun
	NextPageToken string
}

// ReassignOwnerInput reassigns ownership of an automation (V6 handover integration).
type ReassignOwnerInput struct {
	ActorID      string
	AutomationID string
	NewOwnerID   string
	AutoResume   bool
	Note         string
}

// ---------- Read Operations ----------

// ListAutomations returns automations visible to ActorID with optional project & state filters.
func (s *Service) ListAutomations(ctx context.Context, in ListAutomationsInput) (ListAutomationsResult, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return ListAutomationsResult{}, err
	}
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID != "" {
		if err := s.requireProjectRead(ctx, actor, projectID); err != nil {
			return ListAutomationsResult{}, err
		}
	}

	pageSize := in.PageSize
	if pageSize <= 0 {
		pageSize = s.cfg.DefaultPageSize
	}
	if pageSize > s.cfg.MaxPageSize {
		pageSize = s.cfg.MaxPageSize
	}
	offset := decodeOffsetToken(in.PageToken)

	stateFilter := make(map[string]bool, len(in.States))
	for _, st := range in.States {
		norm := strings.ToLower(strings.TrimSpace(st))
		if norm != "" {
			stateFilter[norm] = true
		}
	}

	var all []*Automation
	err = s.store.Read(ctx, func(r *store.Reader) error {
		q := `
			SELECT a.id, COALESCE(a.project_id, ''), COALESCE(a.owner_id, ''),
			       COALESCE(m.name, ''), COALESCE(a.version, 1),
			       COALESCE(a.autonomy, 'L0'), COALESCE(a.definition, ''), COALESCE(a.state, 'draft')
			FROM automation a
			LEFT JOIN member m ON m.id = a.owner_id
			WHERE LOWER(COALESCE(a.state, '')) <> 'deleted'`
		var args []any
		if projectID != "" {
			q += ` AND a.project_id = ?`
			args = append(args, projectID)
		}
		q += ` ORDER BY a.id ASC`

		rows, qerr := r.QueryContext(ctx, q, args...)
		if qerr != nil {
			return fmt.Errorf("automation: list query: %w", qerr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			aut, serr := scanAutomationRow(rows)
			if serr != nil {
				return serr
			}
			if len(stateFilter) > 0 && !stateFilter[strings.ToLower(aut.State)] {
				continue
			}
			all = append(all, aut)
		}
		return rows.Err()
	})
	if err != nil {
		return ListAutomationsResult{}, err
	}

	var visible []*Automation
	if projectID != "" {
		visible = all
	} else {
		for _, aut := range all {
			if aut.ProjectID == "" || s.requireProjectRead(ctx, actor, aut.ProjectID) == nil {
				visible = append(visible, aut)
			}
		}
	}

	if offset >= len(visible) {
		return ListAutomationsResult{Automations: nil}, nil
	}
	end := offset + pageSize
	nextToken := ""
	if end < len(visible) {
		nextToken = encodeOffsetToken(end)
	} else {
		end = len(visible)
	}
	return ListAutomationsResult{
		Automations:   visible[offset:end],
		NextPageToken: nextToken,
	}, nil
}

// GetAutomation returns one automation and its unpublished draft (if any).
func (s *Service) GetAutomation(ctx context.Context, actorID, automationID string) (*Automation, *Automation, error) {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return nil, nil, err
	}
	automationID = strings.TrimSpace(automationID)
	if automationID == "" {
		return nil, nil, newError(ErrInvalidArgument, "id is required", nil)
	}
	aut, err := s.loadAutomation(ctx, automationID)
	if err != nil {
		return nil, nil, err
	}
	if err := s.requireProjectRead(ctx, actor, aut.ProjectID); err != nil {
		return nil, nil, err
	}
	return aut, aut.Draft, nil
}

// ListTemplates returns the built-in curated automation templates.
func (s *Service) ListTemplates(ctx context.Context, actorID string) ([]AutomationTemplate, error) {
	if _, err := s.requireActiveActor(ctx, actorID); err != nil {
		return nil, err
	}
	return BuiltinTemplates(), nil
}

// ListRuns lists historical and active runs of automationID.
func (s *Service) ListRuns(ctx context.Context, in ListRunsInput) (ListRunsResult, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return ListRunsResult{}, err
	}
	autID := strings.TrimSpace(in.AutomationID)
	if autID == "" {
		return ListRunsResult{}, newError(ErrInvalidArgument, "automation_id is required", nil)
	}
	aut, err := s.loadAutomation(ctx, autID)
	if err != nil {
		return ListRunsResult{}, err
	}
	if err := s.requireProjectRead(ctx, actor, aut.ProjectID); err != nil {
		return ListRunsResult{}, err
	}

	pageSize := in.PageSize
	if pageSize <= 0 {
		pageSize = s.cfg.DefaultPageSize
	}
	if pageSize > s.cfg.MaxPageSize {
		pageSize = s.cfg.MaxPageSize
	}
	offset := decodeOffsetToken(in.PageToken)

	var runs []AutomationRun
	err = s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(ref_id, ''), COALESCE(initiator_id, ''),
			       COALESCE(state, ''), COALESCE(started_at, 0), ended_at, COALESCE(summary, '')
			FROM run
			WHERE kind = 'automation' AND ref_id = ?
			ORDER BY started_at DESC, id DESC
			LIMIT ? OFFSET ?`, autID, pageSize+1, offset)
		if qerr != nil {
			return fmt.Errorf("automation: list runs: %w", qerr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				id, refID, initID, state, rawSummary string
				startedAt                            int64
				endedAt                              sql.NullInt64
			)
			if serr := rows.Scan(&id, &refID, &initID, &state, &startedAt, &endedAt, &rawSummary); serr != nil {
				return fmt.Errorf("automation: scan run: %w", serr)
			}
			env := decodeRunSummary(rawSummary)
			ar := AutomationRun{
				ID:             id,
				AutomationID:   refID,
				ProjectID:      env.ProjectID,
				Version:        env.Version,
				InitiatorID:    initID,
				TriggerKind:    env.TriggerKind,
				State:          state,
				StartedAt:      startedAt,
				Test:           env.Test,
				Summary:        env.Summary,
				RunID:          id,
				Steps:          env.Steps,
				BudgetWarnings: env.BudgetWarnings,
				TotalTokensIn:  env.TotalTokensIn,
				TotalTokensOut: env.TotalTokensOut,
				TotalCostMicro: env.TotalCostMicro,
			}
			if ar.ProjectID == "" {
				ar.ProjectID = aut.ProjectID
			}
			if endedAt.Valid {
				v := endedAt.Int64
				ar.EndedAt = &v
			}
			runs = append(runs, ar)
		}
		return rows.Err()
	})
	if err != nil {
		return ListRunsResult{}, err
	}

	nextToken := ""
	if len(runs) > pageSize {
		runs = runs[:pageSize]
		nextToken = encodeOffsetToken(offset + pageSize)
	}
	return ListRunsResult{Runs: runs, NextPageToken: nextToken}, nil
}

// ---------- Lifecycle Mutations ----------

// SaveDraft creates a new draft automation or updates an existing automation's draft with
// optimistic concurrency (`expected_version`) and policy enforcement.
func (s *Service) SaveDraft(ctx context.Context, in SaveDraftInput) (*Automation, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return nil, err
	}
	if cached, ok, err := checkIdempotencyTyped(s, ctx, in.IdempotencyKey, actor.MemberID, func() *v1.SaveDraftResponse { return &v1.SaveDraftResponse{} }); err != nil {
		return nil, err
	} else if ok && cached.GetDraft() != nil {
		aut, lerr := s.loadAutomation(ctx, cached.GetDraft().GetId())
		if lerr == nil {
			if aut.Draft != nil {
				return aut.Draft, nil
			}
			return aut, nil
		}
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, newError(ErrInvalidArgument, "name is required", nil)
	}
	autonomy := policy.AutonomyLevel(strings.ToUpper(strings.TrimSpace(in.Autonomy)))
	if autonomy == "" {
		autonomy = policy.AutonomyL0
	}
	if !policy.ValidAutonomyLevel(autonomy) {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("invalid autonomy level %q", in.Autonomy), nil)
	}
	// R50 / Q6: never persist 0 or negative budget cap; nil means Unlimited.
	if in.BudgetCapMicro != nil && *in.BudgetCapMicro <= 0 {
		return nil, newError(ErrInvalidArgument, "budget_cap_micro must be positive; omit for Unlimited", nil)
	}

	def, err := ParseDefinition(in.DefinitionJSON)
	if err != nil {
		return nil, err
	}

	nowMs := s.now().UTC().UnixMilli()
	autID := strings.TrimSpace(in.ID)

	if autID == "" {
		projectID := strings.TrimSpace(in.ProjectID)
		if projectID == "" {
			return nil, newError(ErrInvalidArgument, "project_id is required for new automation", nil)
		}
		if err := s.authorizeManage(ctx, actor, projectID, autonomy); err != nil {
			return nil, err
		}
		if in.BudgetCapMicro != nil {
			if err := s.requireBudgetEdit(ctx, actor, projectID); err != nil {
				return nil, err
			}
		}

		autID = s.newPrefixedULID("aut_")
		env := definitionEnvelope{
			Name:           name,
			DefinitionJSON: strings.TrimSpace(in.DefinitionJSON),
			BudgetCapMicro: cloneInt64Ptr(in.BudgetCapMicro),
			CreatedAt:      nowMs,
			UpdatedAt:      nowMs,
		}
		encoded, err := encodeDefinitionEnvelope(env)
		if err != nil {
			return nil, err
		}

		err = s.store.Tx(ctx, func(w *store.Writer) error {
			if _, execErr := w.ExecContext(ctx, `
				INSERT INTO automation (id, project_id, owner_id, version, autonomy, definition, state)
				VALUES (?, ?, ?, 1, ?, ?, ?)`,
				autID, projectID, actor.MemberID, string(autonomy), encoded, StateDraft,
			); execErr != nil {
				return fmt.Errorf("automation: insert draft: %w", execErr)
			}
			if err := s.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actor.MemberID,
				Action: "automation.draft_saved",
				Target: autID,
				Details: map[string]any{
					"project_id": projectID,
					"name":       name,
					"autonomy":   string(autonomy),
					"version":    1,
					"state":      StateDraft,
				},
			}); err != nil {
				return err
			}
			if in.BudgetCapMicro != nil {
				if err := s.recordAuditTx(ctx, w, AuditEvent{
					Actor:  actor.MemberID,
					Action: "setting.changed",
					Target: "budget:automation:" + autID,
					Details: map[string]any{
						"key":        "budget:automation:" + autID,
						"scope_kind": "automation",
						"scope_id":   autID,
						"old":        nil,
						"new":        *in.BudgetCapMicro,
					},
				}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}

		created, err := s.loadAutomation(ctx, autID)
		if err != nil {
			return nil, err
		}
		created.Definition = def
		s.saveIdempotencyProto(ctx, in.IdempotencyKey, actor.MemberID, &v1.SaveDraftResponse{Draft: created.ToProto()})
		return created, nil
	}

	// Update existing automation draft with optimistic concurrency.
	cur, rawDef, err := s.loadAutomationWithRaw(ctx, autID)
	if err != nil {
		return nil, err
	}
	if cur.State == StateDeleted {
		return nil, newError(ErrNotFound, fmt.Sprintf("automation %q not found", autID), nil)
	}
	if in.ProjectID != "" && in.ProjectID != cur.ProjectID {
		return nil, newError(ErrInvalidArgument, "project_id cannot be changed on an existing automation", nil)
	}
	if err := s.authorizeManage(ctx, actor, cur.ProjectID, autonomy); err != nil {
		return nil, err
	}
	if in.ExpectedVersion != 0 && in.ExpectedVersion != cur.Version {
		return nil, versionConflictError(cur, in.ExpectedVersion, cur.Version)
	}

	env := decodeDefinitionEnvelope(rawDef)
	oldBudget := cloneInt64Ptr(env.BudgetCapMicro)
	newBudget := oldBudget
	budgetChanged := false
	if in.HasBudgetCap || in.BudgetCapMicro != nil {
		newBudget = cloneInt64Ptr(in.BudgetCapMicro)
		budgetChanged = !int64PtrEqual(oldBudget, newBudget)
		if budgetChanged {
			if err := s.requireBudgetEdit(ctx, actor, cur.ProjectID); err != nil {
				return nil, err
			}
		}
	}

	nextVersion := cur.Version + 1
	newState := cur.State
	newAutonomy := cur.Autonomy

	switch cur.State {
	case StateDraft, StateTesting, StateAwaitingApproval:
		env.Name = name
		env.DefinitionJSON = strings.TrimSpace(in.DefinitionJSON)
		env.BudgetCapMicro = newBudget
		env.TestedVersion = 0
		env.ApprovalRefID = ""
		env.UpdatedAt = nowMs
		newState = StateDraft
		newAutonomy = autonomy
	case StateActive, StatePaused:
		// Keep live published definition untouched; store unpublished draft in envelope.
		env.Draft = &DraftData{
			Name:           name,
			Autonomy:       string(autonomy),
			DefinitionJSON: strings.TrimSpace(in.DefinitionJSON),
			BudgetCapMicro: newBudget,
			Version:        nextVersion,
			TestedVersion:  0,
			UpdatedAt:      nowMs,
		}
		env.UpdatedAt = nowMs
	default:
		return nil, newError(ErrInvalidTransition, fmt.Sprintf("cannot save draft for automation in state %q", cur.State), nil)
	}

	encoded, err := encodeDefinitionEnvelope(env)
	if err != nil {
		return nil, err
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		res, execErr := w.ExecContext(ctx, `
			UPDATE automation
			SET version = ?, autonomy = ?, definition = ?, state = ?
			WHERE id = ? AND version = ?`,
			nextVersion, string(newAutonomy), encoded, newState, autID, cur.Version,
		)
		if execErr != nil {
			return fmt.Errorf("automation: update draft: %w", execErr)
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			return versionConflictError(cur, cur.Version, cur.Version)
		}
		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "automation.draft_saved",
			Target: autID,
			Details: map[string]any{
				"project_id": cur.ProjectID,
				"name":       name,
				"autonomy":   string(autonomy),
				"version":    nextVersion,
				"state":      newState,
			},
		}); err != nil {
			return err
		}
		if budgetChanged {
			var oldVal, newVal any
			if oldBudget != nil {
				oldVal = *oldBudget
			}
			if newBudget != nil {
				newVal = *newBudget
			}
			if err := s.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actor.MemberID,
				Action: "setting.changed",
				Target: "budget:automation:" + autID,
				Details: map[string]any{
					"key":        "budget:automation:" + autID,
					"scope_kind": "automation",
					"scope_id":   autID,
					"old":        oldVal,
					"new":        newVal,
				},
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	updated, err := s.loadAutomation(ctx, autID)
	if err != nil {
		return nil, err
	}
	respAut := updated
	if updated.Draft != nil {
		respAut = updated.Draft
	}
	s.saveIdempotencyProto(ctx, in.IdempotencyKey, actor.MemberID, &v1.SaveDraftResponse{Draft: respAut.ToProto()})
	return respAut, nil
}

// TestRun executes the automation's current draft (or active definition) once in test mode and
// advances Draft -> Testing when the test run succeeds.
func (s *Service) TestRun(ctx context.Context, in TestRunInput) (AutomationRun, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return AutomationRun{}, err
	}
	autID := strings.TrimSpace(in.ID)
	if autID == "" {
		return AutomationRun{}, newError(ErrInvalidArgument, "id is required", nil)
	}
	if cached, ok, err := checkIdempotencyTyped(s, ctx, in.IdempotencyKey, actor.MemberID, func() *v1.TestRunResponse { return &v1.TestRunResponse{} }); err != nil {
		return AutomationRun{}, err
	} else if ok && cached.GetRun() != nil {
		return AutomationRun{
			ID:           cached.GetRun().GetId(),
			AutomationID: cached.GetRun().GetAutomationId(),
			Version:      cached.GetRun().GetVersion(),
			State:        cached.GetRun().GetState(),
			StartedAt:    cached.GetRun().GetStartedAt(),
			Test:         cached.GetRun().GetTest(),
			Summary:      cached.GetRun().GetSummary(),
			RunID:        cached.GetRun().GetRunId(),
		}, nil
	}

	aut, rawDef, err := s.loadAutomationWithRaw(ctx, autID)
	if err != nil {
		return AutomationRun{}, err
	}
	if aut.State == StateDisabled || aut.State == StateDeleted {
		return AutomationRun{}, newError(ErrInvalidTransition, fmt.Sprintf("cannot test automation in state %q", aut.State), nil)
	}
	if err := s.authorizeManage(ctx, actor, aut.ProjectID, aut.Autonomy); err != nil {
		return AutomationRun{}, err
	}
	if paused, scope, reason := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
		return AutomationRun{}, newError(ErrKillSwitch, fmt.Sprintf("kill switch active for %s (%s)", scope, reason), nil)
	}

	// Enforce single concurrent TestRun per automation (contracts/errors.md `test_running`).
	s.runsMu.Lock()
	if s.runningTest[autID] {
		s.runsMu.Unlock()
		return AutomationRun{}, newError(ErrTestRunning, "a test run is already in progress for this automation", nil)
	}
	s.runningTest[autID] = true
	s.runsMu.Unlock()
	defer func() {
		s.runsMu.Lock()
		delete(s.runningTest, autID)
		s.runsMu.Unlock()
	}()

	env := decodeDefinitionEnvelope(rawDef)
	targetAut := aut
	testingUnpublishedDraft := false
	if env.Draft != nil {
		testingUnpublishedDraft = true
		draftDef, perr := ParseDefinition(env.Draft.DefinitionJSON)
		if perr != nil {
			return AutomationRun{}, perr
		}
		targetAut = &Automation{
			ID:             aut.ID,
			ProjectID:      aut.ProjectID,
			OwnerID:        aut.OwnerID,
			OwnerName:      aut.OwnerName,
			Name:           env.Draft.Name,
			Version:        env.Draft.Version,
			Autonomy:       policy.AutonomyLevel(env.Draft.Autonomy),
			DefinitionJSON: env.Draft.DefinitionJSON,
			Definition:     draftDef,
			State:          StateTesting,
			BudgetCapMicro: cloneInt64Ptr(env.Draft.BudgetCapMicro),
		}
	}

	// Transition Draft -> Testing in SQLite while test run executes.
	if !testingUnpublishedDraft && aut.State == StateDraft {
		if err := s.store.Tx(ctx, func(w *store.Writer) error {
			_, uerr := w.ExecContext(ctx, `UPDATE automation SET state = ? WHERE id = ?`, StateTesting, aut.ID)
			return uerr
		}); err != nil {
			return AutomationRun{}, fmt.Errorf("automation: enter testing state: %w", err)
		}
		targetAut.State = StateTesting
	}

	runRes, runErr := s.executeRun(ctx, targetAut, runOptions{
		InitiatorID: actor.MemberID,
		TriggerKind: "test",
		Test:        true,
		Variables:   in.Variables,
	})
	if runErr != nil {
		return runRes, runErr
	}

	// Mark tested_version on success so Testing -> Published is unlocked.
	if runRes.State == RunStateCompleted || runRes.State == RunStateAwaitingApproval {
		nowMs := s.now().UTC().UnixMilli()
		if err := s.store.Tx(ctx, func(w *store.Writer) error {
			var latestRaw string
			if qerr := w.QueryRowContext(ctx, `SELECT COALESCE(definition, '') FROM automation WHERE id = ?`, aut.ID).Scan(&latestRaw); qerr != nil {
				return qerr
			}
			latestEnv := decodeDefinitionEnvelope(latestRaw)
			if testingUnpublishedDraft && latestEnv.Draft != nil {
				latestEnv.Draft.TestedVersion = latestEnv.Draft.Version
			} else {
				latestEnv.TestedVersion = aut.Version
			}
			latestEnv.UpdatedAt = nowMs
			enc, merr := encodeDefinitionEnvelope(latestEnv)
			if merr != nil {
				return merr
			}
			if _, uerr := w.ExecContext(ctx, `UPDATE automation SET definition = ? WHERE id = ?`, enc, aut.ID); uerr != nil {
				return uerr
			}
			return s.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actor.MemberID,
				Action: "automation.test_passed",
				Target: aut.ID,
				Details: map[string]any{
					"project_id": aut.ProjectID,
					"run_id":     runRes.ID,
					"version":    targetAut.Version,
				},
			})
		}); err != nil {
			return runRes, fmt.Errorf("automation: persist tested_version: %w", err)
		}
	}

	s.saveIdempotencyProto(ctx, in.IdempotencyKey, actor.MemberID, &v1.TestRunResponse{Run: runRes.ToProto()})
	return runRes, nil
}

// Publish transitions a tested draft to Published (StateActive), or to StateAwaitingApproval when
// publishing L1/L2 without `automation.approve_l0_l2` (dept_lead per Q5, Master Plan C7).
// When called on an automation in StateAwaitingApproval by a dept_lead, it approves and activates it.
func (s *Service) Publish(ctx context.Context, in PublishInput) (*Automation, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return nil, err
	}
	autID := strings.TrimSpace(in.ID)
	if autID == "" {
		return nil, newError(ErrInvalidArgument, "id is required", nil)
	}
	if cached, ok, err := checkIdempotencyTyped(s, ctx, in.IdempotencyKey, actor.MemberID, func() *v1.PublishResponse { return &v1.PublishResponse{} }); err != nil {
		return nil, err
	} else if ok && cached.GetAutomation() != nil {
		if aut, lerr := s.loadAutomation(ctx, autID); lerr == nil {
			return aut, nil
		}
	}

	aut, rawDef, err := s.loadAutomationWithRaw(ctx, autID)
	if err != nil {
		return nil, err
	}
	if in.ExpectedVersion != 0 && in.ExpectedVersion != aut.Version {
		return nil, versionConflictError(aut, in.ExpectedVersion, aut.Version)
	}
	if paused, scope, reason := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
		return nil, newError(ErrKillSwitch, fmt.Sprintf("kill switch active for %s (%s)", scope, reason), nil)
	}

	env := decodeDefinitionEnvelope(rawDef)
	now := s.now().UTC()
	nowMs := now.UnixMilli()

	// Case 1: Approving an automation already awaiting L1/L2 approval.
	if aut.State == StateAwaitingApproval {
		return s.approveAndActivate(ctx, actor, aut, env, in.IdempotencyKey, "published via approval")
	}

	// Case 2: Publishing an unpublished draft on an already Active/Paused automation.
	promotingDraft := false
	targetAutonomy := aut.Autonomy
	targetDefJSON := aut.DefinitionJSON
	targetName := aut.Name
	targetBudget := cloneInt64Ptr(aut.BudgetCapMicro)

	switch aut.State {
	case StateDraft:
		return nil, newError(ErrTestRequired, "automation draft must pass TestRun before publishing", nil)
	case StateTesting:
		if env.TestedVersion != aut.Version {
			return nil, newError(ErrTestRequired, "current draft version has not passed TestRun", nil)
		}
	case StateActive, StatePaused:
		if env.Draft == nil {
			return nil, newError(ErrInvalidTransition, fmt.Sprintf("automation %q is already %s with no unpublished draft", aut.ID, aut.State), nil)
		}
		if env.Draft.TestedVersion != env.Draft.Version {
			return nil, newError(ErrTestRequired, "unpublished draft must pass TestRun before publishing", nil)
		}
		promotingDraft = true
		targetAutonomy = policy.AutonomyLevel(env.Draft.Autonomy)
		targetDefJSON = env.Draft.DefinitionJSON
		targetName = env.Draft.Name
		targetBudget = cloneInt64Ptr(env.Draft.BudgetCapMicro)
	default:
		return nil, newError(ErrInvalidTransition, fmt.Sprintf("cannot publish automation in state %q", aut.State), nil)
	}

	if err := s.authorizeManage(ctx, actor, aut.ProjectID, targetAutonomy); err != nil {
		return nil, err
	}
	def, err := ParseDefinition(targetDefJSON)
	if err != nil {
		return nil, err
	}

	// Red-line check on every step's prompt / command / payload before publishing!
	if rlErr := s.checkDefinitionRedLines(def); rlErr != nil {
		return nil, rlErr
	}

	// Autonomy approval gate (Master Plan C7, Q5, default_policy.yaml):
	//   L0: builder+ publishes directly.
	//   L1 / L2: requires `automation.approve_l0_l2` (dept_lead). Without it, enters AwaitingApproval.
	//   L3: red-line (Chairman Feishu approval only).
	if targetAutonomy == policy.AutonomyL3 {
		return nil, newError(ErrRedLine, "L3 autonomy requires Chairman Feishu approval (org_and_policy_change)", nil)
	}

	needsApproval := false
	if targetAutonomy == policy.AutonomyL1 || targetAutonomy == policy.AutonomyL2 {
		hasApproverPerm := s.canApproveL0L2(ctx, actor, aut.ProjectID)
		if !hasApproverPerm {
			needsApproval = true
		}
	}

	nextVersion := aut.Version + 1
	var nextState string
	var approvalRefID string

	if promotingDraft {
		env.Name = targetName
		env.DefinitionJSON = targetDefJSON
		env.BudgetCapMicro = targetBudget
		env.Draft = nil
	}
	env.TestedVersion = nextVersion
	env.PausedByKillSwitch = false
	env.PausedReason = ""
	env.UpdatedAt = nowMs

	if needsApproval {
		nextState = StateAwaitingApproval
		approvalRefID = s.newPrefixedULID("apr_")
		env.ApprovalRefID = approvalRefID
		env.NextRunAt = nil
	} else {
		nextState = StateActive
		env.ApprovalRefID = ""
		nextRunAt, nerr := NextRunAfter(def, now, s.loc)
		if nerr != nil {
			return nil, fmt.Errorf("automation: compute next_run_at: %w", nerr)
		}
		env.NextRunAt = nextRunAt
	}

	encoded, err := encodeDefinitionEnvelope(env)
	if err != nil {
		return nil, err
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		res, execErr := w.ExecContext(ctx, `
			UPDATE automation
			SET version = ?, autonomy = ?, definition = ?, state = ?
			WHERE id = ? AND version = ?`,
			nextVersion, string(targetAutonomy), encoded, nextState, aut.ID, aut.Version,
		)
		if execErr != nil {
			return fmt.Errorf("automation: publish update: %w", execErr)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return versionConflictError(aut, aut.Version, aut.Version)
		}
		if needsApproval {
			deadline := now.Add(72 * time.Hour).UnixMilli()
			if _, aerr := w.ExecContext(ctx, `
				INSERT INTO approval_ref (id, feishu_instance, category, origin_id, state, deadline)
				VALUES (?, '', ?, ?, 'pending', ?)`,
				approvalRefID, "automation_publish_"+strings.ToLower(string(targetAutonomy)), aut.ID, deadline,
			); aerr != nil {
				return fmt.Errorf("automation: insert publish approval_ref: %w", aerr)
			}
			return s.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actor.MemberID,
				Action: "automation.approval_requested",
				Target: aut.ID,
				Details: map[string]any{
					"project_id":      aut.ProjectID,
					"autonomy":        string(targetAutonomy),
					"version":         nextVersion,
					"approval_ref_id": approvalRefID,
				},
			})
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "automation.published",
			Target: aut.ID,
			Details: map[string]any{
				"project_id": aut.ProjectID,
				"autonomy":   string(targetAutonomy),
				"version":    nextVersion,
				"owner_id":   aut.OwnerID,
			},
		})
	})
	if err != nil {
		return nil, err
	}

	published, err := s.loadAutomation(ctx, aut.ID)
	if err != nil {
		return nil, err
	}
	s.publishEvent(ctx, "project:"+aut.ProjectID, "automation.state", map[string]any{
		"automation_id": published.ID,
		"state":         published.State,
		"version":       published.Version,
	})
	s.saveIdempotencyProto(ctx, in.IdempotencyKey, actor.MemberID, &v1.PublishResponse{Automation: published.ToProto()})
	return published, nil
}

// ApprovePublish approves an automation waiting in StateAwaitingApproval (L1/L2 dept_lead gate)
// and transitions it to StateActive (Published).
func (s *Service) ApprovePublish(ctx context.Context, in ApprovePublishInput) (*Automation, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return nil, err
	}
	autID := strings.TrimSpace(in.ID)
	if autID == "" {
		return nil, newError(ErrInvalidArgument, "id is required", nil)
	}
	aut, rawDef, err := s.loadAutomationWithRaw(ctx, autID)
	if err != nil {
		return nil, err
	}
	if aut.State != StateAwaitingApproval {
		return nil, newError(ErrInvalidTransition, fmt.Sprintf("automation %q is in state %q, not awaiting_approval", aut.ID, aut.State), nil)
	}
	return s.approveAndActivate(ctx, actor, aut, decodeDefinitionEnvelope(rawDef), in.IdempotencyKey, in.Note)
}

func (s *Service) approveAndActivate(
	ctx context.Context,
	actor policy.Actor,
	aut *Automation,
	env definitionEnvelope,
	idemKey string,
	note string,
) (*Automation, error) {
	if !s.canApproveL0L2(ctx, actor, aut.ProjectID) {
		return nil, newError(ErrRoleDenied, "approving L1/L2 automation requires dept_lead (automation.approve_l0_l2)", nil)
	}
	def, err := ParseDefinition(aut.DefinitionJSON)
	if err != nil {
		return nil, err
	}
	if rlErr := s.checkDefinitionRedLines(def); rlErr != nil {
		return nil, rlErr
	}

	now := s.now().UTC()
	nextRunAt, err := NextRunAfter(def, now, s.loc)
	if err != nil {
		return nil, err
	}
	nextVersion := aut.Version + 1
	aprID := env.ApprovalRefID
	env.ApprovalRefID = ""
	env.NextRunAt = nextRunAt
	env.PausedByKillSwitch = false
	env.PausedReason = ""
	env.UpdatedAt = now.UnixMilli()

	encoded, err := encodeDefinitionEnvelope(env)
	if err != nil {
		return nil, err
	}
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE automation SET version = ?, definition = ?, state = ? WHERE id = ?`,
			nextVersion, encoded, StateActive, aut.ID,
		); uerr != nil {
			return fmt.Errorf("automation: activate approved: %w", uerr)
		}
		if aprID != "" {
			_, _ = w.ExecContext(ctx, `UPDATE approval_ref SET state = 'approved' WHERE id = ?`, aprID)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "automation.published",
			Target: aut.ID,
			Details: map[string]any{
				"project_id":      aut.ProjectID,
				"autonomy":        string(aut.Autonomy),
				"version":         nextVersion,
				"approved_by":     actor.MemberID,
				"approval_ref_id": aprID,
				"note":            strings.TrimSpace(note),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	published, err := s.loadAutomation(ctx, aut.ID)
	if err != nil {
		return nil, err
	}
	s.saveIdempotencyProto(ctx, idemKey, actor.MemberID, &v1.PublishResponse{Automation: published.ToProto()})
	return published, nil
}

// Pause transitions an active automation to Paused and cancels any active runs for it.
func (s *Service) Pause(ctx context.Context, in PauseInput) (*Automation, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return nil, err
	}
	autID := strings.TrimSpace(in.ID)
	if autID == "" {
		return nil, newError(ErrInvalidArgument, "id is required", nil)
	}
	if cached, ok, err := checkIdempotencyTyped(s, ctx, in.IdempotencyKey, actor.MemberID, func() *v1.PauseResponse { return &v1.PauseResponse{} }); err != nil {
		return nil, err
	} else if ok && cached.GetAutomation() != nil {
		if aut, lerr := s.loadAutomation(ctx, autID); lerr == nil {
			return aut, nil
		}
	}

	aut, rawDef, err := s.loadAutomationWithRaw(ctx, autID)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeOperateOrManage(ctx, actor, aut.ProjectID); err != nil {
		return nil, err
	}
	if aut.State != StateActive {
		return nil, newError(ErrInvalidTransition, fmt.Sprintf("cannot pause automation in state %q (must be active)", aut.State), nil)
	}

	s.cancelActiveRuns(func(h *activeRunHandle) bool {
		return h.automationID == aut.ID
	})

	env := decodeDefinitionEnvelope(rawDef)
	env.PausedByKillSwitch = false
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "manual"
	}
	env.PausedReason = reason
	env.UpdatedAt = s.now().UTC().UnixMilli()
	encoded, err := encodeDefinitionEnvelope(env)
	if err != nil {
		return nil, err
	}

	nextVersion := aut.Version + 1
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE automation SET version = ?, definition = ?, state = ? WHERE id = ?`,
			nextVersion, encoded, StatePaused, aut.ID,
		); uerr != nil {
			return fmt.Errorf("automation: pause update: %w", uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "automation.paused",
			Target: aut.ID,
			Details: map[string]any{
				"project_id": aut.ProjectID,
				"version":    nextVersion,
				"reason":     reason,
			},
		})
	})
	if err != nil {
		return nil, err
	}

	paused, err := s.loadAutomation(ctx, aut.ID)
	if err != nil {
		return nil, err
	}
	s.publishEvent(ctx, "project:"+aut.ProjectID, "automation.state", map[string]any{
		"automation_id": paused.ID,
		"state":         paused.State,
		"version":       paused.Version,
	})
	s.saveIdempotencyProto(ctx, in.IdempotencyKey, actor.MemberID, &v1.PauseResponse{Automation: paused.ToProto()})
	return paused, nil
}

// Resume transitions a paused automation back to Active after verifying kill switch and owner
// eligibility (owner must be active and hold `automation.manage` in the project).
func (s *Service) Resume(ctx context.Context, in ResumeInput) (*Automation, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return nil, err
	}
	autID := strings.TrimSpace(in.ID)
	if autID == "" {
		return nil, newError(ErrInvalidArgument, "id is required", nil)
	}
	if cached, ok, err := checkIdempotencyTyped(s, ctx, in.IdempotencyKey, actor.MemberID, func() *v1.ResumeResponse { return &v1.ResumeResponse{} }); err != nil {
		return nil, err
	} else if ok && cached.GetAutomation() != nil {
		if aut, lerr := s.loadAutomation(ctx, autID); lerr == nil {
			return aut, nil
		}
	}

	aut, rawDef, err := s.loadAutomationWithRaw(ctx, autID)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeOperateOrManage(ctx, actor, aut.ProjectID); err != nil {
		return nil, err
	}
	if aut.State != StatePaused {
		return nil, newError(ErrInvalidTransition, fmt.Sprintf("cannot resume automation in state %q (must be paused)", aut.State), nil)
	}
	if paused, scope, reason := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
		return nil, newError(ErrKillSwitch, fmt.Sprintf("kill switch active for %s (%s)", scope, reason), nil)
	}
	if err := s.verifyOwnerEligible(ctx, aut.OwnerID, aut.ProjectID); err != nil {
		return nil, err
	}

	now := s.now().UTC()
	nextRunAt, err := NextRunAfter(aut.Definition, now, s.loc)
	if err != nil {
		return nil, err
	}
	env := decodeDefinitionEnvelope(rawDef)
	env.PausedByKillSwitch = false
	env.PausedReason = ""
	env.NextRunAt = nextRunAt
	env.UpdatedAt = now.UnixMilli()
	encoded, err := encodeDefinitionEnvelope(env)
	if err != nil {
		return nil, err
	}

	nextVersion := aut.Version + 1
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE automation SET version = ?, definition = ?, state = ? WHERE id = ?`,
			nextVersion, encoded, StateActive, aut.ID,
		); uerr != nil {
			return fmt.Errorf("automation: resume update: %w", uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "automation.resumed",
			Target: aut.ID,
			Details: map[string]any{
				"project_id": aut.ProjectID,
				"owner_id":   aut.OwnerID,
				"version":    nextVersion,
			},
		})
	})
	if err != nil {
		return nil, err
	}

	resumed, err := s.loadAutomation(ctx, aut.ID)
	if err != nil {
		return nil, err
	}
	s.publishEvent(ctx, "project:"+aut.ProjectID, "automation.state", map[string]any{
		"automation_id": resumed.ID,
		"state":         resumed.State,
		"version":       resumed.Version,
	})
	s.saveIdempotencyProto(ctx, in.IdempotencyKey, actor.MemberID, &v1.ResumeResponse{Automation: resumed.ToProto()})
	return resumed, nil
}

// SetBudgetCap explicitly sets a positive budget cap or clears it to Unlimited (`capMicro == nil`)
// on an automation (R50, Q6). Audits `setting.changed` with old and new values.
func (s *Service) SetBudgetCap(ctx context.Context, actorID, automationID string, capMicro *int64) (*Automation, error) {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return nil, err
	}
	if capMicro != nil && *capMicro <= 0 {
		return nil, newError(ErrInvalidArgument, "budget_cap_micro must be positive; pass nil for Unlimited", nil)
	}
	aut, rawDef, err := s.loadAutomationWithRaw(ctx, strings.TrimSpace(automationID))
	if err != nil {
		return nil, err
	}
	if err := s.requireBudgetEdit(ctx, actor, aut.ProjectID); err != nil {
		return nil, err
	}

	env := decodeDefinitionEnvelope(rawDef)
	oldCap := cloneInt64Ptr(env.BudgetCapMicro)
	env.BudgetCapMicro = cloneInt64Ptr(capMicro)
	env.UpdatedAt = s.now().UTC().UnixMilli()
	encoded, err := encodeDefinitionEnvelope(env)
	if err != nil {
		return nil, err
	}
	nextVersion := aut.Version + 1

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE automation SET version = ?, definition = ? WHERE id = ?`,
			nextVersion, encoded, aut.ID,
		); uerr != nil {
			return fmt.Errorf("automation: update budget cap: %w", uerr)
		}
		var oldVal, newVal any
		if oldCap != nil {
			oldVal = *oldCap
		}
		if capMicro != nil {
			newVal = *capMicro
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "setting.changed",
			Target: "budget:automation:" + aut.ID,
			Details: map[string]any{
				"key":        "budget:automation:" + aut.ID,
				"scope_kind": "automation",
				"scope_id":   aut.ID,
				"project_id": aut.ProjectID,
				"old":        oldVal,
				"new":        newVal,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return s.loadAutomation(ctx, aut.ID)
}

// ---------- V6 Handover Integration (WP-183) ----------

// ListOwnedAutomations discovers all non-disabled/non-deleted automations owned by memberID
// (matching handover/discovery.go's automation discovery semantics).
func (s *Service) ListOwnedAutomations(ctx context.Context, memberID string, projectIDs ...string) ([]OwnedAutomation, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return nil, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	projFilter := make(map[string]bool, len(projectIDs))
	for _, p := range projectIDs {
		p = strings.TrimSpace(p)
		if p != "" {
			projFilter[p] = true
		}
	}

	var out []OwnedAutomation
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(project_id, ''), COALESCE(owner_id, ''),
			       COALESCE(version, 1), COALESCE(autonomy, 'L0'),
			       COALESCE(definition, ''), COALESCE(state, '')
			FROM automation
			WHERE owner_id = ?
			  AND LOWER(COALESCE(state, '')) NOT IN ('deleted', 'archived', 'disabled')
			ORDER BY id ASC`, memberID)
		if qerr != nil {
			return fmt.Errorf("automation: list owned: %w", qerr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				id, projID, ownerID, autonomy, rawDef, state string
				version                                      int64
			)
			if serr := rows.Scan(&id, &projID, &ownerID, &version, &autonomy, &rawDef, &state); serr != nil {
				return fmt.Errorf("automation: scan owned: %w", serr)
			}
			if len(projFilter) > 0 && !projFilter[projID] {
				continue
			}
			env := decodeDefinitionEnvelope(rawDef)
			out = append(out, OwnedAutomation{
				ID:        id,
				ProjectID: projID,
				Name:      env.Name,
				OwnerID:   ownerID,
				Autonomy:  policy.AutonomyLevel(autonomy),
				State:     state,
				Version:   version,
			})
		}
		return rows.Err()
	})
	return out, err
}

// ReassignOwner transfers ownership of an automation to an eligible active member holding
// `automation.manage` (builder or higher) in the automation's project.
func (s *Service) ReassignOwner(ctx context.Context, in ReassignOwnerInput) (*Automation, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return nil, err
	}
	autID := strings.TrimSpace(in.AutomationID)
	newOwnerID := strings.TrimSpace(in.NewOwnerID)
	if autID == "" || newOwnerID == "" {
		return nil, newError(ErrInvalidArgument, "automation_id and new_owner_id are required", nil)
	}
	if s.deps.Policy != nil {
		ok, aerr := s.deps.Policy.Allow(ctx, actor.MemberID, "handover.resolve", identity.ScopeAll)
		if aerr != nil {
			return nil, fmt.Errorf("automation: check handover.resolve: %w", aerr)
		}
		if !ok {
			return nil, newError(ErrRoleDenied, "reassigning automation ownership requires handover.resolve (admin/super_admin)", nil)
		}
	}

	aut, rawDef, err := s.loadAutomationWithRaw(ctx, autID)
	if err != nil {
		return nil, err
	}
	if err := s.verifyOwnerEligible(ctx, newOwnerID, aut.ProjectID); err != nil {
		return nil, err
	}

	env := decodeDefinitionEnvelope(rawDef)
	now := s.now().UTC()
	nextState := aut.State
	if in.AutoResume && aut.State == StatePaused {
		if paused, _, _ := s.isKillSwitchPaused(ctx, aut.ProjectID, newOwnerID, aut.ID); !paused {
			nextState = StateActive
			env.PausedByKillSwitch = false
			env.PausedReason = ""
			if nextRunAt, nerr := NextRunAfter(aut.Definition, now, s.loc); nerr == nil {
				env.NextRunAt = nextRunAt
			}
		}
	}
	env.UpdatedAt = now.UnixMilli()
	encoded, err := encodeDefinitionEnvelope(env)
	if err != nil {
		return nil, err
	}
	nextVersion := aut.Version + 1

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE automation
			SET owner_id = ?, version = ?, definition = ?, state = ?
			WHERE id = ?`,
			newOwnerID, nextVersion, encoded, nextState, aut.ID,
		); uerr != nil {
			return fmt.Errorf("automation: reassign owner: %w", uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "automation.owner_reassigned",
			Target: aut.ID,
			Details: map[string]any{
				"project_id":   aut.ProjectID,
				"old_owner_id": aut.OwnerID,
				"new_owner_id": newOwnerID,
				"state":        nextState,
				"note":         strings.TrimSpace(in.Note),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return s.loadAutomation(ctx, aut.ID)
}

// ---------- P13 Kill Switch Hooks & Scope Enforcement ----------

// OnKillSwitchChanged handles transitions of the hub P13 kill switch (`ledger.Options.OnKillSwitchChanged`).
// When enabled, it immediately cancels matching active runs and pauses matching active automations;
// when disabled, it cleanly resumes automations that were paused by the kill switch (leaving manually
// paused automations untouched).
func (s *Service) OnKillSwitchChanged(ctx context.Context, st ledger.KillSwitchStatus) {
	if st.On {
		_ = s.applyKillSwitchPause(ctx, st.Scope, st.UpdatedBy, st.Reason)
		return
	}
	_ = s.applyKillSwitchRelease(ctx, st.UpdatedBy)
}

// SetAutomationKillSwitch toggles a single-automation kill switch (`automation:<id>` scope),
// complementing ledger's `all`, `project:<id>`, and `member:<id>` scopes.
func (s *Service) SetAutomationKillSwitch(ctx context.Context, actorID, automationID string, on bool, reason string) error {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return err
	}
	if s.deps.Policy != nil {
		ok, aerr := s.deps.Policy.Allow(ctx, actor.MemberID, "killswitch.toggle", identity.ScopeAll)
		if aerr != nil {
			return fmt.Errorf("automation: check killswitch.toggle: %w", aerr)
		}
		if !ok {
			return newError(ErrRoleDenied, "toggling automation kill switch requires killswitch.toggle (admin/super_admin)", nil)
		}
	}
	automationID = strings.TrimSpace(automationID)
	if automationID == "" {
		return newError(ErrInvalidArgument, "automation_id is required", nil)
	}
	if _, err := s.loadAutomation(ctx, automationID); err != nil {
		return err
	}

	scope := "automation:" + automationID
	s.ksMu.Lock()
	if on {
		s.autoKS[automationID] = automationKillSwitchEntry{
			Reason:    strings.TrimSpace(reason),
			UpdatedBy: actor.MemberID,
			UpdatedAt: s.now().UTC().UnixMilli(),
		}
	} else {
		delete(s.autoKS, automationID)
	}
	s.ksMu.Unlock()

	if on {
		return s.applyKillSwitchPause(ctx, scope, actor.MemberID, reason)
	}
	return s.applyKillSwitchRelease(ctx, actor.MemberID)
}

// SyncKillSwitch reconciles persisted automation states against the current KillSwitchPort state.
func (s *Service) SyncKillSwitch(ctx context.Context) error {
	if s.deps.KillSwitch == nil {
		return nil
	}
	// Check hub-wide / active automations against KillSwitchPort.
	var activeList []*Automation
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT a.id, COALESCE(a.project_id, ''), COALESCE(a.owner_id, ''),
			       COALESCE(m.name, ''), COALESCE(a.version, 1),
			       COALESCE(a.autonomy, 'L0'), COALESCE(a.definition, ''), COALESCE(a.state, '')
			FROM automation a
			LEFT JOIN member m ON m.id = a.owner_id
			WHERE LOWER(COALESCE(a.state, '')) IN ('active', 'paused')`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			aut, serr := scanAutomationRow(rows)
			if serr != nil {
				return serr
			}
			activeList = append(activeList, aut)
		}
		return rows.Err()
	}); err != nil {
		return err
	}

	for _, aut := range activeList {
		paused, scope, reason := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID)
		if paused && aut.State == StateActive {
			if err := s.applyKillSwitchPause(ctx, scope, "system", reason); err != nil {
				return err
			}
		} else if !paused && aut.State == StatePaused && aut.PausedByKillSwitch {
			if err := s.applyKillSwitchRelease(ctx, "system"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) applyKillSwitchPause(ctx context.Context, scope, actorID, reason string) error {
	if actorID == "" {
		actorID = "system"
	}
	// 1. Immediately cancel any matching in-flight runs.
	s.cancelActiveRuns(func(h *activeRunHandle) bool {
		return killSwitchScopeMatches(scope, h.projectID, h.ownerID, h.automationID)
	})

	// 2. Pause every active automation matching scope in SQLite.
	nowMs := s.now().UTC().UnixMilli()
	var pausedIDs []string
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		rows, qerr := w.QueryContext(ctx, `
			SELECT id, COALESCE(project_id, ''), COALESCE(owner_id, ''), COALESCE(version, 1), COALESCE(definition, '')
			FROM automation
			WHERE LOWER(COALESCE(state, '')) = 'active'
			ORDER BY id ASC`)
		if qerr != nil {
			return fmt.Errorf("automation: query active for kill switch: %w", qerr)
		}
		type targetRow struct {
			id, projID, ownerID, rawDef string
			version                     int64
		}
		var targets []targetRow
		for rows.Next() {
			var tr targetRow
			if serr := rows.Scan(&tr.id, &tr.projID, &tr.ownerID, &tr.version, &tr.rawDef); serr != nil {
				_ = rows.Close()
				return serr
			}
			if killSwitchScopeMatches(scope, tr.projID, tr.ownerID, tr.id) {
				targets = append(targets, tr)
			}
		}
		if cerr := rows.Close(); cerr != nil {
			return cerr
		}
		if rerr := rows.Err(); rerr != nil {
			return rerr
		}

		for _, tr := range targets {
			env := decodeDefinitionEnvelope(tr.rawDef)
			env.PausedByKillSwitch = true
			env.PausedReason = "kill_switch:" + scope
			env.UpdatedAt = nowMs
			enc, merr := encodeDefinitionEnvelope(env)
			if merr != nil {
				return merr
			}
			if _, uerr := w.ExecContext(ctx, `
				UPDATE automation
				SET state = ?, version = ?, definition = ?
				WHERE id = ?`,
				StatePaused, tr.version+1, enc, tr.id,
			); uerr != nil {
				return fmt.Errorf("automation: kill switch pause %s: %w", tr.id, uerr)
			}
			pausedIDs = append(pausedIDs, tr.id)
		}
		if len(pausedIDs) > 0 {
			return s.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actorID,
				Action: "automation.kill_switch_paused",
				Target: scope,
				Details: map[string]any{
					"scope":          scope,
					"reason":         reason,
					"automation_ids": pausedIDs,
					"count":          len(pausedIDs),
				},
			})
		}
		return nil
	})
	return err
}

func (s *Service) applyKillSwitchRelease(ctx context.Context, actorID string) error {
	if actorID == "" {
		actorID = "system"
	}
	type candidate struct {
		id, projID, ownerID, rawDef string
		version                     int64
	}
	var candidates []candidate
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(project_id, ''), COALESCE(owner_id, ''), COALESCE(version, 1), COALESCE(definition, '')
			FROM automation
			WHERE LOWER(COALESCE(state, '')) = 'paused'
			ORDER BY id ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var c candidate
			if serr := rows.Scan(&c.id, &c.projID, &c.ownerID, &c.version, &c.rawDef); serr != nil {
				return serr
			}
			env := decodeDefinitionEnvelope(c.rawDef)
			if env.PausedByKillSwitch {
				candidates = append(candidates, c)
			}
		}
		return rows.Err()
	}); err != nil {
		return err
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	var eligible []candidate
	for _, c := range candidates {
		if paused, _, _ := s.isKillSwitchPaused(ctx, c.projID, c.ownerID, c.id); paused {
			continue
		}
		if err := s.verifyOwnerEligible(ctx, c.ownerID, c.projID); err != nil {
			continue
		}
		eligible = append(eligible, c)
	}
	if len(eligible) == 0 {
		return nil
	}

	var resumedIDs []string
	return s.store.Tx(ctx, func(w *store.Writer) error {
		for _, c := range eligible {
			env := decodeDefinitionEnvelope(c.rawDef)
			env.PausedByKillSwitch = false
			env.PausedReason = ""
			env.UpdatedAt = nowMs
			if def, perr := ParseDefinition(env.DefinitionJSON); perr == nil {
				if nextRunAt, nerr := NextRunAfter(def, now, s.loc); nerr == nil {
					env.NextRunAt = nextRunAt
				}
			}
			enc, merr := encodeDefinitionEnvelope(env)
			if merr != nil {
				return merr
			}
			if _, uerr := w.ExecContext(ctx, `
				UPDATE automation
				SET state = ?, version = ?, definition = ?
				WHERE id = ? AND LOWER(COALESCE(state, '')) = 'paused'`,
				StateActive, c.version+1, enc, c.id,
			); uerr != nil {
				return fmt.Errorf("automation: kill switch resume %s: %w", c.id, uerr)
			}
			resumedIDs = append(resumedIDs, c.id)
		}
		if len(resumedIDs) > 0 {
			return s.recordAuditTx(ctx, w, AuditEvent{
				Actor:  actorID,
				Action: "automation.kill_switch_resumed",
				Target: "all",
				Details: map[string]any{
					"automation_ids": resumedIDs,
					"count":          len(resumedIDs),
				},
			})
		}
		return nil
	})
}

func (s *Service) isKillSwitchPaused(ctx context.Context, projectID, ownerID, automationID string) (bool, string, string) {
	if s.deps.KillSwitch != nil {
		if paused, scope, reason := s.deps.KillSwitch.IsPaused(ctx, projectID, ownerID, automationID); paused {
			return true, scope, reason
		}
	}
	if automationID != "" {
		s.ksMu.RLock()
		entry, ok := s.autoKS[automationID]
		s.ksMu.RUnlock()
		if ok {
			return true, "automation:" + automationID, entry.Reason
		}
	}
	return false, "", ""
}

func (s *Service) cancelActiveRuns(match func(*activeRunHandle) bool) {
	s.runsMu.Lock()
	var toCancel []context.CancelFunc
	for _, h := range s.activeRuns {
		if match(h) {
			toCancel = append(toCancel, h.cancel)
		}
	}
	s.runsMu.Unlock()
	for _, fn := range toCancel {
		fn()
	}
}

// ---------- Internal Authorization & Loading Helpers ----------

func (s *Service) requireActiveActor(ctx context.Context, memberID string) (policy.Actor, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return policy.Actor{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.deps.Policy == nil {
		return policy.Actor{MemberID: memberID, Status: policy.MemberStatusActive}, nil
	}
	actor, err := s.deps.Policy.LoadActor(ctx, memberID)
	if err != nil {
		return policy.Actor{}, fmt.Errorf("automation: load actor %s: %w", memberID, err)
	}
	if actor.EffectiveStatus() == policy.MemberStatusDeactivated {
		return policy.Actor{}, newError(ErrMemberDeactivated, "member account is deactivated", nil)
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return policy.Actor{}, newError(ErrRoleDenied, fmt.Sprintf("member status %q is not active", actor.EffectiveStatus()), nil)
	}
	return actor, nil
}

func (s *Service) requireProjectRead(ctx context.Context, actor policy.Actor, projectID string) error {
	if s.deps.Policy == nil || projectID == "" {
		return nil
	}
	dec := s.deps.Policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "thread.ask_shared",
		Target: policy.Target{
			Kind:             "project",
			ID:               projectID,
			ProjectID:        projectID,
			ThreadVisibility: "shared",
			Scope:            "project:" + projectID,
		},
	})
	if dec.Allowed || dec.Effect == policy.EffectReadOnly || dec.Effect == policy.EffectMetadataOnly {
		return nil
	}
	return policyDecisionToError(dec)
}

func (s *Service) authorizeManage(ctx context.Context, actor policy.Actor, projectID string, autonomy policy.AutonomyLevel) error {
	if s.deps.Policy == nil {
		return nil
	}
	dec := s.deps.Policy.Evaluate(ctx, policy.Request{
		Actors:        []policy.Actor{actor},
		Action:        "automation.manage",
		AutonomyLevel: autonomy,
		Target: policy.Target{
			Kind:      "automation",
			ProjectID: projectID,
			Scope:     "project:" + projectID,
		},
	})
	// Allow drafting L3 even though Evaluate returns RequireApproval (red_line) on L3; Publish blocks L3.
	if dec.Allowed {
		return nil
	}
	if autonomy == policy.AutonomyL3 && dec.Effect == policy.EffectRequireApproval && dec.Reason == policy.ReasonRedLine {
		// Still check actor has automation.manage + lead min_role without red-line flag.
		baseDec := s.deps.Policy.Evaluate(ctx, policy.Request{
			Actors:        []policy.Actor{actor},
			Action:        "automation.manage",
			AutonomyLevel: autonomy,
			Target: policy.Target{
				Kind:            "automation",
				ProjectID:       projectID,
				Scope:           "project:" + projectID,
				RedLineApproved: true,
			},
		})
		if baseDec.Allowed {
			return nil
		}
		return policyDecisionToError(baseDec)
	}
	return policyDecisionToError(dec)
}

func (s *Service) authorizeOperateOrManage(ctx context.Context, actor policy.Actor, projectID string) error {
	if s.deps.Policy == nil {
		return nil
	}
	if ok, err := s.deps.Policy.Allow(ctx, actor.MemberID, "automation.manage", "project:"+projectID); err == nil && ok {
		return nil
	}
	if ok, err := s.deps.Policy.Allow(ctx, actor.MemberID, "hub.operate", identity.ScopeAll); err == nil && ok {
		return nil
	}
	return newError(ErrRoleDenied, fmt.Sprintf("requires automation.manage in project:%s or hub.operate", projectID), nil)
}

func (s *Service) requireBudgetEdit(ctx context.Context, actor policy.Actor, projectID string) error {
	if s.deps.Policy == nil {
		return nil
	}
	ok, err := s.deps.Policy.Allow(ctx, actor.MemberID, "budget.project", "project:"+projectID)
	if err != nil {
		return fmt.Errorf("automation: check budget.project: %w", err)
	}
	if !ok {
		return newError(ErrRoleDenied, "setting automation budget cap requires budget.project (lead or admin)", nil)
	}
	return nil
}

func (s *Service) canApproveL0L2(ctx context.Context, actor policy.Actor, projectID string) bool {
	if s.deps.Policy == nil {
		return true
	}
	ok, err := s.deps.Policy.Allow(ctx, actor.MemberID, "automation.approve_l0_l2", "project:"+projectID)
	if err == nil && ok {
		return true
	}
	// Check Evaluate with full dept_lead department-to-project expansion.
	dec := s.deps.Policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "automation.approve_l0_l2",
		Target: policy.Target{
			Kind:      "automation",
			ProjectID: projectID,
			Scope:     "project:" + projectID,
		},
	})
	return dec.Allowed
}

func (s *Service) verifyOwnerEligible(ctx context.Context, ownerID, projectID string) error {
	ownerID = strings.TrimSpace(ownerID)
	if ownerID == "" {
		return newError(ErrOwnerUnavailable, "automation has no owner", nil)
	}
	if s.deps.Policy == nil {
		return nil
	}
	owner, err := s.deps.Policy.LoadActor(ctx, ownerID)
	if err != nil {
		return newError(ErrOwnerUnavailable, fmt.Sprintf("cannot load owner %q: %v", ownerID, err), err)
	}
	if owner.EffectiveStatus() != policy.MemberStatusActive {
		return newError(ErrOwnerUnavailable, fmt.Sprintf("owner %q is %s; reassign via handover first", ownerID, owner.EffectiveStatus()), nil)
	}
	ok, err := s.deps.Policy.Allow(ctx, ownerID, "automation.manage", "project:"+projectID)
	if err != nil {
		return fmt.Errorf("automation: check owner automation.manage: %w", err)
	}
	if !ok {
		return newError(ErrOwnerUnavailable, fmt.Sprintf("owner %q lacks automation.manage (builder+) in project:%s", ownerID, projectID), nil)
	}
	return nil
}

func (s *Service) checkDefinitionRedLines(def Definition) error {
	if s.deps.Policy == nil {
		return nil
	}
	for _, st := range def.Steps {
		if st.Prompt != "" {
			if rl := s.deps.Policy.ClassifyRedLine(st.Prompt); rl.Matched {
				return newError(ErrRedLine, fmt.Sprintf("step %q matches red line (%s)", st.ID, rl.HighestCategory), nil)
			}
		}
		if st.Cmd != "" {
			if rl := s.deps.Policy.ClassifyRedLine(st.Cmd); rl.Matched {
				return newError(ErrRedLine, fmt.Sprintf("step %q command matches red line (%s)", st.ID, rl.HighestCategory), nil)
			}
		}
		if len(st.EffectPayload) > 0 {
			if raw, err := json.Marshal(st.EffectPayload); err == nil {
				if rl := s.deps.Policy.ClassifyRedLine(string(raw)); rl.Matched {
					return newError(ErrRedLine, fmt.Sprintf("step %q side-effect payload matches red line (%s)", st.ID, rl.HighestCategory), nil)
				}
			}
		}
	}
	return nil
}

func (s *Service) loadAutomation(ctx context.Context, automationID string) (*Automation, error) {
	aut, _, err := s.loadAutomationWithRaw(ctx, automationID)
	return aut, err
}

func (s *Service) loadAutomationWithRaw(ctx context.Context, automationID string) (*Automation, string, error) {
	var (
		aut    *Automation
		rawDef string
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx, `
			SELECT a.id, COALESCE(a.project_id, ''), COALESCE(a.owner_id, ''),
			       COALESCE(m.name, ''), COALESCE(a.version, 1),
			       COALESCE(a.autonomy, 'L0'), COALESCE(a.definition, ''), COALESCE(a.state, 'draft')
			FROM automation a
			LEFT JOIN member m ON m.id = a.owner_id
			WHERE a.id = ? AND LOWER(COALESCE(a.state, '')) <> 'deleted'`, automationID)
		var (
			id, projID, ownerID, ownerName, autonomy, state string
			version                                         int64
		)
		if serr := row.Scan(&id, &projID, &ownerID, &ownerName, &version, &autonomy, &rawDef, &state); serr != nil {
			if errors.Is(serr, sql.ErrNoRows) {
				return newError(ErrNotFound, fmt.Sprintf("automation %q not found", automationID), serr)
			}
			return fmt.Errorf("automation: load %s: %w", automationID, serr)
		}
		aut = buildAutomationFromRow(id, projID, ownerID, ownerName, version, autonomy, rawDef, state)
		return nil
	})
	return aut, rawDef, err
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAutomationRow(sc rowScanner) (*Automation, error) {
	var (
		id, projID, ownerID, ownerName, autonomy, rawDef, state string
		version                                                 int64
	)
	if err := sc.Scan(&id, &projID, &ownerID, &ownerName, &version, &autonomy, &rawDef, &state); err != nil {
		return nil, fmt.Errorf("automation: scan row: %w", err)
	}
	return buildAutomationFromRow(id, projID, ownerID, ownerName, version, autonomy, rawDef, state), nil
}

func buildAutomationFromRow(id, projID, ownerID, ownerName string, version int64, autonomy, rawDef, state string) *Automation {
	env := decodeDefinitionEnvelope(rawDef)
	def, _ := ParseDefinition(env.DefinitionJSON)
	name := env.Name
	if name == "" {
		name = id
	}
	aut := &Automation{
		ID:                 id,
		ProjectID:          projID,
		OwnerID:            ownerID,
		OwnerName:          ownerName,
		Name:               name,
		Version:            version,
		Autonomy:           policy.AutonomyLevel(autonomy),
		DefinitionJSON:     env.DefinitionJSON,
		Definition:         def,
		State:              strings.ToLower(strings.TrimSpace(state)),
		LastRunAt:          cloneInt64Ptr(env.LastRunAt),
		NextRunAt:          cloneInt64Ptr(env.NextRunAt),
		BudgetCapMicro:     cloneInt64Ptr(env.BudgetCapMicro),
		TestedVersion:      env.TestedVersion,
		ApprovalRefID:      env.ApprovalRefID,
		PausedByKillSwitch: env.PausedByKillSwitch,
		PausedReason:       env.PausedReason,
		CreatedAt:          env.CreatedAt,
		UpdatedAt:          env.UpdatedAt,
	}
	if env.Draft != nil {
		draftDef, _ := ParseDefinition(env.Draft.DefinitionJSON)
		aut.Draft = &Automation{
			ID:             id,
			ProjectID:      projID,
			OwnerID:        ownerID,
			OwnerName:      ownerName,
			Name:           env.Draft.Name,
			Version:        env.Draft.Version,
			Autonomy:       policy.AutonomyLevel(env.Draft.Autonomy),
			DefinitionJSON: env.Draft.DefinitionJSON,
			Definition:     draftDef,
			State:          StateDraft,
			BudgetCapMicro: cloneInt64Ptr(env.Draft.BudgetCapMicro),
			TestedVersion:  env.Draft.TestedVersion,
			UpdatedAt:      env.Draft.UpdatedAt,
		}
		if env.Draft.TestedVersion == env.Draft.Version && env.Draft.Version > 0 {
			aut.Draft.State = StateTesting
		}
	}
	return aut
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if s.audit == nil {
		return nil
	}
	if txSink, ok := s.audit.(TxAuditSink); ok {
		return txSink.RecordTx(ctx, w, ev)
	}
	w.AfterCommit(func() {
		_ = s.audit.Record(context.Background(), ev)
	})
	return nil
}

func (s *Service) publishEvent(ctx context.Context, topic, event string, payload any) {
	if s.deps.Publisher == nil {
		return
	}
	if err := s.deps.Publisher.Publish(ctx, topic, event, payload); err != nil {
		s.logger.Warn("automation: publish stream event failed", "topic", topic, "event", event, "error", err)
	}
}

func (s *Service) newPrefixedULID(prefix string) string {
	id, err := ulid.New(ulid.Timestamp(s.now().UTC()), rand.Reader)
	if err != nil {
		return prefix + ulid.Make().String()
	}
	return prefix + id.String()
}

func (s *Service) checkIdempotencyProto(ctx context.Context, key, memberID string, factory func() proto.Message) (proto.Message, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, false, nil
	}
	scopedKey := "automation:" + key
	var raw []byte
	var found bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var savedMember string
		qerr := r.QueryRowContext(ctx,
			`SELECT COALESCE(member_id, ''), response FROM idempotency WHERE key = ?`, scopedKey,
		).Scan(&savedMember, &raw)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		if savedMember == "" || savedMember == memberID {
			found = true
		}
		return nil
	})
	if err != nil || !found {
		return nil, false, err
	}
	msg := factory()
	if uerr := proto.Unmarshal(raw, msg); uerr != nil {
		return nil, false, nil
	}
	return msg, true, nil
}

func (s *Service) saveIdempotencyProto(ctx context.Context, key, memberID string, msg proto.Message) {
	key = strings.TrimSpace(key)
	if key == "" || msg == nil {
		return
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		return
	}
	scopedKey := "automation:" + key
	nowMs := s.now().UTC().UnixMilli()
	_ = s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT OR IGNORE INTO idempotency (key, member_id, response, at)
			VALUES (?, ?, ?, ?)`, scopedKey, memberID, raw, nowMs)
		return err
	})
}

func checkIdempotencyTyped[T proto.Message](s *Service, ctx context.Context, key, memberID string, factory func() T) (T, bool, error) {
	var zero T
	msg, ok, err := s.checkIdempotencyProto(ctx, key, memberID, func() proto.Message { return factory() })
	if err != nil || !ok {
		return zero, false, err
	}
	typed, ok := msg.(T)
	if !ok {
		return zero, false, nil
	}
	return typed, true, nil
}

func encodeOffsetToken(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeOffsetToken(token string) int {
	token = strings.TrimSpace(token)
	if token == "" {
		return 0
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(string(b))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
