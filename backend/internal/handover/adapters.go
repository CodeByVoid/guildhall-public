package handover

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"go.yaml.in/yaml/v3"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// ---------- PolicyAuthorizer adapter ----------

// NewPolicyAuthorizer adapts *policy.Engine onto PolicyAuthorizer without querying `role_grant`
// directly from internal/handover (AGENTS.md §4).
func NewPolicyAuthorizer(eng *policy.Engine) PolicyAuthorizer {
	if eng == nil {
		return nil
	}
	return policyAuthorizer{eng: eng}
}

type policyAuthorizer struct {
	eng *policy.Engine
}

func (p policyAuthorizer) LoadActor(ctx context.Context, memberID string) (policy.Actor, error) {
	return p.eng.LoadActor(ctx, memberID)
}

func (p policyAuthorizer) Allow(ctx context.Context, memberID, permission, scope string) (bool, error) {
	return p.eng.Allow(ctx, memberID, permission, scope)
}

func (p policyAuthorizer) OnDutyEligible(ctx context.Context, memberID string) (bool, error) {
	actor, err := p.eng.LoadActor(ctx, memberID)
	if err != nil {
		return false, err
	}
	return p.eng.OnDutyEligible(actor), nil
}

func (p policyAuthorizer) ListActiveAdminIDs(ctx context.Context) ([]string, error) {
	return p.eng.ListEligibleSecondPersonIDs(ctx, policy.TwoPersonDeleteOrganization, "")
}

// ---------- AuditSink adapter ----------

// NewAuditLogSink adapts *audit.Log onto TxAuditSink.
func NewAuditLogSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogSink{log: log}
}

type auditLogSink struct {
	log *audit.Log
}

func (a auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

func (a auditLogSink) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// ---------- AlertRaiser adapter (strictly routed through internal/alerts) ----------

// NewAlertsServiceRaiser adapts *alerts.Service onto AlertRaiser.
func NewAlertsServiceRaiser(svc *alerts.Service) AlertRaiser {
	if svc == nil {
		return nil
	}
	return alertsServiceRaiser{svc: svc}
}

type alertsServiceRaiser struct {
	svc *alerts.Service
}

func (a alertsServiceRaiser) Raise(ctx context.Context, in AlertInput) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind:       in.Kind,
		Severity:   in.Severity,
		Source:     in.Source,
		SubjectRef: in.SubjectRef,
		TitleKey:   in.TitleKey,
		DedupeKey:  in.DedupeKey,
		Detail:     in.Detail,
	})
	return err
}

func (a alertsServiceRaiser) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := a.svc.Clear(ctx, dedupeKey)
	return err
}

// ---------- LockPort adapter (*locks.Manager) ----------

// NewLocksManagerAdapter adapts *locks.Manager onto LockPort so handover close releases both live
// and expired locks cleanly while synchronizing in-memory monotonic leases and waiters.
func NewLocksManagerAdapter(mgr *locks.Manager) LockPort {
	if mgr == nil {
		return nil
	}
	return locksManagerAdapter{mgr: mgr}
}

type locksManagerAdapter struct {
	mgr *locks.Manager
}

func (a locksManagerAdapter) ReleaseLock(ctx context.Context, actorID, resource string) error {
	held, err := a.mgr.List(ctx)
	if err != nil {
		return fmt.Errorf("handover: list locks: %w", err)
	}
	for _, lk := range held {
		if lk.Resource != resource {
			continue
		}
		if lk.Expired {
			err := a.mgr.ReleaseExpired(ctx, actorID, resource, lk.FencingToken)
			if errors.Is(err, locks.ErrNotFound) {
				return nil
			}
			return err
		}
		err := a.mgr.Release(ctx, resource, lk.FencingToken)
		if errors.Is(err, locks.ErrStaleFencingToken) {
			// Lease may have just expired; retry ReleaseExpired with the same token.
			if rerr := a.mgr.ReleaseExpired(ctx, actorID, resource, lk.FencingToken); rerr == nil || errors.Is(rerr, locks.ErrNotFound) {
				return nil
			}
		}
		return err
	}
	// Lock is already released.
	return nil
}

