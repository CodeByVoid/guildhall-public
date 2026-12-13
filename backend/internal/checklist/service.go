package checklist

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

var reAppKey = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)

// Service owns WP-194 guided checklist runs (`checklist_run`, `checklist_step`), YAML definitions
// (`ops/checklists/*.yaml`), automatic hub-side detectors, two-person last-RM revocation, and
// WP-183 handover item linkage.
type Service struct {
	store       *store.Store
	settings    *settings.Registry
	policy      *policy.Engine
	verifier    TokenVerifier
	audit       AuditSink
	defs        map[Kind]*Definition
	devinfo     DevinfoInspector
	appRepo     AppRepoInspector
	packageJobs PackageJobInspector
	devAccounts DevAccountInspector
	ghTeamChk   GitHubTeamMembershipChecker
	roles       RoleManager
	handover    HandoverPort
	now         func() time.Time
	logger      *slog.Logger
}

// New constructs a checklist.Service, loading and validating all three YAML step definition files.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, newError(ErrInvalidArgument, "store is required", nil)
	}
	defs, err := LoadAllDefinitions(cfg.DefinitionsDir)
	if err != nil {
		return nil, err
	}
	pkgJobs := cfg.PackageJobs
	if pkgJobs == nil {
		pkgJobs = &SQLitePackageJobInspector{Store: cfg.Store}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &Service{
		store:       cfg.Store,
		settings:    cfg.Settings,
		policy:      cfg.Policy,
		verifier:    cfg.Verifier,
		audit:       cfg.Audit,
		defs:        defs,
		devinfo:     cfg.Devinfo,
		appRepo:     cfg.AppRepo,
		packageJobs: pkgJobs,
		devAccounts: cfg.DevAccounts,
		ghTeamChk:   cfg.GitHubTeamChk,
		roles:       cfg.Roles,
		handover:    cfg.Handover,
		now:         nowFn,
		logger:      logger,
	}, nil
}

// Definition returns the parsed YAML definition for kind.
func (s *Service) Definition(kind Kind) (*Definition, bool) {
	d, ok := s.defs[kind]
	return d, ok
}

// StartChecklist creates (or resumes an existing open) guided checklist run for (kind, subject),
// initiates role revocation (with real two-person confirmation when removing the last release
// manager) and handover linkage for `remove_release_manager`, runs initial auto-detectors, and
// writes hash-chained audit rows (WP-194).
func (s *Service) StartChecklist(ctx context.Context, in StartInput) (*Run, error) {
	if isMobileOrH5Client(in.ClientKind) {
		return nil, newError(ErrDesktopRequired, "starting a checklist requires a desktop client", nil)
	}
	if !in.Kind.Valid() {
		return nil, newFieldError(ErrInvalidArgument, fmt.Sprintf("unsupported checklist kind %q", in.Kind), FieldError{
			Field:   "kind",
			Reason:  "invalid_enum",
			Message: "kind must be add_app, add_release_manager, or remove_release_manager",
		})
	}
	if err := s.authorizeStart(ctx, in.ActorID, in.Kind); err != nil {
		return nil, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	subject, err := normalizeSubject(in.Kind, in.Subject)
	if err != nil {
		return nil, err
	}

	// Resume an existing running checklist for (kind, subject) if one is already open (§21.20).
	if existingID, ferr := s.findOpenRunID(ctx, in.Kind, subject); ferr != nil {
		return nil, ferr
	} else if existingID != "" {
		return s.RunChecklistDetectorsAs(ctx, actor, in.ClientKind, existingID)
	}

	def := s.defs[in.Kind]
	nowMs := s.now().UTC().UnixMilli()
	runID := "chk_" + ulid.Make().String()

	auditDetails := map[string]any{
		"run_id":     runID,
		"kind":       string(in.Kind),
		"subject":    subject,
		"step_count": len(def.Steps),
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, execErr := w.ExecContext(ctx, `
			INSERT INTO checklist_run (id, kind, subject, started_by, started_at, status)
			VALUES (?, ?, ?, ?, ?, 'running')`,
			runID, string(in.Kind), subject, actor, nowMs,
		); execErr != nil {
			return fmt.Errorf("checklist: insert checklist_run: %w", execErr)
		}
		for idx, sd := range def.Steps {
			if _, execErr := w.ExecContext(ctx, `
				INSERT INTO checklist_step (run_id, idx, key, status, detail, updated_at)
				VALUES (?, ?, ?, 'todo', '', ?)`,
				runID, idx, sd.Key, nowMs,
			); execErr != nil {
				return fmt.Errorf("checklist: insert checklist_step %s: %w", sd.Key, execErr)
			}
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actor,
			Action:  AuditChecklistStarted,
			Target:  runID,
			Details: auditDetails,
		})
	})
	if err != nil {
		return nil, err
	}
	s.recordNonTxAuditFallback(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditChecklistStarted,
		Target:  runID,
		Details: auditDetails,
	})

	var pendingTP *identity.TwoPersonPending
	var handoverLink *HandoverLink

	// For remove_release_manager: invoke real role revocation (routing through twoperson when
	// removing the last release_manager) and link/ensure the WP-183 devinfo_recipient handover item.
	if in.Kind == KindRemoveReleaseManager {
		if s.roles != nil {
			hasGrant, gerr := s.roles.HasReleaseManagerGrant(ctx, subject)
			if gerr != nil {
				return nil, gerr
			}
			if hasGrant {
				tp, rerr := s.roles.RevokeReleaseManager(ctx, RevokeRMInput{
					ActorID:    actor,
					MemberID:   subject,
					Reason:     "remove_release_manager checklist " + runID,
					ClientKind: in.ClientKind,
				})
				if rerr != nil {
					return nil, rerr
				}
				if tp != nil {
					pendingTP = tp
					detail := fmt.Sprintf("two_person_pending: %s (%s) — awaiting second admin confirmation to revoke last release_manager", tp.RequestID, tp.State)
					_ = s.persistStepUpdate(ctx, actor, runID, "revoke_role", StepTodo, StepRunning, detail, false, false)
				}
			}
		}
		if s.handover != nil {
			if link, herr := s.handover.FindOrStartDevinfoItem(ctx, actor, subject); herr == nil && link != nil {
				handoverLink = link
			}
		}
	}

	run, err := s.RunChecklistDetectorsAs(ctx, actor, in.ClientKind, runID)
	if err != nil {
		return nil, err
	}
	if pendingTP != nil {
		run.TwoPerson = pendingTP
	}
	if handoverLink != nil {
		run.HandoverID = handoverLink.HandoverID
		run.HandoverItemID = handoverLink.ItemID
	}
	if len(in.Placeholders) > 0 {
		applyExtraPlaceholders(run, in.Placeholders)
	}
	s.appendHubChecklistEventBestEffort(ctx, EventChecklistStarted, run)
	return run, nil
}

