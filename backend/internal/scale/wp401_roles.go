package scale

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// OperationalRole identifies a Phase 4 fine-grained delegated operational role (WP-401).
// Delegations layer cleanly atop the canonical V6 role hierarchy owned by internal/policy
// without modifying `role_grant` triggers or weakening any V6 hard invariant.
type OperationalRole string

const (
	OpRoleBuildOperator   OperationalRole = "build_operator"
	OpRoleSecurityAuditor OperationalRole = "security_auditor"
	OpRoleDeptAdmin       OperationalRole = "dept_admin"
)

// Valid reports whether r is a supported WP-401 operational role.
func (r OperationalRole) Valid() bool {
	switch r {
	case OpRoleBuildOperator, OpRoleSecurityAuditor, OpRoleDeptAdmin:
		return true
	default:
		return false
	}
}

// OperationalGrant records one delegated operational role assignment.
type OperationalGrant struct {
	ID        string
	MemberID  string
	Role      OperationalRole
	Scope     string // "all", "project:<id>", or "department:<id>" (required for dept_admin)
	GrantedBy string
	GrantedAt int64
	ExpiresAt *int64
	Reason    string
}

// IsExpired reports whether g has expired at nowMs.
func (g OperationalGrant) IsExpired(nowMs int64) bool {
	return g.ExpiresAt != nil && *g.ExpiresAt <= nowMs
}

// GrantOperationalRoleInput requests granting an operational role to a member.
type GrantOperationalRoleInput struct {
	ActorID        string
	Actor          *policy.Actor // optional in-memory actor when store is omitted
	TargetMemberID string
	Role           OperationalRole
	Scope          string
	ExpiresAt      *int64
	Reason         string
}

// RevokeOperationalRoleInput requests revoking an operational role grant.
type RevokeOperationalRoleInput struct {
	ActorID        string
	Actor          *policy.Actor // optional in-memory actor when store is omitted
	TargetMemberID string
	Role           OperationalRole
	Scope          string
	Reason         string
}

// OperationalAction catalogs fine-grained WP-401 operational actions.
const (
	ActionBuildQueuePause    = "build.queue.pause"
	ActionBuildQueueResume   = "build.queue.resume"
	ActionBuildNodeDrain     = "build.node.drain"
	ActionBuildNodeEnable    = "build.node.enable"
	ActionBuildHeavyRunNow   = "build.heavy.run_now"
	ActionBuildPoolRebalance = "build.pool.rebalance"

	ActionAuditRead       = "audit.read"
	ActionAuditVerify     = "audit.verify"
	ActionPolicyView      = "policy.view"
	ActionDiagnosticsView = "diagnostics.all"
	ActionDevinfoView     = "devinfo.screen"
	ActionQuotaView       = "quota.view"

	ActionDeptQuotaView    = "dept.quota.view"
	ActionDeptQuotaSet     = "dept.quota.set"
	ActionDeptMembersView  = "dept.members.view"
	ActionDeptBatchCreate  = "dept.batch.create"
	ActionDeptBatchApprove = "dept.batch.approve"
	ActionDeptBatchPause   = "dept.batch.pause"
)

// Operational action rules: maps each operational role to the exact actions it grants.
// Note: NO operational role ever grants private-thread access, audit mutation/deletion,
// two-person self-confirmation, owner transfer, super_admin grant, or storage credentials.
var opRolePermissions = map[OperationalRole]map[string]policy.Effect{
	OpRoleBuildOperator: {
		ActionBuildQueuePause:    policy.EffectAllow,
		ActionBuildQueueResume:   policy.EffectAllow,
		ActionBuildNodeDrain:     policy.EffectAllow,
		ActionBuildNodeEnable:    policy.EffectAllow,
		ActionBuildHeavyRunNow:   policy.EffectAllow,
		ActionBuildPoolRebalance: policy.EffectAllow,
		"heavy.run_now":          policy.EffectAllow,
		"hub.view":               policy.EffectReadOnly,
	},
	OpRoleSecurityAuditor: {
		ActionAuditRead:       policy.EffectAllow,
		ActionAuditVerify:     policy.EffectAllow,
		ActionPolicyView:      policy.EffectReadOnly,
		ActionDiagnosticsView: policy.EffectReadOnly,
		ActionDevinfoView:     policy.EffectReadOnly,
		ActionQuotaView:       policy.EffectReadOnly,
		ActionDeptQuotaView:   policy.EffectReadOnly,
		"hub.view":            policy.EffectReadOnly,
	},
	OpRoleDeptAdmin: {
		ActionDeptQuotaView:    policy.EffectAllow,
		ActionDeptQuotaSet:     policy.EffectAllow,
		ActionDeptMembersView:  policy.EffectAllow,
		ActionDeptBatchCreate:  policy.EffectAllow,
		ActionDeptBatchApprove: policy.EffectAllow,
		ActionDeptBatchPause:   policy.EffectAllow,
		ActionQuotaView:        policy.EffectAllow,
		"project.members":      policy.EffectAllow,
		"usage.project":        policy.EffectAllow,
		"dashboard.team":       policy.EffectAllow,
	},
}