func (a locksManagerAdapter) IsLockReleased(ctx context.Context, resource string) (bool, error) {
	held, err := a.mgr.List(ctx)
	if err != nil {
		return false, err
	}
	for _, lk := range held {
		if lk.Resource == resource && !lk.Expired {
			return false, nil
		}
	}
	return true, nil
}

// ---------- BuildNodePort adapter (*nodes.Manager) ----------

// NewNodesManagerAdapter adapts *nodes.Manager onto BuildNodePort.
func NewNodesManagerAdapter(mgr *nodes.Manager) BuildNodePort {
	if mgr == nil {
		return nil
	}
	return nodesManagerAdapter{mgr: mgr}
}

type nodesManagerAdapter struct {
	mgr *nodes.Manager
}

func (a nodesManagerAdapter) RevokeNode(ctx context.Context, actorID, nodeID, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = "revoked via handover"
	}
	_, err := a.mgr.RevokeBuildNode(ctx, actorID, &v1.RevokeBuildNodeRequest{
		Id:     nodeID,
		Reason: reason,
	})
	return err
}

// ---------- TwoPersonPort adapter (*twoperson.Manager) ----------

// NewTwoPersonManagerAdapter adapts *twoperson.Manager onto TwoPersonPort.
func NewTwoPersonManagerAdapter(mgr *twoperson.Manager) TwoPersonPort {
	if mgr == nil {
		return nil
	}
	return twoPersonManagerAdapter{mgr: mgr}
}

type twoPersonManagerAdapter struct {
	mgr *twoperson.Manager
}

func (a twoPersonManagerAdapter) CancelTwoPerson(ctx context.Context, requestID, actorID, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = "cancelled via handover"
	}
	_, err := a.mgr.Cancel(ctx, twoperson.CancelInput{
		RequestID: requestID,
		ActorID:   actorID,
		Reason:    reason,
	})
	if errors.Is(err, twoperson.ErrNotPending) || errors.Is(err, twoperson.ErrNotFound) {
		return nil
	}
	return err
}

// ---------- ProviderLoginPort adapter (*providers.Service) ----------

// NewProvidersServiceAdapter adapts *providers.Service onto ProviderLoginPort.
// ListProviderLogins returns nil so handover's built-in SQLite audit discovery remains authoritative;
// StartReassignLogin delegates to providers.Service.StartProviderLogin as the target member.
func NewProvidersServiceAdapter(svc *providers.Service) ProviderLoginPort {
	if svc == nil {
		return nil
	}
	return providersServiceAdapter{svc: svc}
}

type providersServiceAdapter struct {
	svc *providers.Service
}

func (a providersServiceAdapter) ListProviderLogins(context.Context, string) ([]ProviderLoginInfo, error) {
	return nil, nil
}

func (a providersServiceAdapter) StartReassignLogin(ctx context.Context, _, toMemberID, accountID string) error {
	_, err := a.svc.StartProviderLogin(ctx, toMemberID, accountID)
	return err
}

// ---------- DevinfoRecipientPort adapter (keys/recipients.yaml + checklist_run) ----------

// FileDevinfoRecipients reads `<repoDir>/keys/recipients.yaml` and links/verifies WP-194
// `remove_release_manager` runs in SQLite table `checklist_run` (Master Plan Part 22.18).
type FileDevinfoRecipients struct {
	repoDir string
	store   *store.Store
	now     func() time.Time
}

// NewFileDevinfoRecipients constructs a DevinfoRecipientPort backed by a local devinfo mirror
// directory and the hub SQLite store (for `checklist_run` linkage).
func NewFileDevinfoRecipients(repoDir string, st *store.Store, now func() time.Time) *FileDevinfoRecipients {
	if now == nil {
		now = time.Now
	}
	return &FileDevinfoRecipients{
		repoDir: strings.TrimSpace(repoDir),
		store:   st,
		now:     now,
	}
}

// FindRecipientsForMember parses `<repoDir>/keys/recipients.yaml` and returns any recipient entries
// belonging to memberID (matching `member`, `holder`, or `name == "rm-"+githubLogin` / `"rm-"+memberID`).
func (d *FileDevinfoRecipients) FindRecipientsForMember(_ context.Context, memberID, githubLogin string) ([]DevinfoRecipient, error) {
	if d.repoDir == "" {
		return nil, nil
	}
	path := filepath.Join(d.repoDir, "keys", "recipients.yaml")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("handover: read devinfo recipients %s: %w", path, err)
	}
	var reg devinfo.RecipientsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("handover: parse devinfo recipients %s: %w", path, err)
	}

	var out []DevinfoRecipient
	for _, r := range reg.Recipients {
		if matchesRecipientMember(r, memberID, githubLogin) {
			out = append(out, DevinfoRecipient{
				Name:   r.Name,
				Age:    r.Age,
				Role:   r.Role,
				Member: r.Member,
			})
		}
	}
	return out, nil
}