// GetChecklist loads a checklist run by ID, enforcing caller access and hydrating YAML definitions
// and rendered commands (WP-194).
func (s *Service) GetChecklist(ctx context.Context, actorID, runID string) (*Run, error) {
	run, err := s.loadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeViewRun(ctx, actorID, run); err != nil {
		return nil, err
	}
	return run, nil
}

// ListChecklists lists recent checklist runs (optionally filtered by kind and status).
func (s *Service) ListChecklists(ctx context.Context, actorID string, kind Kind, status RunStatus) ([]Run, error) {
	if err := s.authorizeSigningScreen(ctx, actorID); err != nil {
		return nil, err
	}
	var ids []string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		query := `SELECT id FROM checklist_run WHERE 1=1`
		var args []any
		if kind != "" {
			query += ` AND kind = ?`
			args = append(args, string(kind))
		}
		if status != "" {
			query += ` AND status = ?`
			args = append(args, string(status))
		}
		query += ` ORDER BY started_at DESC LIMIT 100`
		rows, qerr := r.QueryContext(ctx, query, args...)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				return serr
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("checklist: list runs: %w", err)
	}
	runs := make([]Run, 0, len(ids))
	for _, id := range ids {
		run, lerr := s.loadRun(ctx, id)
		if lerr != nil {
			return nil, lerr
		}
		runs = append(runs, *run)
	}
	return runs, nil
}

// RunChecklistDetectors evaluates all automatic hub-side detectors for runID, updates any changed
// step rows, and completes the run if every step is `done` or `skipped` (WP-194).
func (s *Service) RunChecklistDetectors(ctx context.Context, runID string) (*Run, error) {
	return s.RunChecklistDetectorsAs(ctx, "system", identity.ClientKindMacOS, runID)
}

