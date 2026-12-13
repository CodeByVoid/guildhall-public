package handover

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

type sqlQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type discoveredItem struct {
	Kind        string
	Ref         string
	Summary     string
	ProjectID   string
	SuggestedTo string
}

type discoveryOptions struct {
	MemberID         string
	Reason           string
	StartedBy        string
	NowMs            int64
	RevokedGrants    []identity.RoleGrant
	AllowedKinds     map[string]bool // nil = all 9 categories / 10 DB kinds
	ProjectFilter    map[string]bool // nil = all projects
	ApprovalOnlySign bool            // true when filtering two_person_request to signing actions
}

func (o discoveryOptions) kindAllowed(k string) bool {
	if len(o.AllowedKinds) == 0 {
		return true
	}
	return o.AllowedKinds[k]
}

func (o discoveryOptions) projectAllowed(projectID string) bool {
	if len(o.ProjectFilter) == 0 {
		return true
	}
	return projectID != "" && o.ProjectFilter[projectID]
}

type memberProfile struct {
	ID           string
	Name         string
	Status       string
	FeishuOpenID string
	GitHubLogin  string
}

func loadMemberProfileSQL(ctx context.Context, q sqlQuerier, memberID string) (memberProfile, error) {
	var p memberProfile
	err := q.QueryRowContext(ctx, `
		SELECT id, name, status, COALESCE(feishu_open_id, ''), COALESCE(github_login, '')
		FROM member
		WHERE id = ?`, memberID).Scan(&p.ID, &p.Name, &p.Status, &p.FeishuOpenID, &p.GitHubLogin)
	if errors.Is(err, sql.ErrNoRows) {
		return memberProfile{}, newError(ErrNotFound, fmt.Sprintf("member %q not found", memberID), err)
	}
	if err != nil {
		return memberProfile{}, fmt.Errorf("handover: load member %s: %w", memberID, err)
	}
	return p, nil
}

