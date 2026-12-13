package reports

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// TeamTodayInput captures the validated input for TeamService.GetToday (P14).
type TeamTodayInput struct {
	ActorID      string
	Date         string // YYYY-MM-DD in hub local time; empty = today
	DepartmentID string // optional department filter
}

// TeamDrilldownInput captures the validated input for TeamService.GetDrilldown (P15).
type TeamDrilldownInput struct {
	ActorID   string
	PersonID  string
	ProjectID string
	FromMs    *int64
	ToMs      *int64
}

type resolvedTeamScope struct {
	orgWide      bool
	deptIDs      map[string]struct{}
	projectIDs   map[string]struct{}
	hasAnyAccess bool
}

func policyAllowsTeamRead(dec policy.Decision) bool {
	return dec.Effect == policy.EffectAllow || dec.Effect == policy.EffectReadOnly
}

// resolveTeamScope determines caller's authorized team-dashboard visibility strictly via
// *policy.Engine (AGENTS.md §4: only internal/policy reads `role_grant`):
//   - executive / admin / super_admin -> org-wide (`orgWide = true`)
//   - dept_lead -> their department(s) and department projects
//   - lead -> their leaded project(s)
//   - member / builder / developer / release_manager -> denied (`permission_denied/role`)
func (s *Service) resolveTeamScope(ctx context.Context, actorID string) (policy.Actor, resolvedTeamScope, error) {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return policy.Actor{}, resolvedTeamScope{}, errUnauthenticated("authentication required")
	}
	if s.deps.Policy == nil {
		return policy.Actor{}, resolvedTeamScope{}, errRoleDenied("policy engine is not configured")
	}

	actor, err := s.deps.Policy.LoadActor(ctx, actorID)
	if err != nil {
		if errors.Is(err, policy.ErrNotFound) {
			return policy.Actor{}, resolvedTeamScope{}, errRoleDenied("caller account not found")
		}
		return policy.Actor{}, resolvedTeamScope{}, fmt.Errorf("reports: load actor %s: %w", actorID, err)
	}
	if actor.EffectiveStatus() == policy.MemberStatusDeactivated {
		return policy.Actor{}, resolvedTeamScope{}, errMemberDeactivated()
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return policy.Actor{}, resolvedTeamScope{}, errRoleDenied("caller account is not active")
	}

	scope := resolvedTeamScope{
		deptIDs:    make(map[string]struct{}),
		projectIDs: make(map[string]struct{}),
	}

	decAll := s.deps.Policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "dashboard.team",
		Target: policy.Target{Scope: policy.ScopeAll},
	})
	if policyAllowsTeamRead(decAll) {
		scope.orgWide = true
		scope.hasAnyAccess = true
		return actor, scope, nil
	}

	for _, g := range actor.Roles {
		if deptID, ok := strings.CutPrefix(g.Scope, "department:"); ok && deptID != "" {
			dec := s.deps.Policy.Evaluate(ctx, policy.Request{
				Actors: []policy.Actor{actor},
				Action: "dashboard.team",
				Target: policy.Target{Scope: g.Scope, DepartmentID: deptID},
			})
			if policyAllowsTeamRead(dec) {
				scope.deptIDs[deptID] = struct{}{}
				scope.hasAnyAccess = true
				for _, pid := range actor.DeptProjectIDs[deptID] {
					if pid != "" {
						scope.projectIDs[pid] = struct{}{}
					}
				}
			}
		} else if projID, ok := strings.CutPrefix(g.Scope, "project:"); ok && projID != "" {
			dec := s.deps.Policy.Evaluate(ctx, policy.Request{
				Actors: []policy.Actor{actor},
				Action: "dashboard.team",
				Target: policy.Target{Scope: g.Scope, ProjectID: projID},
			})
			if policyAllowsTeamRead(dec) {
				scope.projectIDs[projID] = struct{}{}
				scope.hasAnyAccess = true
			}
		}
	}

	if !scope.hasAnyAccess {
		return policy.Actor{}, resolvedTeamScope{}, errRoleDenied("team dashboard requires lead, dept_lead, executive, or admin role")
	}
	return actor, scope, nil
}