// RoleSplitOptions configures RoleSplitEngine.
type RoleSplitOptions struct {
	Store  *store.Store
	Policy *policy.Engine
	Audit  *audit.Log
	Now    func() time.Time
}

// RoleSplitEngine evaluates Phase 4 operational role delegations layered cleanly atop
// *policy.Engine while unconditionally preserving every V6 hard invariant (owner protection,
// two-person confirmation rules, private-thread creator-only barrier, audit immutability,
// and Chairman-only Feishu red lines).
type RoleSplitEngine struct {
	store  *store.Store
	policy *policy.Engine
	audit  *audit.Log
	now    func() time.Time

	mu     sync.RWMutex
	mem    map[string][]OperationalGrant // fallback when store == nil
	schema bool
}

// NewRoleSplitEngine constructs a RoleSplitEngine wrapping pol.
func NewRoleSplitEngine(ctx context.Context, opts RoleSplitOptions) (*RoleSplitEngine, error) {
	if opts.Policy == nil {
		return nil, errors.New("scale: policy engine is required")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	e := &RoleSplitEngine{
		store:  opts.Store,
		policy: opts.Policy,
		audit:  opts.Audit,
		now:    nowFn,
		mem:    make(map[string][]OperationalGrant),
	}
	if opts.Store != nil {
		if err := e.ensureSchema(ctx); err != nil {
			return nil, err
		}
	}
	return e, nil
}

func (e *RoleSplitEngine) ensureSchema(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.schema || e.store == nil {
		return nil
	}
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS scale_operational_role (
				id TEXT PRIMARY KEY,
				member_id TEXT NOT NULL,
				op_role TEXT NOT NULL CHECK (op_role IN ('build_operator','security_auditor','dept_admin')),
				scope TEXT NOT NULL,
				granted_by TEXT NOT NULL,
				granted_at INTEGER NOT NULL,
				expires_at INTEGER,
				reason TEXT NOT NULL DEFAULT '',
				UNIQUE (member_id, op_role, scope)
			)`)
		if err != nil {
			return fmt.Errorf("scale: create scale_operational_role table: %w", err)
		}
		_, err = w.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS scale_operational_role_member
			ON scale_operational_role(member_id)`)
		return err
	})
	if err == nil {
		e.schema = true
	}
	return err
}