// discoverItems queries SQLite (through q, which may be *store.Writer or *store.Reader) and any
// configured discovery ports to find all owned resources for opts.MemberID across all 9 WP-183
// categories (10 DB kinds), deduplicated by (kind, ref).
func (s *Service) discoverItems(ctx context.Context, q sqlQuerier, prof memberProfile, opts discoveryOptions) ([]discoveredItem, error) {
	defaultSuggested := s.defaultSuggestedAssignee(ctx, opts.StartedBy, opts.MemberID)
	projectLeadCache := make(map[string]string)

	suggestForProject := func(projectID string) string {
		if projectID == "" {
			return defaultSuggested
		}
		if cached, ok := projectLeadCache[projectID]; ok {
			return cached
		}
		lead := s.findProjectLeadSuggestion(ctx, q, projectID, opts.MemberID)
		if lead == "" {
			lead = defaultSuggested
		}
		projectLeadCache[projectID] = lead
		return lead
	}

	seen := make(map[string]struct{})
	var out []discoveredItem
	add := func(it discoveredItem) {
		if !validItemKind(it.Kind) || strings.TrimSpace(it.Ref) == "" {
			return
		}
		key := it.Kind + "|" + it.Ref
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		if it.SuggestedTo == "" || it.SuggestedTo == opts.MemberID {
			if it.ProjectID != "" {
				it.SuggestedTo = suggestForProject(it.ProjectID)
			} else {
				it.SuggestedTo = defaultSuggested
			}
		}
		if it.SuggestedTo == opts.MemberID {
			it.SuggestedTo = ""
		}
		out = append(out, it)
	}

	// 1. Owned automations (`automation`).
	if opts.kindAllowed(KindAutomation) {
		items, err := discoverAutomationsSQL(ctx, q, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	// 2. Pending approvals & release sign-offs (`approval`, `signoff`).
	if opts.kindAllowed(KindApproval) || opts.kindAllowed(KindSignoff) {
		items, err := s.discoverApprovalsAndSignoffs(ctx, q, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	// 3. Future on-duty slots (`on_duty_slot`).
	if opts.kindAllowed(KindOnDutySlot) {
		items, err := discoverOnDutySlotsSQL(ctx, q, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	// 4. Provider logins started by the member (`provider_login`).
	if opts.kindAllowed(KindProviderLogin) {
		items, err := s.discoverProviderLogins(ctx, q, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	// 5. Wall pairings made by the member (`wall_pairing`).
	if opts.kindAllowed(KindWallPairing) {
		items, err := discoverWallPairingsSQL(ctx, q, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	// 6. Branch / resource locks held by the member's turns (`lock`).
	if opts.kindAllowed(KindLock) {
		items, err := discoverLocksSQL(ctx, q, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	// 7. Devinfo age recipient if they hold or held release_manager (`devinfo_recipient`).
	if opts.kindAllowed(KindDevinfoRecipient) {
		items, err := s.discoverDevinfoRecipients(ctx, prof, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	// 8. Feishu groups they administered for Guild Hall (`feishu_group`).
	if opts.kindAllowed(KindFeishuGroup) {
		items, err := s.discoverFeishuGroups(ctx, q, prof, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	// 9. Build nodes they registered/own (`build_node`).
	if opts.kindAllowed(KindBuildNode) {
		items, err := discoverBuildNodesSQL(ctx, q, opts)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			add(it)
		}
	}

	return out, nil
}

func discoverAutomationsSQL(ctx context.Context, q sqlQuerier, opts discoveryOptions) ([]discoveredItem, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, COALESCE(project_id, ''), COALESCE(state, ''), COALESCE(autonomy, '')
		FROM automation
		WHERE owner_id = ?
		  AND LOWER(COALESCE(state, '')) NOT IN ('deleted', 'archived', 'disabled')
		ORDER BY id ASC`, opts.MemberID)
	if err != nil {
		return nil, fmt.Errorf("handover: discover automations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []discoveredItem
	for rows.Next() {
		var id, projectID, state, autonomy string
		if err := rows.Scan(&id, &projectID, &state, &autonomy); err != nil {
			return nil, fmt.Errorf("handover: scan automation: %w", err)
		}
		if !opts.projectAllowed(projectID) {
			continue
		}
		summary := fmt.Sprintf("Automation %s", id)
		if projectID != "" {
			summary = fmt.Sprintf("Automation %s (project %s)", id, projectID)
		}
		if autonomy != "" {
			summary += " [" + autonomy + "]"
		}
		out = append(out, discoveredItem{
			Kind:      KindAutomation,
			Ref:       id,
			Summary:   summary,
			ProjectID: projectID,
		})
	}
	return out, rows.Err()
}

func (s *Service) discoverApprovalsAndSignoffs(ctx context.Context, q sqlQuerier, opts discoveryOptions) ([]discoveredItem, error) {
	var out []discoveredItem

	// 2a. Pending two_person_request initiated by member.
	if opts.kindAllowed(KindApproval) && len(opts.ProjectFilter) == 0 {
		rows, err := q.QueryContext(ctx, `
			SELECT id, action, target, state
			FROM two_person_request
			WHERE initiator_id = ?
			  AND state IN ('pending', 'solo_delayed')
			ORDER BY initiated_at ASC, id ASC`, opts.MemberID)
		if err != nil {
			return nil, fmt.Errorf("handover: discover two_person_request: %w", err)
		}
		for rows.Next() {
			var id, action, target, state string
			if err := rows.Scan(&id, &action, &target, &state); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("handover: scan two_person_request: %w", err)
			}
			if opts.ApprovalOnlySign && action != "signing_maintenance" && action != "revoke_last_release_manager" {
				continue
			}
			out = append(out, discoveredItem{
				Kind:    KindApproval,
				Ref:     id,
				Summary: fmt.Sprintf("Pending two-person request %s (%s on %s, %s)", id, action, target, state),
			})
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// 2b. Pending approval_ref rows linked to member's messages, turns, build jobs, work orders, or side effects.
	rows, err := q.QueryContext(ctx, `
		SELECT DISTINCT
			a.id,
			COALESCE(a.category, ''),
			COALESCE(a.origin_id, ''),
			COALESCE(j.kind, ''),
			COALESCE(NULLIF(j.project_id, ''), NULLIF(th.project_id, ''), NULLIF(tth.project_id, ''), '')
		FROM approval_ref a
		LEFT JOIN message m ON m.id = a.origin_id
		LEFT JOIN thread th ON th.id = m.thread_id
		LEFT JOIN turn t ON t.id = a.origin_id
		LEFT JOIN thread tth ON tth.id = t.thread_id
		LEFT JOIN build_job j ON j.approval_ref_id = a.id OR j.id = a.origin_id
		LEFT JOIN side_effect se ON se.id = a.origin_id
		LEFT JOIN work_order wo ON wo.id = a.origin_id
		LEFT JOIN turn wt ON wt.id = wo.turn_id
		WHERE LOWER(COALESCE(a.state, '')) = 'pending'
		  AND (
		    m.sender_id = ?
		    OR t.initiator_id = ?
		    OR j.initiator_id = ?
		    OR se.initiator_id = ?
		    OR wt.initiator_id = ?
		  )
		ORDER BY a.id ASC`,
		opts.MemberID, opts.MemberID, opts.MemberID, opts.MemberID, opts.MemberID)
	if err != nil {
		return nil, fmt.Errorf("handover: discover approval_ref: %w", err)
	}
	for rows.Next() {
		var id, category, originID, jobKind, projectID string
		if err := rows.Scan(&id, &category, &originID, &jobKind, &projectID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("handover: scan approval_ref: %w", err)
		}
		if !opts.projectAllowed(projectID) {
			continue
		}
		kind := KindApproval
		summary := fmt.Sprintf("Pending approval %s", id)
		if isSignoffApproval(category, jobKind) {
			kind = KindSignoff
			summary = fmt.Sprintf("Pending release sign-off %s", id)
		}
		if !opts.kindAllowed(kind) {
			continue
		}
		if category != "" {
			summary += fmt.Sprintf(" (%s)", category)
		}
		if originID != "" {
			summary += fmt.Sprintf(" for %s", originID)
		}
		out = append(out, discoveredItem{
			Kind:      kind,
			Ref:       id,
			Summary:   summary,
			ProjectID: projectID,
		})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 2c. Held build jobs waiting for sign-off/approval without an active approval_ref row.
	jRows, err := q.QueryContext(ctx, `
		SELECT j.id, j.kind, COALESCE(j.project_id, '')
		FROM build_job j
		WHERE j.initiator_id = ?
		  AND LOWER(j.state) = 'held'
		  AND NOT EXISTS (
		    SELECT 1 FROM approval_ref a
		    WHERE (a.id = j.approval_ref_id OR a.origin_id = j.id)
		      AND LOWER(COALESCE(a.state, '')) = 'pending'
		  )
		ORDER BY j.enqueued_at ASC, j.id ASC`, opts.MemberID)
	if err != nil {
		return nil, fmt.Errorf("handover: discover held build_job sign-offs: %w", err)
	}
	for jRows.Next() {
		var jobID, jobKind, projectID string
		if err := jRows.Scan(&jobID, &jobKind, &projectID); err != nil {
			_ = jRows.Close()
			return nil, fmt.Errorf("handover: scan held build_job: %w", err)
		}
		if !opts.projectAllowed(projectID) {
			continue
		}
		kind := KindApproval
		summary := fmt.Sprintf("Held build job approval %s (%s)", jobID, jobKind)
		if jobKind == "release" || jobKind == "upload" {
			kind = KindSignoff
			summary = fmt.Sprintf("Pending release sign-off for job %s (%s)", jobID, jobKind)
		}
		if !opts.kindAllowed(kind) {
			continue
		}
		out = append(out, discoveredItem{
			Kind:      kind,
			Ref:       jobID,
			Summary:   summary,
			ProjectID: projectID,
		})
	}
	if err := jRows.Close(); err != nil {
		return nil, err
	}
	if err := jRows.Err(); err != nil {
		return nil, err
	}

	// 2d. Optional external ApprovalPort (e.g. Feishu approvals where member is sole named approver).
	if s.deps.Approvals != nil {
		ext, err := s.deps.Approvals.ListPendingApprovals(ctx, opts.MemberID)
		if err != nil {
			return nil, fmt.Errorf("handover: approval port discovery: %w", err)
		}
		for _, a := range ext {
			kind := strings.ToLower(strings.TrimSpace(a.Kind))
			if kind == "" {
				kind = KindApproval
			}
			if !opts.kindAllowed(kind) || !opts.projectAllowed(a.ProjectID) {
				continue
			}
			summary := strings.TrimSpace(a.Summary)
			if summary == "" {
				summary = fmt.Sprintf("Pending %s %s", kind, a.Ref)
			}
			out = append(out, discoveredItem{
				Kind:        kind,
				Ref:         a.Ref,
				Summary:     summary,
				ProjectID:   a.ProjectID,
				SuggestedTo: a.SuggestedTo,
			})
		}
	}

	return out, nil
}

func isSignoffApproval(category, jobKind string) bool {
	c := strings.ToLower(strings.TrimSpace(category))
	jk := strings.ToLower(strings.TrimSpace(jobKind))
	if jk == "release" || jk == "upload" {
		return true
	}
	return strings.Contains(c, "signoff") || strings.Contains(c, "sign_off") || c == "release"
}

func discoverOnDutySlotsSQL(ctx context.Context, q sqlQuerier, opts discoveryOptions) ([]discoveredItem, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, roster_id, kind, starts_at, ends_at
		FROM on_duty_slot
		WHERE member_id = ? AND ends_at > ?
		ORDER BY starts_at ASC, id ASC`, opts.MemberID, opts.NowMs)
	if err != nil {
		return nil, fmt.Errorf("handover: discover on_duty_slot: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []discoveredItem
	for rows.Next() {
		var id, rosterID, kind string
		var startsAt, endsAt int64
		if err := rows.Scan(&id, &rosterID, &kind, &startsAt, &endsAt); err != nil {
			return nil, fmt.Errorf("handover: scan on_duty_slot: %w", err)
		}
		startStr := time.UnixMilli(startsAt).UTC().Format("2006-01-02 15:04 UTC")
		endStr := time.UnixMilli(endsAt).UTC().Format("2006-01-02 15:04 UTC")
		out = append(out, discoveredItem{
			Kind:    KindOnDutySlot,
			Ref:     id,
			Summary: fmt.Sprintf("On-duty %s slot (%s to %s)", kind, startStr, endStr),
		})
	}
	return out, rows.Err()
}

func (s *Service) discoverProviderLogins(ctx context.Context, q sqlQuerier, opts discoveryOptions) ([]discoveredItem, error) {
	// Master Plan C7: provider accounts whose latest `provider.login` audit row has memberID as actor.
	rows, err := q.QueryContext(ctx, `
		SELECT pa.id, pa.vendor, COALESCE(pa.label, '')
		FROM provider_account pa
		WHERE pa.mode = 'subscription'
		  AND COALESCE(pa.enabled, 1) <> 0
		  AND (
		    SELECT a.actor
		    FROM audit a
		    WHERE a.target = pa.id
		      AND a.action IN ('provider.login', 'provider.login_completed')
		    ORDER BY a.seq DESC
		    LIMIT 1
		  ) = ?
		ORDER BY pa.id ASC`, opts.MemberID)
	if err != nil {
		return nil, fmt.Errorf("handover: discover provider logins: %w", err)
	}
	var out []discoveredItem
	for rows.Next() {
		var id, vendor, label string
		if err := rows.Scan(&id, &vendor, &label); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("handover: scan provider_account: %w", err)
		}
		display := label
		if display == "" {
			display = id
		}
		out = append(out, discoveredItem{
			Kind:    KindProviderLogin,
			Ref:     id,
			Summary: fmt.Sprintf("Provider login for %s (%s)", display, vendor),
		})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if s.deps.ProviderLogin != nil {
		ext, err := s.deps.ProviderLogin.ListProviderLogins(ctx, opts.MemberID)
		if err != nil {
			return nil, fmt.Errorf("handover: provider login port discovery: %w", err)
		}
		for _, p := range ext {
			display := p.Label
			if display == "" {
				display = p.AccountID
			}
			out = append(out, discoveredItem{
				Kind:    KindProviderLogin,
				Ref:     p.AccountID,
				Summary: fmt.Sprintf("Provider login for %s (%s)", display, p.Vendor),
			})
		}
	}
	return out, nil
}

func discoverWallPairingsSQL(ctx context.Context, q sqlQuerier, opts discoveryOptions) ([]discoveredItem, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, COALESCE(name, ''), COALESCE(scope, 'all'), COALESCE(mode, 'full')
		FROM wall_device
		WHERE paired_by = ?
		  AND token_hash IS NOT NULL
		  AND token_hash <> ''
		ORDER BY id ASC`, opts.MemberID)
	if err != nil {
		return nil, fmt.Errorf("handover: discover wall pairings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []discoveredItem
	for rows.Next() {
		var id, name, scope, mode string
		if err := rows.Scan(&id, &name, &scope, &mode); err != nil {
			return nil, fmt.Errorf("handover: scan wall_device: %w", err)
		}
		display := name
		if display == "" {
			display = id
		}
		out = append(out, discoveredItem{
			Kind:    KindWallPairing,
			Ref:     id,
			Summary: fmt.Sprintf("Wall pairing %s (scope %s, mode %s)", display, scope, mode),
		})
	}
	return out, rows.Err()
}

func discoverLocksSQL(ctx context.Context, q sqlQuerier, opts discoveryOptions) ([]discoveredItem, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT l.resource, l.holder_turn_id, COALESCE(th.project_id, '')
		FROM lock l
		JOIN turn t ON t.id = l.holder_turn_id
		LEFT JOIN thread th ON th.id = t.thread_id
		WHERE t.initiator_id = ?
		  AND l.holder_turn_id IS NOT NULL
		  AND l.holder_turn_id <> ''
		ORDER BY l.resource ASC`, opts.MemberID)
	if err != nil {
		return nil, fmt.Errorf("handover: discover locks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []discoveredItem
	for rows.Next() {
		var resource, turnID, projectID string
		if err := rows.Scan(&resource, &turnID, &projectID); err != nil {
			return nil, fmt.Errorf("handover: scan lock: %w", err)
		}
		if !opts.projectAllowed(projectID) {
			continue
		}
		out = append(out, discoveredItem{
			Kind:      KindLock,
			Ref:       resource,
			Summary:   fmt.Sprintf("Held lock %s (turn %s)", resource, turnID),
			ProjectID: projectID,
		})
	}
	return out, rows.Err()
}

func (s *Service) discoverDevinfoRecipients(ctx context.Context, prof memberProfile, opts discoveryOptions) ([]discoveredItem, error) {
	if s.deps.Devinfo == nil {
		return nil, nil
	}

	wasOrIsRM := hasRoleInSlice(opts.RevokedGrants, identity.RoleReleaseManager)
	if !wasOrIsRM && s.deps.Policy != nil {
		if ok, err := s.deps.Policy.Allow(ctx, opts.MemberID, "release.sign_off", identity.ScopeAll); err == nil && ok {
			wasOrIsRM = true
		}
	}

	recs, err := s.deps.Devinfo.FindRecipientsForMember(ctx, prof.ID, prof.GitHubLogin)
	if err != nil {
		return nil, fmt.Errorf("handover: discover devinfo recipients: %w", err)
	}
	var out []discoveredItem
	for _, r := range recs {
		// Include if they held/hold release_manager OR the recipient entry explicitly records role release_manager.
		if !wasOrIsRM && !strings.EqualFold(r.Role, string(identity.RoleReleaseManager)) {
			continue
		}
		ref := strings.TrimSpace(r.Name)
		if ref == "" {
			ref = strings.TrimSpace(r.Age)
		}
		if ref == "" {
			continue
		}
		out = append(out, discoveredItem{
			Kind:    KindDevinfoRecipient,
			Ref:     ref,
			Summary: fmt.Sprintf("Devinfo age recipient %s (run Remove a release manager wizard)", ref),
		})
	}
	return out, nil
}

func (s *Service) discoverFeishuGroups(ctx context.Context, q sqlQuerier, prof memberProfile, opts discoveryOptions) ([]discoveredItem, error) {
	if s.deps.FeishuGroups == nil {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id, name, feishu_group_id
		FROM project
		WHERE feishu_group_id IS NOT NULL AND feishu_group_id <> ''
		ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("handover: discover project feishu groups: %w", err)
	}
	var projGroups []ProjectFeishuGroup
	for rows.Next() {
		var pg ProjectFeishuGroup
		if err := rows.Scan(&pg.ProjectID, &pg.ProjectName, &pg.ChatID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("handover: scan project feishu group: %w", err)
		}
		if !opts.projectAllowed(pg.ProjectID) {
			continue
		}
		projGroups = append(projGroups, pg)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(projGroups) == 0 {
		return nil, nil
	}

	groups, err := s.deps.FeishuGroups.ListAdministeredGroups(ctx, prof.ID, prof.FeishuOpenID, projGroups)
	if err != nil {
		return nil, fmt.Errorf("handover: feishu group port discovery: %w", err)
	}
	var out []discoveredItem
	for _, g := range groups {
		if !opts.projectAllowed(g.ProjectID) {
			continue
		}
		label := g.GroupName
		if label == "" {
			label = g.ChatID
		}
		summary := fmt.Sprintf("Feishu group %s", label)
		if g.ProjectName != "" {
			summary = fmt.Sprintf("Feishu group %s for project %s", label, g.ProjectName)
		} else if g.ProjectID != "" {
			summary = fmt.Sprintf("Feishu group %s for project %s", label, g.ProjectID)
		}
		out = append(out, discoveredItem{
			Kind:      KindFeishuGroup,
			Ref:       g.ChatID,
			Summary:   summary,
			ProjectID: g.ProjectID,
		})
	}
	return out, nil
}

func discoverBuildNodesSQL(ctx context.Context, q sqlQuerier, opts discoveryOptions) ([]discoveredItem, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, name, os, state
		FROM build_nodes
		WHERE owner_member_id = ?
		  AND state <> 'revoked'
		ORDER BY id ASC`, opts.MemberID)
	if err != nil {
		return nil, fmt.Errorf("handover: discover build_nodes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []discoveredItem
	for rows.Next() {
		var id, name, osStr, state string
		if err := rows.Scan(&id, &name, &osStr, &state); err != nil {
			return nil, fmt.Errorf("handover: scan build_nodes: %w", err)
		}
		out = append(out, discoveredItem{
			Kind:    KindBuildNode,
			Ref:     id,
			Summary: fmt.Sprintf("Build node %s (%s, %s)", name, osStr, state),
		})
	}
	return out, rows.Err()
}

func (s *Service) defaultSuggestedAssignee(ctx context.Context, startedBy, leavingMemberID string) string {
	sb := strings.TrimSpace(startedBy)
	if sb != "" && sb != leavingMemberID && sb != "system" && sb != "guildhall-hub" {
		if s.deps.Policy == nil {
			return sb
		}
		if actor, err := s.deps.Policy.LoadActor(ctx, sb); err == nil && actor.EffectiveStatus() == "active" {
			return sb
		}
	}
	if s.deps.Policy != nil {
		if admins, err := s.deps.Policy.ListActiveAdminIDs(ctx); err == nil {
			for _, id := range admins {
				if id != leavingMemberID {
					return id
				}
			}
		}
	}
	return ""
}

func (s *Service) findProjectLeadSuggestion(ctx context.Context, q sqlQuerier, projectID, leavingMemberID string) string {
	if s.deps.Policy == nil || projectID == "" {
		return ""
	}
	rows, err := q.QueryContext(ctx, `
		SELECT pm.member_id
		FROM project_member pm
		JOIN member m ON m.id = pm.member_id
		WHERE pm.project_id = ?
		  AND pm.member_id <> ?
		  AND m.status = 'active'
		ORDER BY pm.member_id ASC`, projectID, leavingMemberID)
	if err != nil {
		return ""
	}
	var candidates []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return ""
		}
		candidates = append(candidates, id)
	}
	_ = rows.Close()
	scope := "project:" + projectID
	for _, cid := range candidates {
		if ok, err := s.deps.Policy.Allow(ctx, cid, "project.approve", scope); err == nil && ok {
			return cid
		}
	}
	return ""
}

func hasRoleInSlice(grants []identity.RoleGrant, role identity.Role) bool {
	for _, g := range grants {
		if g.Role == role {
			return true
		}
	}
	return false
}