// RunChecklistDetectorsAs executes all automatic detectors for runID on behalf of actorID.
func (s *Service) RunChecklistDetectorsAs(ctx context.Context, actorID string, clientKind identity.ClientKind, runID string) (*Run, error) {
	run, err := s.loadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.Status == RunDone || run.Status == RunCancelled {
		return run, nil
	}

	dc := s.buildDetectContext(ctx, actorID, clientKind, run)

	anyChanged := false
	for i := range run.Steps {
		st := run.Steps[i]
		if st.Detector == DetectorHandoverItemResolved {
			dc.precedingComplete = allPrecedingStepsComplete(run.Steps[:i])
		}
		out, derr := s.evaluateStepDetector(ctx, dc, st)
		if derr != nil {
			s.logger.Warn("checklist: detector failed", "run_id", run.ID, "step", st.Key, "detector", st.Detector, "err", derr)
			continue
		}
		if !out.Changed {
			continue
		}
		if out.Status == st.Status && out.Detail == st.Detail {
			continue
		}
		if err := s.persistStepUpdate(ctx, "system", run.ID, st.Key, st.Status, out.Status, out.Detail, false, false); err != nil {
			return nil, err
		}
		nowMs := s.now().UTC().UnixMilli()
		run.Steps[i].Status = out.Status
		run.Steps[i].Detail = out.Detail
		run.Steps[i].UpdatedAt = &nowMs
		anyChanged = true
	}

	completed, err := s.maybeCompleteRun(ctx, actorID, run)
	if err != nil {
		return nil, err
	}
	refreshed, err := s.loadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if dc.run.HandoverID != "" {
		refreshed.HandoverID = dc.run.HandoverID
		refreshed.HandoverItemID = dc.run.HandoverItemID
	}
	if anyChanged {
		s.appendHubChecklistEventBestEffort(ctx, EventChecklistStepUpdated, refreshed)
	}
	if completed {
		s.appendHubChecklistEventBestEffort(ctx, EventChecklistCompleted, refreshed)
	}
	return refreshed, nil
}