// Grant delegates an operational role (`build_operator`, `security_auditor`, or `dept_admin`) to
// TargetMemberID. Requires caller to hold `admin` or `super_admin` via policy.Engine, forbids
// self-grant, and restricts `dept_admin` strictly to `department:<id>` scopes.
func (e *RoleSplitEngine) Grant(ctx context.Context, in GrantOperationalRoleInput) (OperationalGrant, error) {
	if !in.Role.Valid() {
		return OperationalGrant{}, wrapWire(ErrInvalidArgument, fmt.Sprintf("unknown operational role %q", in.Role), nil)
	}
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" && in.Actor != nil {
		actorID = strings.TrimSpace(in.Actor.MemberID)
	}
	targetID := strings.TrimSpace(in.TargetMemberID)
	if actorID == "" || targetID == "" {
		return OperationalGrant{}, wrapWire(ErrInvalidArgument, "actor_id and target_member_id are required", nil)
	}
	if actorID == targetID {
		return OperationalGrant{}, wrapWire(ErrSelfGrant, "member cannot grant an operational role to themselves", nil)
	}

	scope, err := validateOperationalScope(in.Role, in.Scope)
	if err != nil {
		return OperationalGrant{}, err
	}

	// Verify caller holds admin/super_admin via policy.Engine (never reading role_grant directly).
	polReq := policy.Request{
		Action: "role.grant_lead",
		Target: policy.Target{
			Kind:           "member",
			TargetMemberID: targetID,
			Scope:          scope,
		},
	}
	if in.Actor != nil {
		polReq.Actors = []policy.Actor{*in.Actor}
	} else {
		polReq.ActorIDs = []string{actorID}
	}
	dec := e.policy.Evaluate(ctx, polReq)
	if !dec.Allowed {
		return OperationalGrant{}, dec.Err()
	}

	nowMs := e.now().UTC().UnixMilli()
	grant := OperationalGrant{
		ID:        "opr_" + ulid.Make().String(),
		MemberID:  targetID,
		Role:      in.Role,
		Scope:     scope,
		GrantedBy: actorID,
		GrantedAt: nowMs,
		ExpiresAt: in.ExpiresAt,
		Reason:    strings.TrimSpace(in.Reason),
	}

	if e.store == nil {
		e.mu.Lock()
		list := e.mem[targetID]
		replaced := false
		for i := range list {
			if list[i].Role == grant.Role && list[i].Scope == grant.Scope {
				list[i] = grant
				replaced = true
				break
			}
		}
		if !replaced {
			list = append(list, grant)
		}
		e.mem[targetID] = list
		e.mu.Unlock()
		return grant, nil
	}

	if err := e.store.Tx(ctx, func(w *store.Writer) error {
		var exp any
		if grant.ExpiresAt != nil {
			exp = *grant.ExpiresAt
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO scale_operational_role (id, member_id, op_role, scope, granted_by, granted_at, expires_at, reason)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(member_id, op_role, scope) DO UPDATE SET
				granted_by = excluded.granted_by,
				granted_at = excluded.granted_at,
				expires_at = excluded.expires_at,
				reason = excluded.reason`,
			grant.ID, grant.MemberID, string(grant.Role), grant.Scope,
			grant.GrantedBy, grant.GrantedAt, exp, grant.Reason,
		); err != nil {
			return fmt.Errorf("scale: persist operational role grant: %w", err)
		}
		if e.audit != nil {
			if _, err := e.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  actorID,
				Action: "role.operational_granted",
				Target: targetID,
				Details: map[string]any{
					"member_id": targetID,
					"op_role":   string(grant.Role),
					"scope":     grant.Scope,
					"reason":    grant.Reason,
				},
			}); err != nil {
				return fmt.Errorf("scale: audit operational role grant: %w", err)
			}
		}
		return nil
	}); err != nil {
		return OperationalGrant{}, err
	}
	return grant, nil
}

// Revoke removes a delegated operational role grant.
func (e *RoleSplitEngine) Revoke(ctx context.Context, in RevokeOperationalRoleInput) error {
	if !in.Role.Valid() {
		return wrapWire(ErrInvalidArgument, fmt.Sprintf("unknown operational role %q", in.Role), nil)
	}
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" && in.Actor != nil {
		actorID = strings.TrimSpace(in.Actor.MemberID)
	}
	targetID := strings.TrimSpace(in.TargetMemberID)
	if actorID == "" || targetID == "" {
		return wrapWire(ErrInvalidArgument, "actor_id and target_member_id are required", nil)
	}
	scope, err := validateOperationalScope(in.Role, in.Scope)
	if err != nil {
		return err
	}

	polReq := policy.Request{
		Action: "role.grant_lead",
		Target: policy.Target{Kind: "member", TargetMemberID: targetID, Scope: scope},
	}
	if in.Actor != nil {
		polReq.Actors = []policy.Actor{*in.Actor}
	} else {
		polReq.ActorIDs = []string{actorID}
	}
	dec := e.policy.Evaluate(ctx, polReq)
	if !dec.Allowed {
		return dec.Err()
	}

	if e.store == nil {
		e.mu.Lock()
		list := e.mem[targetID]
		filtered := list[:0]
		for _, g := range list {
			if g.Role == in.Role && g.Scope == scope {
				continue
			}
			filtered = append(filtered, g)
		}
		e.mem[targetID] = filtered
		e.mu.Unlock()
		return nil
	}

	return e.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`DELETE FROM scale_operational_role WHERE member_id = ? AND op_role = ? AND scope = ?`,
			targetID, string(in.Role), scope,
		); err != nil {
			return fmt.Errorf("scale: revoke operational role: %w", err)
		}
		if e.audit != nil {
			if _, err := e.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  actorID,
				Action: "role.operational_revoked",
				Target: targetID,
				Details: map[string]any{
					"member_id": targetID,
					"op_role":   string(in.Role),
					"scope":     scope,
					"reason":    strings.TrimSpace(in.Reason),
				},
			}); err != nil {
				return fmt.Errorf("scale: audit operational role revoke: %w", err)
			}
		}
		return nil
	})
}

// ListGrants returns all active (unexpired) operational role grants for memberID.
func (e *RoleSplitEngine) ListGrants(ctx context.Context, memberID string) ([]OperationalGrant, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return nil, nil
	}
	nowMs := e.now().UTC().UnixMilli()

	if e.store == nil {
		e.mu.RLock()
		defer e.mu.RUnlock()
		var out []OperationalGrant
		for _, g := range e.mem[memberID] {
			if !g.IsExpired(nowMs) {
				out = append(out, g)
			}
		}
		return out, nil
	}

	var out []OperationalGrant
	err := e.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, member_id, op_role, scope, granted_by, granted_at, expires_at, reason
			FROM scale_operational_role
			WHERE member_id = ?
			ORDER BY granted_at ASC, id ASC`, memberID)
		if err != nil {
			return fmt.Errorf("scale: list operational roles for %s: %w", memberID, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				g   OperationalGrant
				rol string
				exp sql.NullInt64
			)
			if err := rows.Scan(&g.ID, &g.MemberID, &rol, &g.Scope, &g.GrantedBy, &g.GrantedAt, &exp, &g.Reason); err != nil {
				return err
			}
			g.Role = OperationalRole(rol)
			if exp.Valid {
				v := exp.Int64
				g.ExpiresAt = &v
			}
			if !g.IsExpired(nowMs) {
				out = append(out, g)
			}
		}
		return rows.Err()
	})
	return out, err
}