// StartOrLinkRemovalWizard finds an existing `remove_release_manager` checklist_run for memberID or
// creates a new running checklist_run (with the 6 canonical Part 22.18 steps) in SQLite.
func (d *FileDevinfoRecipients) StartOrLinkRemovalWizard(ctx context.Context, actorID, memberID, _, _ string) (string, error) {
	if d.store == nil {
		return "", nil
	}
	var runID string
	err := d.store.Tx(ctx, func(w *store.Writer) error {
		qerr := w.QueryRowContext(ctx, `
			SELECT id FROM checklist_run
			WHERE kind = 'remove_release_manager' AND subject = ? AND status IN ('running', 'done')
			ORDER BY started_at DESC LIMIT 1`, memberID).Scan(&runID)
		if qerr == nil {
			return nil
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("handover: query remove_release_manager checklist_run: %w", qerr)
		}

		runID = "chk_" + ulid.Make().String()
		nowMs := d.now().UTC().UnixMilli()
		if _, err := w.ExecContext(ctx, `
			INSERT INTO checklist_run (id, kind, subject, started_by, started_at, status)
			VALUES (?, 'remove_release_manager', ?, ?, ?, 'running')`,
			runID, memberID, actorID, nowMs); err != nil {
			return fmt.Errorf("handover: insert remove_release_manager checklist_run: %w", err)
		}

		// Seed the 6 canonical Part 22.18 offboarding steps so WP-194 can pick up the run directly.
		steps := []string{
			"revoke_role",
			"git_access_removed",
			"recipient_removed",
			"rotate_secrets",
			"account_roles_transferred",
			"audit_reviewed",
		}
		for i, key := range steps {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO checklist_step (run_id, idx, key, status, updated_at)
				VALUES (?, ?, ?, 'todo', ?)`,
				runID, i, key, nowMs); err != nil {
				return fmt.Errorf("handover: insert checklist_step %s: %w", key, err)
			}
		}
		return nil
	})
	return runID, err
}

// IsRemovalCompleted reports true if a `remove_release_manager` checklist_run for memberID is `done`
// OR if recipientRef is no longer present in `<repoDir>/keys/recipients.yaml`.
func (d *FileDevinfoRecipients) IsRemovalCompleted(ctx context.Context, memberID, recipientRef string) (bool, error) {
	if d.store != nil {
		var doneCount int
		err := d.store.Read(ctx, func(r *store.Reader) error {
			return r.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM checklist_run
				WHERE kind = 'remove_release_manager' AND subject = ? AND status = 'done'`,
				memberID).Scan(&doneCount)
		})
		if err != nil {
			return false, err
		}
		if doneCount > 0 {
			return true, nil
		}
	}
	if d.repoDir != "" && recipientRef != "" {
		path := filepath.Join(d.repoDir, "keys", "recipients.yaml")
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		var reg devinfo.RecipientsRegistry
		if err := yaml.Unmarshal(raw, &reg); err != nil {
			return false, err
		}
		for _, r := range reg.Recipients {
			if r.Name == recipientRef || r.Age == recipientRef {
				return false, nil
			}
		}
		return true, nil
	}
	return false, nil
}

func matchesRecipientMember(r devinfo.RecipientEntry, memberID, githubLogin string) bool {
	if r.Member != "" && (r.Member == memberID || (githubLogin != "" && strings.EqualFold(r.Member, githubLogin))) {
		return true
	}
	if r.Holder != "" && (r.Holder == memberID || (githubLogin != "" && strings.EqualFold(r.Holder, githubLogin))) {
		return true
	}
	if r.Name != "" {
		if r.Name == memberID || r.Name == "rm-"+memberID {
			return true
		}
		if githubLogin != "" && strings.EqualFold(r.Name, "rm-"+githubLogin) {
			return true
		}
	}
	return false
}