// RunAllOpenDetectors runs auto-detectors across every currently running checklist run.
func (s *Service) RunAllOpenDetectors(ctx context.Context) (int, error) {
	var ids []string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `SELECT id FROM checklist_run WHERE status = 'running' ORDER BY started_at ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				return serr
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	count := 0
	for _, id := range ids {
		if _, err := s.RunChecklistDetectors(ctx, id); err != nil {
			s.logger.Warn("checklist: sweep run failed", "run_id", id, "err", err)
			continue
		}
		count++
	}
	return count, nil
}

// UpdateChecklistStep updates one step's status (manual Mark done, Skip with required reason,
// Failed, Todo reopen, or Running re-check), records who marked it, writes `checklist.step_updated`,
// and automatically completes the run when all steps are done or skipped (WP-194).
func (s *Service) UpdateChecklistStep(ctx context.Context, in UpdateStepInput) (UpdateStepResult, error) {
	if isMobileOrH5Client(in.ClientKind) {
		return UpdateStepResult{}, newError(ErrDesktopRequired, "updating a checklist step requires a desktop client", nil)
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" && s.policy != nil {
		return UpdateStepResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if actor == "" {
		actor = "system"
	}

	run, err := s.loadRun(ctx, in.RunID)
	if err != nil {
		return UpdateStepResult{}, err
	}
	if err := s.authorizeUpdateStep(ctx, actor, run); err != nil {
		return UpdateStepResult{}, err
	}
	if run.Status == RunCancelled {
		return UpdateStepResult{}, newError(ErrAlreadyCompleted, "checklist run is cancelled", nil)
	}

	idx := -1
	if strings.TrimSpace(in.StepKey) != "" {
		for i, st := range run.Steps {
			if st.Key == strings.TrimSpace(in.StepKey) {
				idx = i
				break
			}
		}
	} else if int(in.Index) >= 0 && int(in.Index) < len(run.Steps) {
		idx = int(in.Index)
	}
	if idx < 0 {
		return UpdateStepResult{}, newError(ErrNotFound, fmt.Sprintf("checklist step index %d not found in run %s", in.Index, run.ID), nil)
	}
	st := run.Steps[idx]

	// Running status triggers live auto-detector re-check over Connect RPC!
	if in.Status == StepRunning {
		updatedRun, rerr := s.RunChecklistDetectorsAs(ctx, actor, in.ClientKind, run.ID)
		if rerr != nil {
			return UpdateStepResult{}, rerr
		}
		return UpdateStepResult{
			Step:      updatedRun.Steps[idx],
			RunStatus: updatedRun.Status,
		}, nil
	}

	detail := strings.TrimSpace(in.Detail)
	isManualConfirm := false
	isOverride := false

	switch in.Status {
	case StepSkipped:
		if detail == "" {
			return UpdateStepResult{}, newFieldError(ErrInvalidArgument, "detail reason is required when skipping a checklist step", FieldError{
				Field:   "detail",
				Reason:  "required",
				Message: "skip reason is required",
			})
		}
		if st.Required && !st.Skippable {
			if err := s.authorizeSuperAdmin(ctx, actor); err != nil {
				return UpdateStepResult{}, err
			}
		}

	case StepDone:
		if !st.AutoDetected {
			isManualConfirm = true
			actorLabel := s.lookupMemberDisplayName(ctx, actor)
			if detail == "" {
				detail = fmt.Sprintf("Marked done by %s (%s)", actorLabel, actor)
			} else {
				detail = fmt.Sprintf("%s [marked done by %s (%s)]", detail, actorLabel, actor)
			}
		} else {
			if detail == "" {
				return UpdateStepResult{}, newFieldError(ErrInvalidArgument, "manual override of an auto-detected step requires a reason in detail", FieldError{
					Field:   "detail",
					Reason:  "required",
					Message: "reason is required to override an auto-detected step",
				})
			}
			isOverride = true
			actorLabel := s.lookupMemberDisplayName(ctx, actor)
			detail = fmt.Sprintf("%s [override by %s (%s)]", detail, actorLabel, actor)
		}

	case StepFailed, StepTodo:
		// Valid state transitions.

	default:
		return UpdateStepResult{}, newFieldError(ErrInvalidArgument, fmt.Sprintf("unsupported step status %q", in.Status), FieldError{
			Field:   "status",
			Reason:  "invalid_enum",
			Message: "status must be done, skipped, failed, todo, or running",
		})
	}

	if err := s.persistStepUpdate(ctx, actor, run.ID, st.Key, st.Status, in.Status, detail, isManualConfirm, isOverride); err != nil {
		return UpdateStepResult{}, err
	}

	// Re-run detectors when updating steps in remove_release_manager (so handover_item_resolved
	// auto-closes once all preceding steps finish) or re-evaluate completion.
	refreshed, err := s.loadRun(ctx, run.ID)
	if err != nil {
		return UpdateStepResult{}, err
	}
	if refreshed.Kind == KindRemoveReleaseManager && refreshed.Status == RunRunning {
		if afterDetect, derr := s.RunChecklistDetectorsAs(ctx, actor, in.ClientKind, run.ID); derr == nil {
			refreshed = afterDetect
		}
	} else {
		completed, cerr := s.maybeCompleteRun(ctx, actor, refreshed)
		if cerr != nil {
			return UpdateStepResult{}, cerr
		}
		if refreshed, err = s.loadRun(ctx, run.ID); err != nil {
			return UpdateStepResult{}, err
		}
		if completed {
			s.appendHubChecklistEventBestEffort(ctx, EventChecklistCompleted, refreshed)
		}
	}
	s.appendHubChecklistEventBestEffort(ctx, EventChecklistStepUpdated, refreshed)

	return UpdateStepResult{
		Step:      refreshed.Steps[idx],
		RunStatus: refreshed.Status,
	}, nil
}

// CancelChecklist cancels an open checklist run while keeping already-done steps done (WP-194).
func (s *Service) CancelChecklist(ctx context.Context, in CancelInput) (*Run, error) {
	if isMobileOrH5Client(in.ClientKind) {
		return nil, newError(ErrDesktopRequired, "cancelling a checklist requires a desktop client", nil)
	}
	run, err := s.loadRun(ctx, in.RunID)
	if err != nil {
		return nil, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}
	if actor != run.StartedBy {
		if err := s.authorizeAdmin(ctx, actor); err != nil {
			return nil, err
		}
	}
	if run.Status == RunDone || run.Status == RunCancelled {
		return run, nil
	}
	nowMs := s.now().UTC().UnixMilli()
	auditDetails := map[string]any{
		"run_id":  run.ID,
		"kind":    string(run.Kind),
		"subject": run.Subject,
		"reason":  strings.TrimSpace(in.Reason),
	}
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE checklist_run SET status = 'cancelled', ended_at = ? WHERE id = ?`,
			nowMs, run.ID,
		); uerr != nil {
			return fmt.Errorf("checklist: cancel run %s: %w", run.ID, uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actor,
			Action:  AuditChecklistCancelled,
			Target:  run.ID,
			Details: auditDetails,
		})
	})
	if err != nil {
		return nil, err
	}
	s.recordNonTxAuditFallback(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditChecklistCancelled,
		Target:  run.ID,
		Details: auditDetails,
	})
	cancelled, err := s.loadRun(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	s.appendHubChecklistEventBestEffort(ctx, EventChecklistCancelled, cancelled)
	return cancelled, nil
}

// ---------- WP-183 handover.DevinfoRecipientPort adapter ----------

// HandoverDevinfoAdapter bridges WP-183 handover.Service onto WP-194 checklist.Service.
type HandoverDevinfoAdapter struct {
	svc     *Service
	devinfo DevinfoInspector
}

var _ handover.DevinfoRecipientPort = (*HandoverDevinfoAdapter)(nil)

// NewHandoverDevinfoAdapter creates a handover.DevinfoRecipientPort backed by checklist.Service.
func NewHandoverDevinfoAdapter(svc *Service, devinfoInspector DevinfoInspector) *HandoverDevinfoAdapter {
	return &HandoverDevinfoAdapter{
		svc:     svc,
		devinfo: devinfoInspector,
	}
}