// GetTeamToday implements P14 `TeamService.GetToday` with policy-enforced role/scope access
// and strict D2 private-thread exclusion across every field, count, project list, and spend figure.
func (s *Service) GetTeamToday(ctx context.Context, in TeamTodayInput) (*v1.GetTodayResponse, error) {
	_, scope, err := s.resolveTeamScope(ctx, in.ActorID)
	if err != nil {
		return nil, err
	}

	day, err := s.normalizeDay(in.Date)
	if err != nil {
		return nil, err
	}
	dayStartMs, dayEndMs, err := s.builder.dayBoundsMs(day)
	if err != nil {
		return nil, err
	}
	deptFilter := strings.TrimSpace(in.DepartmentID)

	if deptFilter != "" && !scope.orgWide {
		if _, ok := scope.deptIDs[deptFilter]; !ok {
			return nil, errRoleDenied("caller is not authorized to view this department")
		}
	}

	activeTimeEnabled := s.readActiveTimeEnabled(ctx)
	nowMs := s.clock.Now().UTC().UnixMilli()
	bucketMin := s.cfg.BucketMinutes

	resp := &v1.GetTodayResponse{
		Date:     day,
		Members:  []*v1.TeamMemberToday{},
		Projects: []*v1.TeamProjectToday{},
	}

	err = s.store.Read(ctx, func(r *store.Reader) error {
		// 1. Determine allowed project set and visible projects.
		// nil allowedProjects means org-wide (unrestricted across projects).
		var allowedProjects map[string]struct{}
		if deptFilter != "" {
			deptProjs, derr := queryDepartmentProjectsRead(ctx, r, deptFilter)
			if derr != nil {
				return derr
			}
			allowedProjects = sliceToSet(deptProjs)
		} else if !scope.orgWide {
			allowedProjects = make(map[string]struct{}, len(scope.projectIDs))
			for pid := range scope.projectIDs {
				allowedProjects[pid] = struct{}{}
			}
			for d := range scope.deptIDs {
				deptProjs, derr := queryDepartmentProjectsRead(ctx, r, d)
				if derr != nil {
					return derr
				}
				for _, pid := range deptProjs {
					allowedProjects[pid] = struct{}{}
				}
			}
		}

		// 2. Load projects in scope.
		type projMeta struct {
			id   string
			name string
		}
		var projects []projMeta
		pRows, err := r.QueryContext(ctx, `SELECT id, name FROM project ORDER BY id ASC`)
		if err != nil {
			return fmt.Errorf("reports: list projects for team today: %w", err)
		}
		for pRows.Next() {
			var pm projMeta
			if err := pRows.Scan(&pm.id, &pm.name); err != nil {
				_ = pRows.Close()
				return err
			}
			if allowedProjects != nil {
				if _, ok := allowedProjects[pm.id]; !ok {
					continue
				}
			}
			projects = append(projects, pm)
		}
		if err := pRows.Close(); err != nil {
			return err
		}
		if err := pRows.Err(); err != nil {
			return err
		}

		// 3. Load active members in scope.
		type memberRow struct {
			id         string
			name       string
			deptID     string
			focusUntil sql.NullInt64
		}
		mRows, err := r.QueryContext(ctx, `
			SELECT id, name, COALESCE(department_id, ''), focus_until
			FROM member
			WHERE status = 'active'
			ORDER BY id ASC`)
		if err != nil {
			return fmt.Errorf("reports: list members for team today: %w", err)
		}
		var allMembers []memberRow
		for mRows.Next() {
			var mr memberRow
			if err := mRows.Scan(&mr.id, &mr.name, &mr.deptID, &mr.focusUntil); err != nil {
				_ = mRows.Close()
				return err
			}
			allMembers = append(allMembers, mr)
		}
		if err := mRows.Close(); err != nil {
			return err
		}
		if err := mRows.Err(); err != nil {
			return err
		}

		// Map member -> project memberships.
		memberProjs := make(map[string]map[string]struct{})
		pmRows, err := r.QueryContext(ctx, `SELECT project_id, member_id FROM project_member ORDER BY project_id ASC`)
		if err != nil {
			return fmt.Errorf("reports: list project_member for team today: %w", err)
		}
		for pmRows.Next() {
			var pid, mid string
			if err := pmRows.Scan(&pid, &mid); err != nil {
				_ = pmRows.Close()
				return err
			}
			if memberProjs[mid] == nil {
				memberProjs[mid] = make(map[string]struct{})
			}
			memberProjs[mid][pid] = struct{}{}
		}
		if err := pmRows.Close(); err != nil {
			return err
		}
		if err := pmRows.Err(); err != nil {
			return err
		}

		var visibleMembers []memberRow
		for _, mr := range allMembers {
			if deptFilter != "" {
				if mr.deptID != deptFilter {
					continue
				}
				visibleMembers = append(visibleMembers, mr)
				continue
			}
			if scope.orgWide {
				visibleMembers = append(visibleMembers, mr)
				continue
			}
			if _, inDept := scope.deptIDs[mr.deptID]; inDept {
				visibleMembers = append(visibleMembers, mr)
				continue
			}
			if hasAnyOverlap(memberProjs[mr.id], allowedProjects) {
				visibleMembers = append(visibleMembers, mr)
				continue
			}
		}

		// 4. Compute per-member shared-only metrics for `day`.
		for _, mr := range visibleMembers {
			activeMinutes, err := queryMemberActiveMinutesRead(ctx, r, mr.id, dayStartMs, dayEndMs, activeTimeEnabled, bucketMin)
			if err != nil {
				return err
			}
			prompts, err := queryMemberSharedPromptsRead(ctx, r, mr.id, dayStartMs, dayEndMs, allowedProjects)
			if err != nil {
				return err
			}
			turns, err := queryMemberSharedTurnsRead(ctx, r, mr.id, dayStartMs, dayEndMs, allowedProjects)
			if err != nil {
				return err
			}
			jobs, err := queryMemberSharedJobsRead(ctx, r, mr.id, dayStartMs, dayEndMs, allowedProjects)
			if err != nil {
				return err
			}
			projIDs, err := queryMemberSharedProjectIDsRead(ctx, r, mr.id, dayStartMs, dayEndMs, memberProjs[mr.id], allowedProjects)
			if err != nil {
				return err
			}

			row := &v1.TeamMemberToday{
				Member: &v1.MemberRef{
					MemberId: mr.id,
					Name:     mr.name,
				},
				ActiveMinutes: int32(activeMinutes), //nolint:gosec // bounded daily minutes
				Prompts:       int32(prompts),       //nolint:gosec // bounded daily prompts
				Turns:         int32(turns),         //nolint:gosec // bounded daily turns
				Jobs:          int32(jobs),          //nolint:gosec // bounded daily jobs
				ProjectIds:    projIDs,
			}
			if mr.focusUntil.Valid && mr.focusUntil.Int64 > nowMs {
				row.FocusUntil = proto.Int64(mr.focusUntil.Int64)
			}
			resp.Members = append(resp.Members, row)
		}

		// 5. Compute per-project shared-only metrics for `day`.
		for _, pm := range projects {
			var turns, jobs, failedJobs int
			var spendMicro int64

			if err := r.QueryRowContext(ctx, `
				SELECT COUNT(*)
				FROM turn tr
				INNER JOIN thread t ON t.id = tr.thread_id
				WHERE t.project_id = ? AND t.visibility = 'shared'
				  AND tr.started_at >= ? AND tr.started_at < ?`,
				pm.id, dayStartMs, dayEndMs,
			).Scan(&turns); err != nil {
				return fmt.Errorf("reports: count project turns for %s: %w", pm.id, err)
			}

			if err := r.QueryRowContext(ctx, `
				SELECT COUNT(*), COALESCE(SUM(CASE WHEN LOWER(bj.state) = 'failed' THEN 1 ELSE 0 END), 0)
				FROM build_job bj
				LEFT JOIN thread t ON t.id = bj.thread_id
				WHERE bj.project_id = ?
				  AND (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
				  AND bj.enqueued_at >= ? AND bj.enqueued_at < ?`,
				pm.id, dayStartMs, dayEndMs,
			).Scan(&jobs, &failedJobs); err != nil {
				return fmt.Errorf("reports: count project jobs for %s: %w", pm.id, err)
			}

			if err := r.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
				FROM usage u
				INNER JOIN turn tr ON tr.id = u.turn_id
				INNER JOIN thread t ON t.id = tr.thread_id
				WHERE t.project_id = ? AND t.visibility = 'shared'
				  AND u.at >= ? AND u.at < ?`,
				pm.id, dayStartMs, dayEndMs,
			).Scan(&spendMicro); err != nil {
				return fmt.Errorf("reports: sum project spend for %s: %w", pm.id, err)
			}

			resp.Projects = append(resp.Projects, &v1.TeamProjectToday{
				ProjectId:  pm.id,
				Name:       pm.name,
				Turns:      int32(turns),      //nolint:gosec // bounded daily turns
				Jobs:       int32(jobs),       //nolint:gosec // bounded daily jobs
				FailedJobs: int32(failedJobs), //nolint:gosec // bounded daily failed jobs
				SpendMicro: spendMicro,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// GetTeamDrilldown implements P15 `TeamService.GetDrilldown` for one person or one project across
// a TimeRange, enforcing policy role/scope access and strict D2 private-thread exclusion.
func (s *Service) GetTeamDrilldown(ctx context.Context, in TeamDrilldownInput) (*v1.GetDrilldownResponse, error) {
	actor, scope, err := s.resolveTeamScope(ctx, in.ActorID)
	if err != nil {
		return nil, err
	}

	personID := strings.TrimSpace(in.PersonID)
	projectID := strings.TrimSpace(in.ProjectID)
	if (personID == "" && projectID == "") || (personID != "" && projectID != "") {
		return nil, errInvalidArgument("exactly one of person or project is required")
	}

	// Resolve time range (defaults to last 7 calendar days ending today in hub local time).
	nowLocal := s.clock.Now().In(s.cfg.Location)
	todayStart := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, s.cfg.Location)
	fromMs := todayStart.AddDate(0, 0, -6).UTC().UnixMilli()
	toMs := todayStart.AddDate(0, 0, 1).UTC().UnixMilli() - 1
	if in.FromMs != nil {
		fromMs = *in.FromMs
	}
	if in.ToMs != nil {
		toMs = *in.ToMs
	}
	if toMs < fromMs {
		return nil, errInvalidArgument("time.to must be >= time.from")
	}

	activeTimeEnabled := s.readActiveTimeEnabled(ctx)
	bucketMin := s.cfg.BucketMinutes

	if projectID != "" {
		return s.getProjectDrilldown(ctx, actor, projectID, fromMs, toMs, activeTimeEnabled, bucketMin)
	}
	return s.getPersonDrilldown(ctx, scope, personID, fromMs, toMs, activeTimeEnabled, bucketMin)
}

func (s *Service) getProjectDrilldown(
	ctx context.Context,
	actor policy.Actor,
	projectID string,
	fromMs, toMs int64,
	activeTimeEnabled bool,
	bucketMin int,
) (*v1.GetDrilldownResponse, error) {
	dec := s.deps.Policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "dashboard.team",
		Target: policy.Target{Scope: "project:" + projectID, ProjectID: projectID},
	})
	if !policyAllowsTeamRead(dec) {
		return nil, errRoleDenied("caller is not authorized to view this project")
	}

	dayMap := make(map[string]*v1.DrilldownDay)
	getDay := func(day string) *v1.DrilldownDay {
		d, ok := dayMap[day]
		if !ok {
			d = &v1.DrilldownDay{Date: day}
			dayMap[day] = d
		}
		return d
	}
	threadSet := make(map[string]struct{})

	err := s.store.Read(ctx, func(r *store.Reader) error {
		var exists int
		if err := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM project WHERE id = ?`, projectID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return errNotFound("project")
		}

		// 1. Active minutes across project members (if active time enabled).
		if activeTimeEnabled {
			rows, err := r.QueryContext(ctx, `
				SELECT lb.bucket_start
				FROM ledger_bucket lb
				INNER JOIN project_member pm ON pm.member_id = lb.member_id AND pm.project_id = ?
				WHERE lb.active > 0 AND lb.bucket_start >= ? AND lb.bucket_start <= ?`,
				projectID, fromMs, toMs)
			if err != nil {
				return err
			}
			for rows.Next() {
				var bStart int64
				if err := rows.Scan(&bStart); err != nil {
					_ = rows.Close()
					return err
				}
				d := getDay(time.UnixMilli(bStart).In(s.cfg.Location).Format("2006-01-02"))
				d.ActiveMinutes += int32(bucketMin) //nolint:gosec // bounded daily minutes
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}

		// 2. Shared-thread prompts in project.
		pRows, err := r.QueryContext(ctx, `
			SELECT m.created_at, t.id
			FROM message m
			INNER JOIN thread t ON t.id = m.thread_id
			WHERE t.project_id = ? AND t.visibility = 'shared'
			  AND m.kind = 'prompt' AND LOWER(m.state) != 'withdrawn'
			  AND m.created_at >= ? AND m.created_at <= ?`,
			projectID, fromMs, toMs)
		if err != nil {
			return err
		}
		for pRows.Next() {
			var atMs int64
			var tid string
			if err := pRows.Scan(&atMs, &tid); err != nil {
				_ = pRows.Close()
				return err
			}
			d := getDay(time.UnixMilli(atMs).In(s.cfg.Location).Format("2006-01-02"))
			d.Prompts++
			threadSet[tid] = struct{}{}
		}
		if err := pRows.Close(); err != nil {
			return err
		}
		if err := pRows.Err(); err != nil {
			return err
		}

		// 3. Shared-thread turns in project.
		tRows, err := r.QueryContext(ctx, `
			SELECT tr.started_at, t.id
			FROM turn tr
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.project_id = ? AND t.visibility = 'shared'
			  AND tr.started_at >= ? AND tr.started_at <= ?`,
			projectID, fromMs, toMs)
		if err != nil {
			return err
		}
		for tRows.Next() {
			var atMs int64
			var tid string
			if err := tRows.Scan(&atMs, &tid); err != nil {
				_ = tRows.Close()
				return err
			}
			d := getDay(time.UnixMilli(atMs).In(s.cfg.Location).Format("2006-01-02"))
			d.Turns++
			threadSet[tid] = struct{}{}
		}
		if err := tRows.Close(); err != nil {
			return err
		}
		if err := tRows.Err(); err != nil {
			return err
		}

		// 4. Shared/project build jobs in project.
		jRows, err := r.QueryContext(ctx, `
			SELECT bj.enqueued_at, COALESCE(bj.thread_id, ''), COALESCE(t.visibility, '')
			FROM build_job bj
			LEFT JOIN thread t ON t.id = bj.thread_id
			WHERE bj.project_id = ?
			  AND (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
			  AND bj.enqueued_at >= ? AND bj.enqueued_at <= ?`,
			projectID, fromMs, toMs)
		if err != nil {
			return err
		}
		for jRows.Next() {
			var atMs int64
			var tid, vis string
			if err := jRows.Scan(&atMs, &tid, &vis); err != nil {
				_ = jRows.Close()
				return err
			}
			d := getDay(time.UnixMilli(atMs).In(s.cfg.Location).Format("2006-01-02"))
			d.Jobs++
			if tid != "" && vis == "shared" {
				threadSet[tid] = struct{}{}
			}
		}
		if err := jRows.Close(); err != nil {
			return err
		}
		if err := jRows.Err(); err != nil {
			return err
		}

		// 5. Shared-thread spend in project.
		uRows, err := r.QueryContext(ctx, `
			SELECT u.at, COALESCE(u.cost_micro, 0)
			FROM usage u
			INNER JOIN turn tr ON tr.id = u.turn_id
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.project_id = ? AND t.visibility = 'shared'
			  AND u.at >= ? AND u.at <= ?`,
			projectID, fromMs, toMs)
		if err != nil {
			return err
		}
		for uRows.Next() {
			var atMs, cost int64
			if err := uRows.Scan(&atMs, &cost); err != nil {
				_ = uRows.Close()
				return err
			}
			d := getDay(time.UnixMilli(atMs).In(s.cfg.Location).Format("2006-01-02"))
			d.SpendMicro += cost
		}
		if err := uRows.Close(); err != nil {
			return err
		}
		if err := uRows.Err(); err != nil {
			return err
		}

		// 6. Include any other shared threads in the project updated in [fromMs, toMs].
		thRows, err := r.QueryContext(ctx, `
			SELECT id FROM thread
			WHERE project_id = ? AND visibility = 'shared'
			  AND updated_at >= ? AND updated_at <= ?`,
			projectID, fromMs, toMs)
		if err != nil {
			return err
		}
		for thRows.Next() {
			var tid string
			if err := thRows.Scan(&tid); err != nil {
				_ = thRows.Close()
				return err
			}
			threadSet[tid] = struct{}{}
		}
		if err := thRows.Close(); err != nil {
			return err
		}
		return thRows.Err()
	})
	if err != nil {
		return nil, err
	}
	return buildDrilldownResponse(dayMap, threadSet), nil
}

func (s *Service) getPersonDrilldown(
	ctx context.Context,
	scope resolvedTeamScope,
	personID string,
	fromMs, toMs int64,
	activeTimeEnabled bool,
	bucketMin int,
) (*v1.GetDrilldownResponse, error) {
	dayMap := make(map[string]*v1.DrilldownDay)
	getDay := func(day string) *v1.DrilldownDay {
		d, ok := dayMap[day]
		if !ok {
			d = &v1.DrilldownDay{Date: day}
			dayMap[day] = d
		}
		return d
	}
	threadSet := make(map[string]struct{})

	err := s.store.Read(ctx, func(r *store.Reader) error {
		var targetDept string
		qerr := r.QueryRowContext(ctx,
			`SELECT COALESCE(department_id, '') FROM member WHERE id = ?`, personID,
		).Scan(&targetDept)
		if errors.Is(qerr, sql.ErrNoRows) {
			return errNotFound("member")
		}
		if qerr != nil {
			return qerr
		}

		// Determine authorized project filter for this person drilldown.
		var allowedProjects map[string]struct{}
		if !scope.orgWide {
			allowedProjects = make(map[string]struct{}, len(scope.projectIDs))
			for pid := range scope.projectIDs {
				allowedProjects[pid] = struct{}{}
			}
			for d := range scope.deptIDs {
				deptProjs, derr := queryDepartmentProjectsRead(ctx, r, d)
				if derr != nil {
					return derr
				}
				for _, pid := range deptProjs {
					allowedProjects[pid] = struct{}{}
				}
			}

			// Verify caller is authorized for this target person.
			inDept := targetDept != "" && hasKey(scope.deptIDs, targetDept)
			if !inDept {
				// Must belong to at least one project caller leads.
				targetProjs := make(map[string]struct{})
				pmRows, err := r.QueryContext(ctx, `SELECT project_id FROM project_member WHERE member_id = ?`, personID)
				if err != nil {
					return err
				}
				for pmRows.Next() {
					var pid string
					if err := pmRows.Scan(&pid); err != nil {
						_ = pmRows.Close()
						return err
					}
					targetProjs[pid] = struct{}{}
				}
				if err := pmRows.Close(); err != nil {
					return err
				}
				if err := pmRows.Err(); err != nil {
					return err
				}
				if !hasAnyOverlap(targetProjs, allowedProjects) {
					return errRoleDenied("caller is not authorized to drill down into this member")
				}
			}
		}

		// 1. Active minutes from ledger_bucket (when enabled).
		if activeTimeEnabled {
			rows, err := r.QueryContext(ctx, `
				SELECT bucket_start
				FROM ledger_bucket
				WHERE member_id = ? AND active > 0 AND bucket_start >= ? AND bucket_start <= ?`,
				personID, fromMs, toMs)
			if err != nil {
				return err
			}
			for rows.Next() {
				var bStart int64
				if err := rows.Scan(&bStart); err != nil {
					_ = rows.Close()
					return err
				}
				d := getDay(time.UnixMilli(bStart).In(s.cfg.Location).Format("2006-01-02"))
				d.ActiveMinutes += int32(bucketMin) //nolint:gosec // bounded daily minutes
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}

		// 2. Shared-thread prompts by person (strictly visibility = 'shared' and within allowedProjects).
		pRows, err := r.QueryContext(ctx, `
			SELECT m.created_at, t.id, COALESCE(t.project_id, '')
			FROM message m
			INNER JOIN thread t ON t.id = m.thread_id
			WHERE t.visibility = 'shared'
			  AND m.sender_id = ? AND m.kind = 'prompt' AND LOWER(m.state) != 'withdrawn'
			  AND m.created_at >= ? AND m.created_at <= ?`,
			personID, fromMs, toMs)
		if err != nil {
			return err
		}
		for pRows.Next() {
			var atMs int64
			var tid, pid string
			if err := pRows.Scan(&atMs, &tid, &pid); err != nil {
				_ = pRows.Close()
				return err
			}
			if allowedProjects != nil && !hasKey(allowedProjects, pid) {
				continue
			}
			d := getDay(time.UnixMilli(atMs).In(s.cfg.Location).Format("2006-01-02"))
			d.Prompts++
			threadSet[tid] = struct{}{}
		}
		if err := pRows.Close(); err != nil {
			return err
		}
		if err := pRows.Err(); err != nil {
			return err
		}

		// 3. Shared-thread turns by person.
		tRows, err := r.QueryContext(ctx, `
			SELECT tr.started_at, t.id, COALESCE(t.project_id, '')
			FROM turn tr
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.visibility = 'shared'
			  AND tr.initiator_id = ?
			  AND tr.started_at >= ? AND tr.started_at <= ?`,
			personID, fromMs, toMs)
		if err != nil {
			return err
		}
		for tRows.Next() {
			var atMs int64
			var tid, pid string
			if err := tRows.Scan(&atMs, &tid, &pid); err != nil {
				_ = tRows.Close()
				return err
			}
			if allowedProjects != nil && !hasKey(allowedProjects, pid) {
				continue
			}
			d := getDay(time.UnixMilli(atMs).In(s.cfg.Location).Format("2006-01-02"))
			d.Turns++
			threadSet[tid] = struct{}{}
		}
		if err := tRows.Close(); err != nil {
			return err
		}
		if err := tRows.Err(); err != nil {
			return err
		}

		// 4. Shared/project build jobs by person.
		jRows, err := r.QueryContext(ctx, `
			SELECT bj.enqueued_at, COALESCE(bj.project_id, ''), COALESCE(bj.thread_id, ''), COALESCE(t.visibility, '')
			FROM build_job bj
			LEFT JOIN thread t ON t.id = bj.thread_id
			WHERE bj.initiator_id = ?
			  AND (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
			  AND bj.enqueued_at >= ? AND bj.enqueued_at <= ?`,
			personID, fromMs, toMs)
		if err != nil {
			return err
		}
		for jRows.Next() {
			var atMs int64
			var pid, tid, vis string
			if err := jRows.Scan(&atMs, &pid, &tid, &vis); err != nil {
				_ = jRows.Close()
				return err
			}
			if allowedProjects != nil && !hasKey(allowedProjects, pid) {
				continue
			}
			d := getDay(time.UnixMilli(atMs).In(s.cfg.Location).Format("2006-01-02"))
			d.Jobs++
			if tid != "" && vis == "shared" {
				threadSet[tid] = struct{}{}
			}
		}
		if err := jRows.Close(); err != nil {
			return err
		}
		if err := jRows.Err(); err != nil {
			return err
		}

		// 5. Shared-thread spend by person (never private threads).
		uRows, err := r.QueryContext(ctx, `
			SELECT u.at, COALESCE(u.cost_micro, 0), COALESCE(t.project_id, '')
			FROM usage u
			INNER JOIN turn tr ON tr.id = u.turn_id
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.visibility = 'shared'
			  AND tr.initiator_id = ?
			  AND u.at >= ? AND u.at <= ?`,
			personID, fromMs, toMs)
		if err != nil {
			return err
		}
		for uRows.Next() {
			var atMs, cost int64
			var pid string
			if err := uRows.Scan(&atMs, &cost, &pid); err != nil {
				_ = uRows.Close()
				return err
			}
			if allowedProjects != nil && !hasKey(allowedProjects, pid) {
				continue
			}
			d := getDay(time.UnixMilli(atMs).In(s.cfg.Location).Format("2006-01-02"))
			d.SpendMicro += cost
		}
		if err := uRows.Close(); err != nil {
			return err
		}
		return uRows.Err()
	})
	if err != nil {
		return nil, err
	}
	return buildDrilldownResponse(dayMap, threadSet), nil
}

func buildDrilldownResponse(dayMap map[string]*v1.DrilldownDay, threadSet map[string]struct{}) *v1.GetDrilldownResponse {
	dates := make([]string, 0, len(dayMap))
	for d := range dayMap {
		dates = append(dates, d)
	}
	sort.Strings(dates)

	days := make([]*v1.DrilldownDay, 0, len(dates))
	for _, d := range dates {
		days = append(days, dayMap[d])
	}

	tids := make([]string, 0, len(threadSet))
	for tid := range threadSet {
		if tid != "" {
			tids = append(tids, tid)
		}
	}
	sort.Strings(tids)

	return &v1.GetDrilldownResponse{
		Days:      days,
		ThreadIds: tids,
	}
}

func queryDepartmentProjectsRead(ctx context.Context, r *store.Reader, departmentID string) ([]string, error) {
	var hasCol int
	if err := r.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('project') WHERE name = 'department_id'`,
	).Scan(&hasCol); err != nil {
		return nil, err
	}
	var (
		rows *sql.Rows
		err  error
	)
	if hasCol > 0 {
		rows, err = r.QueryContext(ctx, `SELECT id FROM project WHERE department_id = ? ORDER BY id ASC`, departmentID)
	} else {
		rows, err = r.QueryContext(ctx, `
			SELECT DISTINCT pm.project_id
			FROM project_member pm
			INNER JOIN member m ON m.id = pm.member_id
			WHERE m.department_id = ?
			ORDER BY pm.project_id ASC`, departmentID)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, err
		}
		out = append(out, pid)
	}
	return out, rows.Err()
}

func queryMemberActiveMinutesRead(
	ctx context.Context,
	r *store.Reader,
	memberID string,
	dayStartMs, dayEndMs int64,
	activeTimeEnabled bool,
	bucketMin int,
) (int, error) {
	if !activeTimeEnabled {
		return 0, nil
	}
	var activeBuckets int
	if err := r.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN active > 0 THEN 1 ELSE 0 END), 0)
		FROM ledger_bucket
		WHERE member_id = ? AND bucket_start >= ? AND bucket_start < ?`,
		memberID, dayStartMs, dayEndMs,
	).Scan(&activeBuckets); err != nil {
		return 0, err
	}
	return activeBuckets * bucketMin, nil
}

func queryMemberSharedPromptsRead(
	ctx context.Context,
	r *store.Reader,
	memberID string,
	dayStartMs, dayEndMs int64,
	allowedProjects map[string]struct{},
) (int, error) {
	rows, err := r.QueryContext(ctx, `
		SELECT COALESCE(t.project_id, ''), COUNT(*)
		FROM message m
		INNER JOIN thread t ON t.id = m.thread_id
		WHERE t.visibility = 'shared'
		  AND m.sender_id = ? AND m.kind = 'prompt' AND LOWER(m.state) != 'withdrawn'
		  AND m.created_at >= ? AND m.created_at < ?
		GROUP BY t.project_id`, memberID, dayStartMs, dayEndMs)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	sharedCnt := 0
	for rows.Next() {
		var pid string
		var cnt int
		if err := rows.Scan(&pid, &cnt); err != nil {
			return 0, err
		}
		if allowedProjects != nil && !hasKey(allowedProjects, pid) {
			continue
		}
		sharedCnt += cnt
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	// For org-wide scope, also reconcile with ledger_bucket counts while strictly subtracting
	// any private-thread prompts so D2 exclusion holds across every count.
	if allowedProjects == nil {
		var ledgerPrompts, privatePrompts int
		_ = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(prompts, 0)), 0)
			FROM ledger_bucket
			WHERE member_id = ? AND bucket_start >= ? AND bucket_start < ?`,
			memberID, dayStartMs, dayEndMs,
		).Scan(&ledgerPrompts)
		_ = r.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM message m
			INNER JOIN thread t ON t.id = m.thread_id
			WHERE t.visibility = 'private'
			  AND m.sender_id = ? AND m.kind = 'prompt' AND LOWER(m.state) != 'withdrawn'
			  AND m.created_at >= ? AND m.created_at < ?`,
			memberID, dayStartMs, dayEndMs,
		).Scan(&privatePrompts)
		netLedger := ledgerPrompts - privatePrompts
		if netLedger > sharedCnt {
			sharedCnt = netLedger
		}
	}
	return sharedCnt, nil
}

