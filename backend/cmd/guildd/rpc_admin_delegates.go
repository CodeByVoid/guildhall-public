package main

import (
	"context"
	"fmt"
	"strings"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ---------- Alerts (WP-182) ----------

func (h *adminServiceHandler) ListAlerts(ctx context.Context, req *v1.ListAlertsRequest) (*v1.ListAlertsResponse, error) {
	return h.alerts.ListAlerts(ctx, req)
}

func (h *adminServiceHandler) AckAlert(ctx context.Context, req *v1.AckAlertRequest) (*v1.AckAlertResponse, error) {
	return h.alerts.AckAlert(ctx, req)
}

func (h *adminServiceHandler) AssignAlert(ctx context.Context, req *v1.AssignAlertRequest) (*v1.AssignAlertResponse, error) {
	return h.alerts.AssignAlert(ctx, req)
}

func (h *adminServiceHandler) ResolveAlert(ctx context.Context, req *v1.ResolveAlertRequest) (*v1.ResolveAlertResponse, error) {
	return h.alerts.ResolveAlert(ctx, req)
}

// ---------- On-duty (WP-182) ----------

func (h *adminServiceHandler) GetOnDutyRoster(ctx context.Context, req *v1.GetOnDutyRosterRequest) (*v1.GetOnDutyRosterResponse, error) {
	return h.onduty.GetOnDutyRoster(ctx, req)
}

func (h *adminServiceHandler) SaveOnDutyRoster(ctx context.Context, req *v1.SaveOnDutyRosterRequest) (*v1.SaveOnDutyRosterResponse, error) {
	return h.onduty.SaveOnDutyRoster(ctx, req)
}

// ---------- Handover (WP-183) ----------

func (h *adminServiceHandler) GetHandover(ctx context.Context, req *v1.GetHandoverRequest) (*v1.GetHandoverResponse, error) {
	return h.handover.GetHandover(ctx, req)
}

func (h *adminServiceHandler) ResolveHandoverItem(ctx context.Context, req *v1.ResolveHandoverItemRequest) (*v1.ResolveHandoverItemResponse, error) {
	return h.handover.ResolveHandoverItem(ctx, req)
}

// ---------- Members & Ownership (WP-181) ----------

func (h *adminServiceHandler) ListMembers(ctx context.Context, req *v1.AdminServiceListMembersRequest) (*v1.AdminServiceListMembersResponse, error) {
	return h.members.ListMembers(ctx, req)
}

func (h *adminServiceHandler) ProvisionMember(ctx context.Context, req *v1.ProvisionMemberRequest) (*v1.ProvisionMemberResponse, error) {
	return h.members.ProvisionMember(ctx, req)
}

func (h *adminServiceHandler) UpdateMember(ctx context.Context, req *v1.UpdateMemberRequest) (*v1.UpdateMemberResponse, error) {
	return h.members.UpdateMember(ctx, req)
}

func (h *adminServiceHandler) ReactivateMember(ctx context.Context, req *v1.ReactivateMemberRequest) (*v1.ReactivateMemberResponse, error) {
	return h.members.ReactivateMember(ctx, req)
}

func (h *adminServiceHandler) StartOwnershipTransfer(ctx context.Context, req *v1.StartOwnershipTransferRequest) (*v1.StartOwnershipTransferResponse, error) {
	return h.members.StartOwnershipTransfer(ctx, req)
}

func (h *adminServiceHandler) AcceptOwnershipTransfer(ctx context.Context, req *v1.AcceptOwnershipTransferRequest) (*v1.AcceptOwnershipTransferResponse, error) {
	return h.members.AcceptOwnershipTransfer(ctx, req)
}

// ---------- Privacy & Diagnostics (WP-185, WP-186) ----------

func (h *adminServiceHandler) PublishPrivacyNotice(ctx context.Context, req *v1.PublishPrivacyNoticeRequest) (*v1.PublishPrivacyNoticeResponse, error) {
	return h.privacy.PublishPrivacyNotice(ctx, req)
}

func (h *adminServiceHandler) GetDiagnosticsPolicy(ctx context.Context, req *v1.GetDiagnosticsPolicyRequest) (*v1.GetDiagnosticsPolicyResponse, error) {
	return h.diagnostics.GetDiagnosticsPolicy(ctx, req)
}

func (h *adminServiceHandler) SetDiagnosticsPolicy(ctx context.Context, req *v1.SetDiagnosticsPolicyRequest) (*v1.SetDiagnosticsPolicyResponse, error) {
	return h.diagnostics.SetDiagnosticsPolicy(ctx, req)
}

func (h *adminServiceHandler) ListClientErrors(ctx context.Context, req *v1.ListClientErrorsRequest) (*v1.ListClientErrorsResponse, error) {
	return h.diagnostics.ListClientErrors(ctx, req)
}

// ---------- Cloud Runners (WP-191, WP-503) ----------

func (h *adminServiceHandler) ListCloudRunners(ctx context.Context, req *v1.ListCloudRunnersRequest) (*v1.ListCloudRunnersResponse, error) {
	return h.cloud.ListCloudRunners(ctx, req)
}

func (h *adminServiceHandler) SaveCloudRunner(ctx context.Context, req *v1.SaveCloudRunnerRequest) (*v1.SaveCloudRunnerResponse, error) {
	return h.cloud.SaveCloudRunner(ctx, req)
}

func (h *adminServiceHandler) SetCloudRunnerEnabled(ctx context.Context, req *v1.SetCloudRunnerEnabledRequest) (*v1.SetCloudRunnerEnabledResponse, error) {
	return h.cloud.SetCloudRunnerEnabled(ctx, req)
}

func (h *adminServiceHandler) TestCloudRunner(ctx context.Context, req *v1.TestCloudRunnerRequest) (*v1.TestCloudRunnerResponse, error) {
	return h.cloud.TestCloudRunner(ctx, req)
}

func (h *adminServiceHandler) DeleteCloudRunner(ctx context.Context, req *v1.DeleteCloudRunnerRequest) (*v1.DeleteCloudRunnerResponse, error) {
	return h.cloud.DeleteCloudRunner(ctx, req)
}

// ---------- Archive Remote & Backups (WP-124, WP-189) ----------

func (h *adminServiceHandler) GetArchiveRemote(ctx context.Context, req *v1.GetArchiveRemoteRequest) (*v1.GetArchiveRemoteResponse, error) {
	return h.archRemote.GetArchiveRemote(ctx, req)
}

func (h *adminServiceHandler) SaveArchiveRemote(ctx context.Context, req *v1.SaveArchiveRemoteRequest) (*v1.SaveArchiveRemoteResponse, error) {
	return h.archRemote.SaveArchiveRemote(ctx, req)
}

func (h *adminServiceHandler) TestArchiveRemote(ctx context.Context, req *v1.TestArchiveRemoteRequest) (*v1.TestArchiveRemoteResponse, error) {
	return h.archRemote.TestArchiveRemote(ctx, req)
}

func (h *adminServiceHandler) ListBackupTargets(ctx context.Context, req *v1.ListBackupTargetsRequest) (*v1.ListBackupTargetsResponse, error) {
	return h.backup.ListBackupTargets(ctx, req)
}

func (h *adminServiceHandler) SaveBackupTarget(ctx context.Context, req *v1.SaveBackupTargetRequest) (*v1.SaveBackupTargetResponse, error) {
	return h.backup.SaveBackupTarget(ctx, req)
}

func (h *adminServiceHandler) DeleteBackupTarget(ctx context.Context, req *v1.DeleteBackupTargetRequest) (*v1.DeleteBackupTargetResponse, error) {
	return h.backup.DeleteBackupTarget(ctx, req)
}

func (h *adminServiceHandler) TestBackupTarget(ctx context.Context, req *v1.TestBackupTargetRequest) (*v1.TestBackupTargetResponse, error) {
	return h.backup.TestBackupTarget(ctx, req)
}

func (h *adminServiceHandler) RunBackupTest(ctx context.Context, req *v1.RunBackupTestRequest) (*v1.RunBackupTestResponse, error) {
	return h.backup.RunBackupTest(ctx, req)
}

func (h *adminServiceHandler) RunRestoreTest(ctx context.Context, req *v1.RunRestoreTestRequest) (*v1.RunRestoreTestResponse, error) {
	return h.backup.RunRestoreTest(ctx, req)
}

func (h *adminServiceHandler) ListBackups(ctx context.Context, req *v1.ListBackupsRequest) (*v1.ListBackupsResponse, error) {
	return h.backup.ListBackups(ctx, req)
}

func (h *adminServiceHandler) RunBackupNow(ctx context.Context, req *v1.RunBackupNowRequest) (*v1.RunBackupNowResponse, error) {
	return h.backup.RunBackupNow(ctx, req)
}

// ---------- Scheduler (WP-125) ----------

func (h *adminServiceHandler) ListMissedJobs(ctx context.Context, req *v1.ListMissedJobsRequest) (*v1.ListMissedJobsResponse, error) {
	return h.sched.ListMissedJobs(ctx, req)
}

func (h *adminServiceHandler) RunMissedJob(ctx context.Context, req *v1.RunMissedJobRequest) (*v1.RunMissedJobResponse, error) {
	return h.sched.RunMissedJob(ctx, req)
}

// ---------- Wall Devices (WP-304, WP-320) ----------

func (h *adminServiceHandler) ListWalls(ctx context.Context, req *v1.ListWallsRequest) (*v1.ListWallsResponse, error) {
	return h.wall.ListWalls(ctx, req)
}

func (h *adminServiceHandler) UpdateWall(ctx context.Context, req *v1.UpdateWallRequest) (*v1.UpdateWallResponse, error) {
	return h.wall.UpdateWall(ctx, req)
}

func (h *adminServiceHandler) RevokeWall(ctx context.Context, req *v1.RevokeWallRequest) (*v1.RevokeWallResponse, error) {
	return h.wall.RevokeWall(ctx, req)
}

// ---------- Build Nodes (WP-115, WP-190) ----------

func (h *adminServiceHandler) requireNodesMgr() error {
	if h.daemon.services.nodesMgr == nil {
		return api.NewError(connect.CodeFailedPrecondition, api.ReasonSecretsLocked, "secrets store is locked; admin keychain unlock required")
	}
	return nil
}

func (h *adminServiceHandler) CreateBuildNodeToken(ctx context.Context, req *v1.CreateBuildNodeTokenRequest) (*v1.CreateBuildNodeTokenResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if err := h.requireNodesMgr(); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	resp, err := h.daemon.services.nodesMgr.CreateBuildNodeToken(ctx, sess.MemberID, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) ListBuildNodes(ctx context.Context, req *v1.ListBuildNodesRequest) (*v1.ListBuildNodesResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if err := h.requireNodesMgr(); err != nil {
		return nil, err
	}
	return h.daemon.services.nodesMgr.ListBuildNodes(ctx, req)
}

func (h *adminServiceHandler) GetBuildNode(ctx context.Context, req *v1.GetBuildNodeRequest) (*v1.GetBuildNodeResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if err := h.requireNodesMgr(); err != nil {
		return nil, err
	}
	return h.daemon.services.nodesMgr.GetBuildNode(ctx, req)
}

func (h *adminServiceHandler) UpdateBuildNode(ctx context.Context, req *v1.UpdateBuildNodeRequest) (*v1.UpdateBuildNodeResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if err := h.requireNodesMgr(); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	resp, err := h.daemon.services.nodesMgr.UpdateBuildNode(ctx, sess.MemberID, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) SetNodeTrustedSigning(ctx context.Context, req *v1.SetNodeTrustedSigningRequest) (*v1.SetNodeTrustedSigningResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if err := h.requireNodesMgr(); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	resp, err := h.daemon.services.nodesMgr.SetNodeTrustedSigning(ctx, sess.MemberID, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) DrainBuildNode(ctx context.Context, req *v1.DrainBuildNodeRequest) (*v1.DrainBuildNodeResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if err := h.requireNodesMgr(); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	resp, err := h.daemon.services.nodesMgr.DrainBuildNode(ctx, sess.MemberID, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) RevokeBuildNode(ctx context.Context, req *v1.RevokeBuildNodeRequest) (*v1.RevokeBuildNodeResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if err := h.requireNodesMgr(); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	resp, err := h.daemon.services.nodesMgr.RevokeBuildNode(ctx, sess.MemberID, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) DeleteBuildNode(ctx context.Context, req *v1.DeleteBuildNodeRequest) (*v1.DeleteBuildNodeResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if err := h.requireNodesMgr(); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	resp, err := h.daemon.services.nodesMgr.DeleteBuildNode(ctx, sess.MemberID, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

// ---------- Audit Query (WP-018) ----------

func (h *adminServiceHandler) QueryAudit(ctx context.Context, req *v1.QueryAuditRequest) (*v1.QueryAuditResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if req.GetIncludeSecurity() {
		if err := api.RequireRole(ctx, h.roles, identity.RoleSuperAdmin, identity.ScopeAll); err != nil {
			return nil, err
		}
	}
	limit := int(req.GetPageSize())
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var conds []string
	var args []any
	if actor := req.GetActor(); actor != "" {
		conds = append(conds, "actor = ?")
		args = append(args, actor)
	}
	if target := req.GetTarget(); target != "" {
		conds = append(conds, "target = ?")
		args = append(args, target)
	}
	if actions := req.GetAction(); len(actions) > 0 {
		ph := make([]string, len(actions))
		for i, a := range actions {
			ph[i] = "?"
			args = append(args, a)
		}
		conds = append(conds, "action IN ("+strings.Join(ph, ",")+")")
	}
	if tr := req.GetTime(); tr != nil {
		if tr.GetFrom() > 0 {
			conds = append(conds, "at >= ?")
			args = append(args, tr.GetFrom())
		}
		if tr.GetTo() > 0 {
			conds = append(conds, "at <= ?")
			args = append(args, tr.GetTo())
		}
	}
	query := `SELECT seq, COALESCE(at,0), COALESCE(actor,''), COALESCE(action,''), COALESCE(target,''), COALESCE(details,'{}'), hash FROM audit`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY seq DESC LIMIT ?"
	args = append(args, limit)

	var out []*v1.AuditRecord
	err := h.daemon.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var row v1.AuditRecord
			if err := rows.Scan(&row.Seq, &row.At, &row.Actor, &row.Action, &row.Target, &row.DetailsJson, &row.Hash); err != nil {
				return err
			}
			out = append(out, &row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("query audit: %v", err))
	}
	return &v1.QueryAuditResponse{Records: out, ChainVerified: true}, nil
}

// ---------- Cleanup (WP-123) ----------

func (h *adminServiceHandler) GetCleanupPolicy(ctx context.Context, _ *v1.GetCleanupPolicyRequest) (*v1.GetCleanupPolicyResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	rec, err := h.daemon.services.cleanupMgr.GetCleanupPolicy(ctx)
	if err != nil {
		return nil, err
	}
	return &v1.GetCleanupPolicyResponse{
		Policy: &v1.CleanupPolicy{
			Yaml:      rec.YAML,
			Version:   rec.Version,
			UpdatedBy: rec.UpdatedBy,
		},
	}, nil
}

func (h *adminServiceHandler) UpdateCleanupPolicy(ctx context.Context, req *v1.UpdateCleanupPolicyRequest) (*v1.UpdateCleanupPolicyResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	rec, err := h.daemon.services.cleanupMgr.UpdateCleanupPolicy(ctx, sess.MemberID, req.GetYaml(), req.GetExpectedVersion())
	if err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.UpdateCleanupPolicyResponse{
		Policy: &v1.CleanupPolicy{
			Yaml:      rec.YAML,
			Version:   rec.Version,
			UpdatedBy: rec.UpdatedBy,
		},
	}, nil
}

func (h *adminServiceHandler) ListCleanupRuns(ctx context.Context, req *v1.ListCleanupRunsRequest) (*v1.ListCleanupRunsResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	runs, nextTok, err := h.daemon.services.cleanupMgr.ListCleanupRuns(ctx, 50, req.GetPageToken())
	if err != nil {
		return nil, err
	}
	out := make([]*v1.CleanupRun, 0, len(runs))
	for _, r := range runs {
		var ended *int64
		if r.EndedAt != nil {
			ms := r.EndedAt.UTC().UnixMilli()
			ended = proto.Int64(ms)
		}
		out = append(out, &v1.CleanupRun{
			Id:         r.ID,
			Level:      int32(r.Level),
			Trigger:    r.Trigger,
			StartedAt:  r.StartedAt.UTC().UnixMilli(),
			EndedAt:    ended,
			FreedBytes: int64(r.FreedBytes), //nolint:gosec // disk byte count fits int64
			Items:      int32(len(r.Items)), //nolint:gosec // cleanup item count fits int32
			Errors:     r.Errors,
		})
	}
	return &v1.ListCleanupRunsResponse{Runs: out, NextPageToken: nextTok}, nil
}