func (a *HandoverDevinfoAdapter) FindRecipientsForMember(ctx context.Context, memberID, githubLogin string) ([]handover.DevinfoRecipient, error) {
	if a.devinfo == nil {
		return nil, nil
	}
	entry, found, err := a.devinfo.HasRecipient(ctx, memberID, githubLogin)
	if err != nil || !found {
		return nil, err
	}
	return []handover.DevinfoRecipient{{
		Name:   entry.Name,
		Age:    entry.Age,
		Role:   entry.Role,
		Member: entry.Member,
	}}, nil
}

func (a *HandoverDevinfoAdapter) StartOrLinkRemovalWizard(ctx context.Context, actorID, memberID, _, _ string) (string, error) {
	if a.svc == nil {
		return "", nil
	}
	run, err := a.svc.StartChecklist(ctx, StartInput{
		ActorID:    actorID,
		ClientKind: identity.ClientKindMacOS,
		Kind:       KindRemoveReleaseManager,
		Subject:    memberID,
	})
	if err != nil {
		return "", err
	}
	return run.ID, nil
}

func (a *HandoverDevinfoAdapter) IsRemovalCompleted(ctx context.Context, memberID, _ string) (bool, error) {
	if a.svc == nil {
		return false, nil
	}
	var doneCount int
	err := a.svc.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM checklist_run
			 WHERE kind = 'remove_release_manager' AND subject = ? AND status = 'done'`,
			memberID,
		).Scan(&doneCount)
	})
	if err != nil {
		return false, err
	}
	if doneCount > 0 {
		return true, nil
	}
	if a.devinfo != nil {
		_, found, err := a.devinfo.HasRecipient(ctx, memberID, "")
		if err != nil {
			return false, err
		}
		return !found, nil
	}
	return false, nil
}

// ---------- Internal persistence, hydration, and RBAC helpers ----------

func (s *Service) loadRun(ctx context.Context, runID string) (*Run, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, newError(ErrInvalidArgument, "run_id is required", nil)
	}
	var run Run
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			kindStr   string
			statusStr string
			endedAt   sql.NullInt64
		)
		qerr := r.QueryRowContext(ctx, `
			SELECT cr.id, cr.kind, cr.subject, cr.started_by, COALESCE(m.name, ''),
			       cr.started_at, cr.status, cr.ended_at
			  FROM checklist_run cr
			  LEFT JOIN member m ON m.id = cr.started_by
			 WHERE cr.id = ?`, runID).Scan(
			&run.ID, &kindStr, &run.Subject, &run.StartedBy, &run.StartedByName,
			&run.StartedAt, &statusStr, &endedAt,
		)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("checklist run %q not found", runID), qerr)
		}
		if qerr != nil {
			return qerr
		}
		run.Kind = Kind(kindStr)
		run.Status = RunStatus(statusStr)
		if endedAt.Valid {
			v := endedAt.Int64
			run.EndedAt = &v
		}

		rows, serr := r.QueryContext(ctx, `
			SELECT run_id, idx, key, status, COALESCE(detail, ''), updated_at
			  FROM checklist_step
			 WHERE run_id = ?
			 ORDER BY idx ASC`, runID)
		if serr != nil {
			return serr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				st        Step
				stStatus  string
				updatedAt sql.NullInt64
			)
			if err := rows.Scan(&st.RunID, &st.Index, &st.Key, &stStatus, &st.Detail, &updatedAt); err != nil {
				return err
			}
			st.Status = StepStatus(stStatus)
			if updatedAt.Valid {
				v := updatedAt.Int64
				st.UpdatedAt = &v
			}
			run.Steps = append(run.Steps, st)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	s.hydrateRunDefinitions(ctx, &run)
	return &run, nil
}

func (s *Service) hydrateRunDefinitions(ctx context.Context, run *Run) {
	def, ok := s.defs[run.Kind]
	if !ok {
		return
	}
	byKey := make(map[string]StepDefinition, len(def.Steps))
	for _, sd := range def.Steps {
		byKey[sd.Key] = sd
	}
	vars := s.buildPlaceholderVars(ctx, run)

	for i := range run.Steps {
		st := &run.Steps[i]
		sd, exists := byKey[st.Key]
		if !exists {
			continue
		}
		st.TitleEN = RenderPlaceholders(sd.TitleEN, vars)
		st.TitleZH = RenderPlaceholders(sd.TitleZH, vars)
		st.WhatItDoesEN = RenderPlaceholders(sd.WhatItDoesEN, vars)
		st.WhatItDoesZH = RenderPlaceholders(sd.WhatItDoesZH, vars)
		st.DescriptionKey = "devsign.step." + sd.Key + ".description"
		st.Actor = sd.Actor
		st.Detector = sd.Detector
		st.AutoDetected = sd.AutoDetected()
		st.Required = sd.Required
		st.Skippable = sd.Skippable
		st.Command = RenderPlaceholders(sd.Command, vars)
		if len(sd.Links) > 0 {
			st.Links = make([]LinkDefinition, 0, len(sd.Links))
			for _, l := range sd.Links {
				st.Links = append(st.Links, LinkDefinition{
					TitleKey: l.TitleKey,
					URL:      RenderPlaceholders(l.URL, vars),
				})
			}
		}
	}
}

func (s *Service) buildPlaceholderVars(ctx context.Context, run *Run) map[string]string {
	vars := map[string]string{
		"owner_id": run.StartedBy,
	}
	switch run.Kind {
	case KindAddApp:
		vars["app_key"] = run.Subject
		vars["display_en"] = run.Subject
		vars["display_zh"] = run.Subject
		vars["platforms"] = "ios,macos,android,windows"
		vars["match_type"] = "appstore"
	case KindAddReleaseManager, KindRemoveReleaseManager:
		vars["member_id"] = run.Subject
		name, _, login := s.lookupMemberProfile(ctx, run.Subject)
		if name != "" {
			vars["member_name"] = name
		} else {
			vars["member_name"] = run.Subject
		}
		if login != "" {
			vars["login"] = login
		} else {
			vars["login"] = run.Subject
		}
	}
	if s.devAccounts != nil {
		if enabled, mirror, err := s.devAccounts.IsTeamMirrorEnabled(ctx); err == nil && enabled {
			vars["org"] = mirror.Org
			vars["team"] = mirror.Team
		}
	}
	return vars
}

func applyExtraPlaceholders(run *Run, extra map[string]string) {
	if run == nil || len(extra) == 0 {
		return
	}
	for i := range run.Steps {
		run.Steps[i].Command = RenderPlaceholders(run.Steps[i].Command, extra)
		run.Steps[i].WhatItDoesEN = RenderPlaceholders(run.Steps[i].WhatItDoesEN, extra)
		run.Steps[i].WhatItDoesZH = RenderPlaceholders(run.Steps[i].WhatItDoesZH, extra)
		for j := range run.Steps[i].Links {
			run.Steps[i].Links[j].URL = RenderPlaceholders(run.Steps[i].Links[j].URL, extra)
		}
	}
}

func (s *Service) buildDetectContext(ctx context.Context, actorID string, clientKind identity.ClientKind, run *Run) *detectContext {
	dc := &detectContext{
		run:             run,
		actorID:         actorID,
		clientKind:      clientKind,
		windowsProvider: s.readWindowsProvider(ctx),
		playInternalOn:  s.readPlayInternalEnabled(ctx),
	}
	if run.Kind == KindAddApp && s.devinfo != nil {
		if reg, sha, found, err := s.devinfo.ReadAppRegistry(ctx, run.Subject); err == nil {
			dc.appReg = reg
			dc.appRegCommit = sha
			dc.appRegFound = found
		}
	}
	if run.Kind == KindAddReleaseManager || run.Kind == KindRemoveReleaseManager {
		dc.memberName, dc.memberEmail, dc.memberGitHubLogin = s.lookupMemberProfile(ctx, run.Subject)
	}
	return dc
}

func (s *Service) persistStepUpdate(
	ctx context.Context,
	actor, runID, stepKey string,
	oldStatus, newStatus StepStatus,
	detail string,
	manualConfirm, override bool,
) error {
	nowMs := s.now().UTC().UnixMilli()
	auditDetails := map[string]any{
		"run_id":         runID,
		"step_key":       stepKey,
		"old_status":     string(oldStatus),
		"new_status":     string(newStatus),
		"detail":         detail,
		"manual_confirm": manualConfirm,
		"override":       override,
	}
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE checklist_step
			   SET status = ?, detail = ?, updated_at = ?
			 WHERE run_id = ? AND key = ?`,
			string(newStatus), detail, nowMs, runID, stepKey,
		); uerr != nil {
			return fmt.Errorf("checklist: update step %s/%s: %w", runID, stepKey, uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actor,
			Action:  AuditChecklistStepUpdated,
			Target:  runID,
			Details: auditDetails,
		})
	})
	if err != nil {
		return err
	}
	s.recordNonTxAuditFallback(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditChecklistStepUpdated,
		Target:  runID,
		Details: auditDetails,
	})
	return nil
}