func queryMemberSharedTurnsRead(
	ctx context.Context,
	r *store.Reader,
	memberID string,
	dayStartMs, dayEndMs int64,
	allowedProjects map[string]struct{},
) (int, error) {
	rows, err := r.QueryContext(ctx, `
		SELECT COALESCE(t.project_id, ''), COUNT(*)
		FROM turn tr
		INNER JOIN thread t ON t.id = tr.thread_id
		WHERE t.visibility = 'shared'
		  AND tr.initiator_id = ?
		  AND tr.started_at >= ? AND tr.started_at < ?
		GROUP BY t.project_id`, memberID, dayStartMs, dayEndMs)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	sharedCnt := 0
	for rows.Next() {
		var pid string
		var cnt int
		if err := rows.Scan(&pid, &cnt); err != nil {
			return 0, err
		}
		if allowedProjects != nil && !hasKey(allowedProjects, pid) {
			continue
		}
		sharedCnt += cnt
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	if allowedProjects == nil {
		var ledgerTurns, privateTurns int
		_ = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(turns, 0)), 0)
			FROM ledger_bucket
			WHERE member_id = ? AND bucket_start >= ? AND bucket_start < ?`,
			memberID, dayStartMs, dayEndMs,
		).Scan(&ledgerTurns)
		_ = r.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM turn tr
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.visibility = 'private'
			  AND tr.initiator_id = ?
			  AND tr.started_at >= ? AND tr.started_at < ?`,
			memberID, dayStartMs, dayEndMs,
		).Scan(&privateTurns)
		netLedger := ledgerTurns - privateTurns
		if netLedger > sharedCnt {
			sharedCnt = netLedger
		}
	}
	return sharedCnt, nil
}