// Evaluate checks authorization for req by first running V6 policy.Engine (preserving ALL V6 hard
// invariants: private-thread barrier, audit immutability, two-person self-confirm, owner
// protection, red lines, deactivated accounts, kill switch) and then evaluating delegated
// operational roles when base V6 roles did not already allow the operational action.
func (e *RoleSplitEngine) Evaluate(ctx context.Context, req policy.Request) policy.Decision {
	// Step 1: Always run V6 policy.Engine first so hard invariants & base roles take precedence.
	baseAction := mapOperationalToBaseAction(req.Action)
	baseReq := req
	baseReq.Action = baseAction
	baseDec := e.policy.Evaluate(ctx, baseReq)

	// Hard invariants & red lines & two-person requirements NEVER get bypassed by operational roles.
	if isHardInvariantOrGate(baseDec) {
		return baseDec
	}
	if baseDec.Allowed {
		return baseDec
	}

	// Step 2: Check operational role delegations for every actor in the request (most restrictive wins).
	actors, err := e.resolveActors(ctx, req)
	if err != nil || len(actors) == 0 {
		return baseDec
	}

	// Enforce red-line text check even for operational actions.
	if req.MessageText != "" || req.RedLineCategory != "" {
		rl := e.policy.ClassifyRedLine(req.MessageText, policy.WithProject(req.Target.ProjectID))
		if (rl.Matched || req.RedLineCategory != "") && !req.Target.RedLineApproved {
			cat := req.RedLineCategory
			if cat == "" {
				cat = rl.HighestCategory
			}
			return policy.Decision{
				Effect:          policy.EffectRequireApproval,
				Allowed:         false,
				Code:            policy.CodePermissionDenied,
				Reason:          policy.ReasonRedLine,
				Rule:            "scale:red_line",
				Message:         "red-line actions require Chairman approval in Feishu",
				RedLineCategory: cat,
				RedLineMatches:  rl.Matches,
				FeishuOnly:      true,
				ApproverRole:    policy.RoleExecutive,
			}
		}
	}

	nowMs := e.now().UTC().UnixMilli()
	var combined *policy.Decision
	for _, actor := range actors {
		if actor.EffectiveStatus() == policy.MemberStatusDeactivated {
			return policy.Decision{
				Effect:  policy.EffectDeny,
				Allowed: false,
				Code:    policy.CodePermissionDenied,
				Reason:  policy.ReasonMemberDeactivated,
				Rule:    "hard:member_deactivated",
				Message: "deactivated accounts cannot perform actions",
			}
		}
		if actor.EffectiveStatus() != policy.MemberStatusActive {
			return baseDec
		}

		// Re-check V6 private-thread barrier defensively.
		if req.Target.ThreadVisibility == "private" && actor.MemberID != req.Target.ThreadCreatorID {
			return policy.Decision{
				Effect:  policy.EffectDeny,
				Allowed: false,
				Code:    policy.CodePermissionDenied,
				Reason:  policy.ReasonPrivateThread,
				Rule:    "hard:private_thread",
				Message: "private threads are accessible only to their creator",
			}
		}

		grants, gErr := e.ListGrants(ctx, actor.MemberID)
		if gErr != nil {
			return baseDec
		}
		actorDec := evaluateOpGrants(actor, grants, req.Action, req.Target, nowMs, baseDec)
		if combined == nil {
			d := actorDec
			combined = &d
		} else if !actorDec.Allowed && combined.Allowed {
			d := actorDec
			combined = &d
		} else if actorDec.Effect == policy.EffectDeny {
			d := actorDec
			combined = &d
		}
	}
	if combined != nil {
		return *combined
	}
	return baseDec
}