func (s *Service) maybeCompleteRun(ctx context.Context, actor string, run *Run) (bool, error) {
	if run == nil || run.Status != RunRunning || len(run.Steps) == 0 {
		return false, nil
	}
	for _, st := range run.Steps {
		if st.Status != StepDone && st.Status != StepSkipped {
			return false, nil
		}
	}
	nowMs := s.now().UTC().UnixMilli()
	auditDetails := map[string]any{
		"run_id":     run.ID,
		"kind":       string(run.Kind),
		"subject":    run.Subject,
		"step_count": len(run.Steps),
	}
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE checklist_run SET status = 'done', ended_at = ? WHERE id = ? AND status = 'running'`,
			nowMs, run.ID,
		); uerr != nil {
			return fmt.Errorf("checklist: complete run %s: %w", run.ID, uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actor,
			Action:  AuditChecklistCompleted,
			Target:  run.ID,
			Details: auditDetails,
		})
	})
	if err != nil {
		return false, err
	}
	s.recordNonTxAuditFallback(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditChecklistCompleted,
		Target:  run.ID,
		Details: auditDetails,
	})
	run.Status = RunDone
	run.EndedAt = &nowMs
	return true, nil
}

func allPrecedingStepsComplete(steps []Step) bool {
	for _, st := range steps {
		if st.Status != StepDone && st.Status != StepSkipped {
			return false
		}
	}
	return true
}

func (s *Service) findOpenRunID(ctx context.Context, kind Kind, subject string) (string, error) {
	var id string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `
			SELECT id FROM checklist_run
			 WHERE kind = ? AND subject = ? AND status = 'running'
			 ORDER BY started_at DESC LIMIT 1`,
			string(kind), subject,
		).Scan(&id)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		return qerr
	})
	return id, err
}

func normalizeSubject(kind Kind, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", newFieldError(ErrInvalidArgument, "checklist subject is required", FieldError{
			Field:   "subject",
			Reason:  "required",
			Message: "subject is required",
		})
	}
	switch kind {
	case KindAddApp:
		s = strings.TrimPrefix(s, "app:")
		if !reAppKey.MatchString(s) {
			return "", newFieldError(ErrInvalidArgument, fmt.Sprintf("invalid app key %q", s), FieldError{
				Field:   "subject",
				Reason:  "invalid_format",
				Message: "app key must match ^[a-z][a-z0-9-]{1,30}$",
			})
		}
		return s, nil
	case KindAddReleaseManager, KindRemoveReleaseManager:
		s = strings.TrimPrefix(s, "member:")
		return s, nil
	default:
		return s, nil
	}
}

func (s *Service) lookupMemberProfile(ctx context.Context, memberID string) (name, email, ghLogin string) {
	if s.store == nil || strings.TrimSpace(memberID) == "" {
		return "", "", ""
	}
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT COALESCE(name, ''), COALESCE(git_email, ''), COALESCE(github_login, '')
			  FROM member WHERE id = ?`, memberID,
		).Scan(&name, &email, &ghLogin)
	})
	return strings.TrimSpace(name), strings.TrimSpace(email), strings.TrimSpace(ghLogin)
}