func queryMemberSharedJobsRead(
	ctx context.Context,
	r *store.Reader,
	memberID string,
	dayStartMs, dayEndMs int64,
	allowedProjects map[string]struct{},
) (int, error) {
	rows, err := r.QueryContext(ctx, `
		SELECT COALESCE(bj.project_id, ''), COUNT(*)
		FROM build_job bj
		LEFT JOIN thread t ON t.id = bj.thread_id
		WHERE bj.initiator_id = ?
		  AND (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
		  AND bj.enqueued_at >= ? AND bj.enqueued_at < ?
		GROUP BY bj.project_id`, memberID, dayStartMs, dayEndMs)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	total := 0
	for rows.Next() {
		var pid string
		var cnt int
		if err := rows.Scan(&pid, &cnt); err != nil {
			return 0, err
		}
		if allowedProjects != nil && !hasKey(allowedProjects, pid) {
			continue
		}
		total += cnt
	}
	return total, rows.Err()
}

func queryMemberSharedProjectIDsRead(
	ctx context.Context,
	r *store.Reader,
	memberID string,
	dayStartMs, dayEndMs int64,
	memberships map[string]struct{},
	allowedProjects map[string]struct{},
) ([]string, error) {
	seen := make(map[string]struct{})
	add := func(pid string) {
		if pid == "" {
			return
		}
		if allowedProjects != nil && !hasKey(allowedProjects, pid) {
			return
		}
		seen[pid] = struct{}{}
	}
	for pid := range memberships {
		add(pid)
	}

	// Also include any shared-thread project with activity today (never private threads).
	rows, err := r.QueryContext(ctx, `
		SELECT DISTINCT COALESCE(t.project_id, '')
		FROM turn tr
		INNER JOIN thread t ON t.id = tr.thread_id
		WHERE t.visibility = 'shared' AND tr.initiator_id = ?
		  AND tr.started_at >= ? AND tr.started_at < ?`,
		memberID, dayStartMs, dayEndMs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, err
		}
		add(pid)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]string, 0, len(seen))
	for pid := range seen {
		out = append(out, pid)
	}
	slices.Sort(out)
	return out, nil
}

func sliceToSet(items []string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, s := range items {
		if s != "" {
			m[s] = struct{}{}
		}
	}
	return m
}

func hasAnyOverlap(a, b map[string]struct{}) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for k := range a {
		if _, ok := b[k]; ok {
			return true
		}
	}
	return false
}
