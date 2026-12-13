package policy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// LoadActor reads a member's status, unexpired role_grant rows, hub_owner designation,
// project_member memberships, and department-to-project mappings from SQLite
// (Dev Plan §1: policy owns role_grant reads).
func (e *Engine) LoadActor(ctx context.Context, memberID string) (Actor, error) {
	if e.store == nil {
		return Actor{}, newError(ErrInvalidArgument, "store is not configured on policy engine", nil)
	}
	if memberID == "" {
		return Actor{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}

	nowMs := e.now().UTC().UnixMilli()
	var (
		actor   Actor
		deptIDs []string
	)
	err := e.store.Read(ctx, func(r *store.Reader) error {
		var status, deptID string
		err := r.QueryRowContext(ctx,
			`SELECT status, COALESCE(department_id, '') FROM member WHERE id = ?`, memberID).
			Scan(&status, &deptID)
		if errors.Is(err, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("member %q not found", memberID), err)
		}
		if err != nil {
			return fmt.Errorf("read member %s: %w", memberID, err)
		}

		// Read unexpired role_grant rows.
		rows, err := r.QueryContext(ctx, `
			SELECT member_id, role, scope, COALESCE(granted_by, ''), COALESCE(at, 0), expires_at, COALESCE(reason, '')
			FROM role_grant
			WHERE member_id = ? AND (expires_at IS NULL OR expires_at > ?)
			ORDER BY role, scope`, memberID, nowMs)
		if err != nil {
			return fmt.Errorf("read role_grant for %s: %w", memberID, err)
		}
		defer func() { _ = rows.Close() }()

		var grants []RoleGrant
		deptSeen := make(map[string]struct{})
		if deptID != "" {
			deptSeen[deptID] = struct{}{}
			deptIDs = append(deptIDs, deptID)
		}
		for rows.Next() {
			var (
				g      RoleGrant
				roleS  string
				expSQL sql.NullInt64
			)
			if err := rows.Scan(&g.MemberID, &roleS, &g.Scope, &g.GrantedBy, &g.GrantedAt, &expSQL, &g.Reason); err != nil {
				return fmt.Errorf("scan role_grant: %w", err)
			}
			g.Role = Role(roleS)
			if expSQL.Valid {
				v := expSQL.Int64
				g.ExpiresAt = &v
			}
			g.GrantID = identity.FormatGrantID(g.MemberID, g.Role, g.Scope)
			grants = append(grants, g)
			if d, ok := strings.CutPrefix(g.Scope, "department:"); ok && d != "" {
				if _, exists := deptSeen[d]; !exists {
					deptSeen[d] = struct{}{}
					deptIDs = append(deptIDs, d)
				}
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate role_grant: %w", err)
		}

		// Check hub_owner designation (R29).
		var ownerID string
		err = r.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read hub_owner: %w", err)
		}

		// Read project memberships.
		pRows, err := r.QueryContext(ctx,
			`SELECT project_id FROM project_member WHERE member_id = ? ORDER BY project_id`, memberID)
		if err != nil {
			return fmt.Errorf("read project_member for %s: %w", memberID, err)
		}
		defer func() { _ = pRows.Close() }()

		var projectIDs []string
		for pRows.Next() {
			var pid string
			if err := pRows.Scan(&pid); err != nil {
				return fmt.Errorf("scan project_member: %w", err)
			}
			projectIDs = append(projectIDs, pid)
		}
		if err := pRows.Err(); err != nil {
			return fmt.Errorf("iterate project_member: %w", err)
		}

		var deptProjects map[string][]string
		if e.deptProjects == nil && len(deptIDs) > 0 {
			deptProjects = make(map[string][]string, len(deptIDs))
			for _, d := range deptIDs {
				pids, derr := queryDepartmentProjectsSQL(ctx, r, d)
				if derr != nil {
					return derr
				}
				if len(pids) > 0 {
					deptProjects[d] = pids
				}
			}
		}

		actor = Actor{
			MemberID:       memberID,
			Status:         status,
			Roles:          grants,
			IsOwner:        ownerID != "" && ownerID == memberID,
			ProjectIDs:     projectIDs,
			DepartmentID:   deptID,
			DeptProjectIDs: deptProjects,
		}
		return nil
	})
	if err != nil {
		return Actor{}, err
	}

	if e.deptProjects != nil && len(deptIDs) > 0 {
		deptProjects := make(map[string][]string, len(deptIDs))
		for _, d := range deptIDs {
			pids, derr := e.deptProjects.ProjectsInDepartment(ctx, d)
			if derr != nil {
				return Actor{}, fmt.Errorf("policy: resolve projects for department %s: %w", d, derr)
			}
			if len(pids) > 0 {
				cp := append([]string(nil), pids...)
				slices.Sort(cp)
				deptProjects[d] = slices.Compact(cp)
			}
		}
		actor.DeptProjectIDs = deptProjects
	}

	return actor, nil
}