func (s *Service) lookupMemberDisplayName(ctx context.Context, memberID string) string {
	name, _, _ := s.lookupMemberProfile(ctx, memberID)
	if name != "" {
		return name
	}
	return memberID
}

// ---------- RBAC via *policy.Engine ----------

func (s *Service) authorizeStart(ctx context.Context, actorID string, kind Kind) error {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		if s.policy == nil {
			return nil
		}
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.policy == nil {
		return nil
	}
	if kind == KindAddApp {
		if s.actorCanStartAddApp(ctx, actorID) {
			return nil
		}
		return &Error{
			Sentinel: ErrPermissionDenied,
			Code:     connect.CodePermissionDenied,
			Reason:   ReasonRole,
			Message:  "starting Add a new app requires lead, release_manager, admin, or super_admin",
		}
	}
	if s.policyAllow(ctx, actorID, "role.grant_lead") || s.policyAllow(ctx, actorID, "people.manage") {
		return nil
	}
	return &Error{
		Sentinel: ErrPermissionDenied,
		Code:     connect.CodePermissionDenied,
		Reason:   ReasonRole,
		Message:  "starting release manager checklists requires admin or super_admin",
	}
}

func (s *Service) authorizeSigningScreen(ctx context.Context, actorID string) error {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		if s.policy == nil {
			return nil
		}
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.policy == nil {
		return nil
	}
	if s.policyAllow(ctx, actorID, "devinfo.screen") {
		return nil
	}
	return &Error{
		Sentinel: ErrPermissionDenied,
		Code:     connect.CodePermissionDenied,
		Reason:   ReasonRole,
		Message:  "viewing checklists requires release_manager, admin, or super_admin",
	}
}