// EffectiveOperationalMatrix evaluates every catalogued WP-401 action for actor against target,
// returning a map of action -> policy.Decision for RBAC matrix verification and UI inspection.
func (e *RoleSplitEngine) EffectiveOperationalMatrix(
	ctx context.Context,
	actor policy.Actor,
	target policy.Target,
) map[string]policy.Decision {
	actions := []string{
		ActionBuildQueuePause,
		ActionBuildQueueResume,
		ActionBuildNodeDrain,
		ActionBuildNodeEnable,
		ActionBuildHeavyRunNow,
		ActionBuildPoolRebalance,
		ActionAuditRead,
		ActionAuditVerify,
		ActionPolicyView,
		ActionDiagnosticsView,
		ActionDevinfoView,
		ActionQuotaView,
		ActionDeptQuotaView,
		ActionDeptQuotaSet,
		ActionDeptMembersView,
		ActionDeptBatchCreate,
		ActionDeptBatchApprove,
		ActionDeptBatchPause,
		"people.manage",
		"role.grant_admin",
		"role.grant_super_admin",
		"ownership.transfer",
		"storage.credentials",
		"killswitch.release_all",
		"private.read_others",
		"audit.disable",
		"audit.delete",
		"two_person.self_confirm",
	}
	out := make(map[string]policy.Decision, len(actions))
	for _, act := range actions {
		out[act] = e.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{actor},
			Action: act,
			Target: target,
		})
	}
	return out
}