// queryDepartmentProjectsSQL resolves projects belonging to departmentID using project.department_id
// when present (future migration) and falling back to project_member JOIN member (migrations 0001–0003,
// ADR 0125).
func queryDepartmentProjectsSQL(ctx context.Context, r *store.Reader, departmentID string) ([]string, error) {
	var hasCol int
	if err := r.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('project') WHERE name = 'department_id'`).Scan(&hasCol); err != nil {
		return nil, fmt.Errorf("inspect project table columns: %w", err)
	}
	var (
		rows *sql.Rows
		err  error
	)
	if hasCol > 0 {
		rows, err = r.QueryContext(ctx,
			`SELECT id FROM project WHERE department_id = ? ORDER BY id`, departmentID)
	} else {
		rows, err = r.QueryContext(ctx, `
			SELECT DISTINCT pm.project_id
			FROM project_member pm
			JOIN member m ON m.id = pm.member_id
			WHERE m.department_id = ?
			ORDER BY pm.project_id`, departmentID)
	}
	if err != nil {
		return nil, fmt.Errorf("query projects for department %s: %w", departmentID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, fmt.Errorf("scan department project: %w", err)
		}
		out = append(out, pid)
	}
	return out, rows.Err()
}

// ListEligibleSecondPersonIDs lists all active member IDs other than initiatorID that satisfy
// action's SecondRule according to SQLite (R6, R30, WP-180).
func (e *Engine) ListEligibleSecondPersonIDs(ctx context.Context, action, initiatorID string) ([]string, error) {
	rule, ok := e.TwoPersonRuleFor(action)
	if !ok {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("unknown two-person action %q", action), nil)
	}
	if e.store == nil {
		return nil, nil
	}
	nowMs := e.now().UTC().UnixMilli()
	return e.listEligibleSecondPersons(ctx, rule, initiatorID, nowMs)
}

// CountEligibleSecondPersons counts active accounts other than initiatorID that satisfy action's
// SecondRule (R6, R30, WP-180).
func (e *Engine) CountEligibleSecondPersons(ctx context.Context, action, initiatorID string) (int, error) {
	rule, ok := e.TwoPersonRuleFor(action)
	if !ok {
		return 0, newError(ErrInvalidArgument, fmt.Sprintf("unknown two-person action %q", action), nil)
	}
	return e.countEligibleSecondPersons(ctx, rule, initiatorID, e.now().UTC().UnixMilli())
}

func (e *Engine) listEligibleSecondPersons(ctx context.Context, rule TwoPersonRule, initiatorID string, nowMs int64) ([]string, error) {
	if e.store == nil || rule.SecondRule == SecondRuleTargetAccepts {
		return nil, nil
	}
	var ids []string
	err := e.store.Read(ctx, func(r *store.Reader) error {
		var (
			rows *sql.Rows
			err  error
		)
		switch rule.SecondRule {
		case SecondRuleReleaseManagerOrOwner:
			rows, err = r.QueryContext(ctx, `
				SELECT DISTINCT m.id
				FROM member m
				WHERE m.status = 'active'
				  AND m.id <> ?
				  AND (
				    EXISTS (
				      SELECT 1 FROM role_grant rg
				      WHERE rg.member_id = m.id
				        AND rg.role = 'release_manager'
				        AND rg.scope = 'all'
				        AND (rg.expires_at IS NULL OR rg.expires_at > ?)
				    )
				    OR EXISTS (
				      SELECT 1 FROM hub_owner ho WHERE ho.id = 1 AND ho.member_id = m.id
				    )
				  )
				ORDER BY m.id`, initiatorID, nowMs)

		case SecondRuleSuperAdminOrOwner:
			rows, err = r.QueryContext(ctx, `
				SELECT DISTINCT m.id
				FROM member m
				WHERE m.status = 'active'
				  AND m.id <> ?
				  AND (
				    EXISTS (
				      SELECT 1 FROM role_grant rg
				      WHERE rg.member_id = m.id
				        AND rg.role = 'super_admin'
				        AND rg.scope = 'all'
				        AND (rg.expires_at IS NULL OR rg.expires_at > ?)
				    )
				    OR EXISTS (
				      SELECT 1 FROM hub_owner ho WHERE ho.id = 1 AND ho.member_id = m.id
				    )
				  )
				ORDER BY m.id`, initiatorID, nowMs)

		case SecondRuleAdminLevel:
			rows, err = r.QueryContext(ctx, `
				SELECT DISTINCT m.id
				FROM member m
				JOIN role_grant rg ON rg.member_id = m.id
				WHERE m.status = 'active'
				  AND m.id <> ?
				  AND rg.role IN ('admin', 'super_admin')
				  AND rg.scope = 'all'
				  AND (rg.expires_at IS NULL OR rg.expires_at > ?)
				ORDER BY m.id`, initiatorID, nowMs)

		default:
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("policy: list eligible second persons for %s: %w", rule.Action, err)
	}
	return ids, nil
}

// countEligibleSecondPersons counts active accounts other than initiatorID that satisfy rule.SecondRule
// so two-person evaluation can detect solo-mode hubs automatically from SQLite (R6, R30).
func (e *Engine) countEligibleSecondPersons(ctx context.Context, rule TwoPersonRule, initiatorID string, nowMs int64) (int, error) {
	if e.store == nil {
		return 1, nil
	}
	if rule.SecondRule == SecondRuleTargetAccepts {
		return 1, nil
	}
	ids, err := e.listEligibleSecondPersons(ctx, rule, initiatorID, nowMs)
	if err != nil {
		return 0, err
	}
	return len(ids), nil
}