func (s *Service) authorizeViewRun(ctx context.Context, actorID string, run *Run) error {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		if s.policy == nil {
			return nil
		}
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.policy == nil {
		return nil
	}
	if actorID == run.StartedBy {
		return nil
	}
	if (run.Kind == KindAddReleaseManager || run.Kind == KindRemoveReleaseManager) && actorID == run.Subject {
		return nil
	}
	if s.policyAllow(ctx, actorID, "devinfo.screen") {
		return nil
	}
	return &Error{
		Sentinel: ErrPermissionDenied,
		Code:     connect.CodePermissionDenied,
		Reason:   ReasonRole,
		Message:  "caller is not permitted to view this checklist run",
	}
}

func (s *Service) authorizeUpdateStep(ctx context.Context, actorID string, run *Run) error {
	if s.policy == nil {
		return nil
	}
	if actorID == run.StartedBy {
		return nil
	}
	if run.Kind == KindAddReleaseManager && actorID == run.Subject {
		return nil
	}
	if s.policyAllow(ctx, actorID, "devinfo.accounts") {
		return nil
	}
	return &Error{
		Sentinel: ErrPermissionDenied,
		Code:     connect.CodePermissionDenied,
		Reason:   ReasonRole,
		Message:  "caller is not permitted to update steps on this checklist run",
	}
}

func (s *Service) authorizeAdmin(ctx context.Context, actorID string) error {
	if s.policy == nil {
		return nil
	}
	if s.policyAllow(ctx, actorID, "people.manage") {
		return nil
	}
	return &Error{
		Sentinel: ErrPermissionDenied,
		Code:     connect.CodePermissionDenied,
		Reason:   ReasonRole,
		Message:  "action requires admin or super_admin",
	}
}

func (s *Service) authorizeSuperAdmin(ctx context.Context, actorID string) error {
	if s.policy == nil {
		return nil
	}
	if s.policyAllow(ctx, actorID, "devinfo.recipients") {
		return nil
	}
	return &Error{
		Sentinel: ErrSuperAdminOnly,
		Code:     connect.CodePermissionDenied,
		Reason:   ReasonSuperAdminOnly,
		Message:  "skipping a required checklist step requires super_admin",
	}
}

func (s *Service) policyAllow(ctx context.Context, actorID, action string) bool {
	dec := s.policy.Evaluate(ctx, policy.Request{
		ActorIDs: []string{actorID},
		Action:   action,
		Target:   policy.Target{Kind: "devinfo", Scope: "all"},
	})
	return dec.Effect == policy.EffectAllow
}

func (s *Service) actorCanStartAddApp(ctx context.Context, actorID string) bool {
	if s.policyAllow(ctx, actorID, "devinfo.screen") || s.policyAllow(ctx, actorID, "project.approve") {
		return true
	}
	actor, err := s.policy.LoadActor(ctx, actorID)
	if err != nil {
		return false
	}
	nowMs := s.now().UTC().UnixMilli()
	for _, g := range actor.Roles {
		if policy.IsExpiredGrant(g, nowMs) {
			continue
		}
		if projID, ok := strings.CutPrefix(g.Scope, "project:"); ok && projID != "" {
			if dec := s.policy.Can(ctx, []policy.Actor{actor}, "project.approve", policy.Target{
				ProjectID: projID,
				Scope:     g.Scope,
			}); dec.Allowed {
				return true
			}
		}
		if deptID, ok := strings.CutPrefix(g.Scope, "department:"); ok && deptID != "" {
			for _, projID := range actor.DeptProjectIDs[deptID] {
				if dec := s.policy.Can(ctx, []policy.Actor{actor}, "project.approve", policy.Target{
					ProjectID: projID,
					Scope:     "project:" + projID,
				}); dec.Allowed {
					return true
				}
			}
		}
	}
	return false
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if s.audit == nil {
		return nil
	}
	if txSink, ok := s.audit.(TxAuditSink); ok {
		return txSink.RecordTx(ctx, w, ev)
	}
	return nil
}

func (s *Service) recordNonTxAuditFallback(ctx context.Context, ev AuditEvent) {
	if s.audit == nil {
		return
	}
	if _, isTx := s.audit.(TxAuditSink); isTx {
		return
	}
	if err := s.audit.Record(ctx, ev); err != nil {
		s.logger.Warn("checklist: record audit failed", "action", ev.Action, "err", err)
	}
}

func (s *Service) appendHubChecklistEventBestEffort(ctx context.Context, eventType string, run *Run) {
	if s.store == nil || run == nil {
		return
	}
	raw, err := protojson.Marshal(&v1.ChecklistPayload{
		Run: RunToProto(run),
	})
	if err != nil {
		s.logger.Warn("checklist: marshal hub event failed", "event", eventType, "err", err)
		return
	}
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, aerr := w.AppendEvent(ctx, "hub", eventType, raw)
		return aerr
	}); err != nil {
		s.logger.Warn("checklist: append hub event failed", "event", eventType, "err", err)
	}
}