func (e *RoleSplitEngine) resolveActors(ctx context.Context, req policy.Request) ([]policy.Actor, error) {
	if len(req.Actors) > 0 {
		return req.Actors, nil
	}
	out := make([]policy.Actor, 0, len(req.ActorIDs))
	for _, id := range req.ActorIDs {
		a, err := e.policy.LoadActor(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func evaluateOpGrants(
	actor policy.Actor,
	grants []OperationalGrant,
	action string,
	target policy.Target,
	nowMs int64,
	fallback policy.Decision,
) policy.Decision {
	act := strings.TrimSpace(action)
	var bestEffect policy.Effect
	var bestRole OperationalRole

	for _, g := range grants {
		if g.IsExpired(nowMs) {
			continue
		}
		if !opGrantCoversTarget(actor, g, target) {
			continue
		}
		perms, ok := opRolePermissions[g.Role]
		if !ok {
			continue
		}
		eff, ok := perms[act]
		if !ok {
			continue
		}
		if eff == policy.EffectAllow || (eff == policy.EffectReadOnly && bestEffect == "") {
			bestEffect = eff
			bestRole = g.Role
		}
	}

	if bestEffect == "" {
		return fallback
	}
	return policy.Decision{
		Effect:  bestEffect,
		Allowed: bestEffect == policy.EffectAllow,
		Rule:    fmt.Sprintf("op_role:%s:%s", bestRole, act),
	}
}

func opGrantCoversTarget(actor policy.Actor, g OperationalGrant, target policy.Target) bool {
	if g.Scope == policy.ScopeAll {
		return true
	}
	targetProj := target.ProjectID
	if targetProj == "" && strings.HasPrefix(target.Scope, "project:") {
		targetProj = strings.TrimPrefix(target.Scope, "project:")
	}
	targetDept := target.DepartmentID
	if targetDept == "" && strings.HasPrefix(target.Scope, "department:") {
		targetDept = strings.TrimPrefix(target.Scope, "department:")
	}

	if strings.HasPrefix(g.Scope, "project:") {
		wantProj := strings.TrimPrefix(g.Scope, "project:")
		return targetProj != "" && targetProj == wantProj
	}
	if strings.HasPrefix(g.Scope, "department:") {
		wantDept := strings.TrimPrefix(g.Scope, "department:")
		if targetDept != "" && targetDept == wantDept {
			return true
		}
		if targetProj != "" && slices.Contains(actor.DeptProjectIDs[wantDept], targetProj) {
			return true
		}
		return false
	}
	return false
}

func validateOperationalScope(role OperationalRole, rawScope string) (string, error) {
	scope := strings.TrimSpace(rawScope)
	switch role {
	case OpRoleDeptAdmin:
		if !strings.HasPrefix(scope, "department:") || len(scope) <= len("department:") {
			return "", wrapWire(ErrInvalidArgument, "dept_admin requires an explicit department:<id> scope", nil)
		}
		return scope, nil
	case OpRoleBuildOperator, OpRoleSecurityAuditor:
		if scope == "" {
			return policy.ScopeAll, nil
		}
		if scope == policy.ScopeAll ||
			(strings.HasPrefix(scope, "project:") && len(scope) > len("project:")) ||
			(strings.HasPrefix(scope, "department:") && len(scope) > len("department:")) {
			return scope, nil
		}
		return "", wrapWire(ErrInvalidArgument, fmt.Sprintf("invalid scope %q for operational role %q", scope, role), nil)
	default:
		return "", wrapWire(ErrInvalidArgument, fmt.Sprintf("unknown operational role %q", role), nil)
	}
}

func mapOperationalToBaseAction(action string) string {
	switch strings.TrimSpace(action) {
	case ActionBuildQueuePause, ActionBuildQueueResume, ActionBuildNodeDrain,
		ActionBuildNodeEnable, ActionBuildPoolRebalance:
		return "hub.operate"
	case ActionBuildHeavyRunNow:
		return "heavy.run_now"
	case ActionAuditVerify:
		return "audit.read"
	case ActionPolicyView:
		return "hub.view"
	case ActionQuotaView, ActionDeptQuotaView:
		return "budget.project"
	case ActionDeptQuotaSet:
		return "policy.settings"
	case ActionDeptMembersView:
		return "people.manage"
	case ActionDeptBatchCreate:
		return "automation.manage"
	case ActionDeptBatchApprove, ActionDeptBatchPause:
		return "automation.approve_l0_l2"
	default:
		return strings.TrimSpace(action)
	}
}

func isHardInvariantOrGate(d policy.Decision) bool {
	if strings.HasPrefix(d.Rule, "hard:") || strings.HasPrefix(d.Rule, "owner:") {
		return true
	}
	switch d.Reason {
	case policy.ReasonPrivateThread,
		policy.ReasonSelfConfirm,
		policy.ReasonSelfGrant,
		policy.ReasonMemberDeactivated,
		policy.ReasonOwnerOnly,
		policy.ReasonOwnerProtected,
		policy.ReasonOwnerCannotBeDeactivated,
		policy.ReasonLastSuperAdmin,
		policy.ReasonRedLine,
		policy.ReasonKillSwitch,
		policy.ReasonBudgetCap:
		return true
	}
	switch d.Effect {
	case policy.EffectRequireApproval, policy.EffectRequireTwoPerson, policy.EffectRequireCard:
		return true
	}
	return false
}
