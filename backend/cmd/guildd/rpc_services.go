package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/archive"
	archiveremote "github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/automation"
	"github.com/CodeByVoid/guildhall/backend/internal/backlog"
	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	backuptargets "github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/checklist"
	"github.com/CodeByVoid/guildhall/backend/internal/cloudrunner"
	"github.com/CodeByVoid/guildhall/backend/internal/devaccounts"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/diagnostics"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/library"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/preview"
	"github.com/CodeByVoid/guildhall/backend/internal/privacy"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/release"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
	"github.com/CodeByVoid/guildhall/backend/internal/wall"
)

// registerAllHubRPCServices mounts all 22 hub Connect services on api.Server (ADR 0475).
// The sole non-mounted generated service is InternalSignerService, which runs in the separate
// `guild-signer` process over a Unix domain socket under user `guildsign` (Master Plan R9, ADR 0285).
func (d *daemon) registerAllHubRPCServices(srv *api.Server, roles api.RoleChecker) {
	authHandler := identity.NewAuthHandler(d.identitySvc)
	provAdmin := providers.NewAdminHandler(d.providersSvc, providerAdminAuth{roles: roles})
	polAdmin := policy.NewAdminHandler(d.policyEng)
	tpAdmin := twoperson.NewAdminHandler(d.twoPersonMgr)

	s := d.services
	var (
		alertsAdmin     *alerts.AdminHandler
		ondutyAdmin     *onduty.AdminHandler
		handoverAdmin   *handover.AdminHandler
		membersAdmin    *members.AdminHandler
		privacyMe       *privacy.MeHandler
		privacyAdmin    *privacy.AdminHandler
		diagHandler     *diagnostics.DiagnosticsHandler
		diagMe          *diagnostics.MeHandler
		diagAdmin       *diagnostics.AdminHandler
		cloudAdmin      *cloudrunner.AdminHandler
		archRemoteAdmin *archiveremote.AdminHandler
		backupAdmin     *backup.AdminHandler
		schedAdmin      *scheduler.AdminHandler
		wallAdmin       *wall.AdminHandler
		ledgerAdmin     *ledger.AdminHandler
		devinfoSigning  *devinfo.SigningHandler
		devacctSigning  *devaccounts.SigningHandler
		checkSigning    *checklist.SigningHandler
		releaseSigning  *release.SigningHandler
		winSigning      *signer.WindowsSigningHandler
		threadSignOff   *release.ThreadSignOffHandler
		previewRPC      *preview.RPCHandler
	)
	if s != nil {
		alertsAdmin = alerts.NewAdminHandler(s.alertsSvc)
		ondutyAdmin = onduty.NewAdminHandler(s.ondutySvc)
		handoverAdmin = handover.NewAdminHandler(s.handoverSvc)
		membersAdmin = members.NewAdminHandler(s.membersSvc)
		privacyMe = privacy.NewMeHandler(s.privacySvc)
		privacyAdmin = privacy.NewAdminHandler(s.privacySvc)
		diagHandler = diagnostics.NewDiagnosticsHandler(s.diagnosticsSvc)
		diagMe = diagnostics.NewMeHandler(s.diagnosticsSvc)
		diagAdmin = diagnostics.NewAdminHandler(s.diagnosticsSvc)
		cloudAdmin = cloudrunner.NewAdminHandler(s.cloudRunnerSvc)
		archRemoteAdmin = archiveremote.NewAdminHandler(s.archiveRemoteSvc)
		backupAdmin = backup.NewAdminHandler(s.backupMgr)
		schedAdmin = scheduler.NewAdminHandler(s.sched, schedAdminAuth{roles: roles})
		wallAdmin = wall.NewAdminHandler(s.wallSvc)
		ledgerAdmin = ledger.NewAdminHandler(s.ledgerSvc)
		devinfoSigning = devinfo.NewSigningHandler(s.devinfoSvc)
		devacctSigning = devaccounts.NewSigningHandler(s.devAccountsSvc)
		checkSigning = checklist.NewSigningHandler(s.checklistSvc)
		releaseSigning = release.NewSigningHandler(s.releaseSvc)
		winSigning = signer.NewWindowsSigningHandler(s.winSignSvc)
		threadSignOff = release.NewThreadSignOffHandler(s.releaseSvc)
		previewRPC = preview.NewRPCHandler(s.previewSvc, d.identitySvc)
	}

	srv.RegisterAuthService(authHandler)
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterMeServiceHandler(cs, &meServiceHandler{
			auth:    authHandler,
			privacy: privacyMe,
			diagMe:  diagMe,
		})
		guildhallv1connect.RegisterAdminServiceHandler(cs, &adminServiceHandler{
			daemon:      d,
			roles:       roles,
			auth:        authHandler,
			prov:        provAdmin,
			pol:         polAdmin,
			tp:          tpAdmin,
			alerts:      alertsAdmin,
			onduty:      ondutyAdmin,
			handover:    handoverAdmin,
			members:     membersAdmin,
			privacy:     privacyAdmin,
			diagnostics: diagAdmin,
			cloud:       cloudAdmin,
			archRemote:  archRemoteAdmin,
			backup:      backupAdmin,
			sched:       schedAdmin,
			wall:        wallAdmin,
			ledger:      ledgerAdmin,
		})
		guildhallv1connect.RegisterProjectServiceHandler(cs, &projectServiceHandler{store: d.store, audit: d.auditLog, roles: roles})
		guildhallv1connect.RegisterRunServiceHandler(cs, &runServiceHandler{store: d.store})
		guildhallv1connect.RegisterSearchServiceHandler(cs, &searchServiceHandler{store: d.store})
		guildhallv1connect.RegisterNotificationServiceHandler(cs, &notificationServiceHandler{
			store:   d.store,
			preview: previewRPC,
		})
		var activeProf, detectedProf string
		if d.profMgr != nil {
			cur := d.profMgr.Resolved()
			activeProf = string(cur.Name)
			detectedProf = string(cur.Auto)
		}
		guildhallv1connect.RegisterSetupServiceHandler(cs, &setupServiceHandler{
			store:         d.store,
			audit:         d.auditLog,
			roles:         roles,
			activeProfile: activeProf,
			detectedProf:  detectedProf,
		})

		if s != nil {
			guildhallv1connect.RegisterArchiveServiceHandler(cs, archive.NewHandler(s.archiveSvc))
			guildhallv1connect.RegisterAutomationServiceHandler(cs, automation.NewHandler(s.automationSvc))
			guildhallv1connect.RegisterBacklogServiceHandler(cs, backlog.NewHandler(s.backlogSvc, d.identitySvc))
			guildhallv1connect.RegisterBriefServiceHandler(cs, reports.NewBriefHandler(s.reportsSvc))
			guildhallv1connect.RegisterBuildServiceHandler(cs, buildq.NewConnectHandler(s.buildQueue))
			guildhallv1connect.RegisterDailyLogServiceHandler(cs, ledger.NewDailyLogHandler(s.ledgerSvc))
			guildhallv1connect.RegisterDiagnosticsServiceHandler(cs, diagHandler)
			guildhallv1connect.RegisterLedgerServiceHandler(cs, ledger.NewLedgerHandler(s.ledgerSvc))
			guildhallv1connect.RegisterLibraryServiceHandler(cs, library.NewHandler(s.librarySvc))
			guildhallv1connect.RegisterSettingsServiceHandler(cs, settings.NewHandler(s.settingsReg))
			guildhallv1connect.RegisterTeamServiceHandler(cs, reports.NewTeamHandler(s.reportsSvc))
			guildhallv1connect.RegisterWallServiceHandler(cs, wall.NewWallHandler(s.wallSvc))
			guildhallv1connect.RegisterThreadServiceHandler(cs, &compositeThreadHandler{
				Service: s.relaySvc,
				signOff: threadSignOff,
			})
			guildhallv1connect.RegisterSigningServiceHandler(cs, &compositeSigningHandler{
				devinfo:     devinfoSigning,
				devaccounts: devacctSigning,
				checklist:   checkSigning,
				release:     releaseSigning,
				winSign:     winSigning,
			})
		}
	})
}

type schedAdminAuth struct{ roles api.RoleChecker }

func (a schedAdminAuth) RequireAdmin(ctx context.Context, sess identity.Session) error {
	if sess.MemberID == "" {
		return api.ErrUnauthenticated(api.ReasonTokenExpired, "authentication required")
	}
	return api.RequireRole(ctx, a.roles, identity.RoleAdmin, identity.ScopeAll)
}

// ---------- Composite ThreadServiceHandler (relay + release sign-off) ----------

type compositeThreadHandler struct {
	*relay.Service
	signOff *release.ThreadSignOffHandler
}

var _ guildhallv1connect.ThreadServiceHandler = (*compositeThreadHandler)(nil)

func (h *compositeThreadHandler) SignOffRelease(ctx context.Context, req *v1.SignOffReleaseRequest) (*v1.SignOffReleaseResponse, error) {
	if h.signOff != nil {
		return h.signOff.SignOffRelease(ctx, req)
	}
	return h.Service.SignOffRelease(ctx, req)
}

// ---------- Composite SigningServiceHandler (devinfo + devaccounts + checklist + release + windows signer) ----------

type compositeSigningHandler struct {
	guildhallv1connect.UnimplementedSigningServiceHandler
	devinfo     *devinfo.SigningHandler
	devaccounts *devaccounts.SigningHandler
	checklist   *checklist.SigningHandler
	release     *release.SigningHandler
	winSign     *signer.WindowsSigningHandler
}

var _ guildhallv1connect.SigningServiceHandler = (*compositeSigningHandler)(nil)

func (h *compositeSigningHandler) UseLatestDevinfo(ctx context.Context, req *v1.UseLatestDevinfoRequest) (*v1.UseLatestDevinfoResponse, error) {
	return h.devinfo.UseLatestDevinfo(ctx, req)
}

func (h *compositeSigningHandler) GetSigningOverview(ctx context.Context, req *v1.GetSigningOverviewRequest) (*v1.GetSigningOverviewResponse, error) {
	return h.devinfo.GetSigningOverview(ctx, req)
}

func (h *compositeSigningHandler) ListRecipients(ctx context.Context, req *v1.ListRecipientsRequest) (*v1.ListRecipientsResponse, error) {
	return h.devinfo.ListRecipients(ctx, req)
}

func (h *compositeSigningHandler) ListDeveloperAccounts(ctx context.Context, req *v1.ListDeveloperAccountsRequest) (*v1.ListDeveloperAccountsResponse, error) {
	return h.devaccounts.ListDeveloperAccounts(ctx, req)
}

func (h *compositeSigningHandler) SaveDeveloperAccount(ctx context.Context, req *v1.SaveDeveloperAccountRequest) (*v1.SaveDeveloperAccountResponse, error) {
	return h.devaccounts.SaveDeveloperAccount(ctx, req)
}

func (h *compositeSigningHandler) CheckDeveloperAccount(ctx context.Context, req *v1.CheckDeveloperAccountRequest) (*v1.CheckDeveloperAccountResponse, error) {
	return h.devaccounts.CheckDeveloperAccount(ctx, req)
}

func (h *compositeSigningHandler) ConfirmDeveloperAccount(ctx context.Context, req *v1.ConfirmDeveloperAccountRequest) (*v1.ConfirmDeveloperAccountResponse, error) {
	return h.devaccounts.ConfirmDeveloperAccount(ctx, req)
}

func (h *compositeSigningHandler) GetDevinfoRemote(ctx context.Context, req *v1.GetDevinfoRemoteRequest) (*v1.GetDevinfoRemoteResponse, error) {
	return h.devaccounts.GetDevinfoRemote(ctx, req)
}

func (h *compositeSigningHandler) SaveDevinfoRemote(ctx context.Context, req *v1.SaveDevinfoRemoteRequest) (*v1.SaveDevinfoRemoteResponse, error) {
	return h.devaccounts.SaveDevinfoRemote(ctx, req)
}

func (h *compositeSigningHandler) TestDevinfoRemote(ctx context.Context, req *v1.TestDevinfoRemoteRequest) (*v1.TestDevinfoRemoteResponse, error) {
	return h.devaccounts.TestDevinfoRemote(ctx, req)
}

func (h *compositeSigningHandler) StartChecklist(ctx context.Context, req *v1.StartChecklistRequest) (*v1.StartChecklistResponse, error) {
	return h.checklist.StartChecklist(ctx, req)
}

func (h *compositeSigningHandler) GetChecklist(ctx context.Context, req *v1.GetChecklistRequest) (*v1.GetChecklistResponse, error) {
	return h.checklist.GetChecklist(ctx, req)
}

func (h *compositeSigningHandler) UpdateChecklistStep(ctx context.Context, req *v1.UpdateChecklistStepRequest) (*v1.UpdateChecklistStepResponse, error) {
	return h.checklist.UpdateChecklistStep(ctx, req)
}

func (h *compositeSigningHandler) StartSigningMaintenance(ctx context.Context, req *v1.StartSigningMaintenanceRequest) (*v1.StartSigningMaintenanceResponse, error) {
	return h.release.StartSigningMaintenance(ctx, req)
}

func (h *compositeSigningHandler) ListCredentialExpiries(ctx context.Context, req *v1.ListCredentialExpiriesRequest) (*v1.ListCredentialExpiriesResponse, error) {
	return h.release.ListCredentialExpiries(ctx, req)
}

func (h *compositeSigningHandler) GetWindowsSigningProvider(ctx context.Context, req *v1.GetWindowsSigningProviderRequest) (*v1.GetWindowsSigningProviderResponse, error) {
	return h.winSign.GetWindowsSigningProvider(ctx, req)
}

func (h *compositeSigningHandler) SetWindowsSigningProvider(ctx context.Context, req *v1.SetWindowsSigningProviderRequest) (*v1.SetWindowsSigningProviderResponse, error) {
	return h.winSign.SetWindowsSigningProvider(ctx, req)
}

func (h *compositeSigningHandler) TestWindowsSigning(ctx context.Context, req *v1.TestWindowsSigningRequest) (*v1.TestWindowsSigningResponse, error) {
	return h.winSign.TestWindowsSigning(ctx, req)
}

// ---------- SQLite-backed ProjectServiceHandler ----------

type projectServiceHandler struct {
	guildhallv1connect.UnimplementedProjectServiceHandler
	store *store.Store
	audit *audit.Log
	roles api.RoleChecker
}

func (h *projectServiceHandler) ListProjects(ctx context.Context, req *v1.ListProjectsRequest) (*v1.ListProjectsResponse, error) {
	var projects []*v1.Project
	q := strings.ToLower(strings.TrimSpace(req.GetQuery()))
	err := h.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, org_id, name, stage, default_backend, COALESCE(feishu_group_id,''), COALESCE(feishu_base_app,''), COALESCE(created_at,0), version FROM project ORDER BY created_at DESC, id DESC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var p v1.Project
			if err := rows.Scan(&p.Id, &p.OrganizationId, &p.Name, &p.Stage, &p.DefaultBackend, &p.FeishuGroupId, &p.FeishuBaseApp, &p.CreatedAt, &p.Version); err != nil {
				return err
			}
			if !req.GetIncludeArchived() && strings.EqualFold(p.Stage, "archived") {
				continue
			}
			if q != "" && !strings.Contains(strings.ToLower(p.Name), q) && !strings.Contains(strings.ToLower(p.Id), q) {
				continue
			}
			projects = append(projects, &p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &v1.ListProjectsResponse{Projects: projects}, nil
}

func (h *projectServiceHandler) GetProject(ctx context.Context, req *v1.GetProjectRequest) (*v1.GetProjectResponse, error) {
	if req.GetProjectId() == "" {
		return nil, api.ErrInvalidArgument("", "project_id is required")
	}
	var p v1.Project
	err := h.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT id, org_id, name, stage, default_backend, COALESCE(feishu_group_id,''), COALESCE(feishu_base_app,''), COALESCE(created_at,0), version FROM project WHERE id = ?`, req.GetProjectId()).
			Scan(&p.Id, &p.OrganizationId, &p.Name, &p.Stage, &p.DefaultBackend, &p.FeishuGroupId, &p.FeishuBaseApp, &p.CreatedAt, &p.Version)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.ErrNotFound("project not found")
	}
	if err != nil {
		return nil, err
	}
	return &v1.GetProjectResponse{Project: &p}, nil
}

func (h *projectServiceHandler) CreateProject(ctx context.Context, req *v1.CreateProjectRequest) (*v1.CreateProjectResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleLead, identity.ScopeAll); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.GetName())
	if name == "" {
		return nil, api.ErrInvalidArgument("", "project name is required")
	}
	orgID := req.GetOrganizationId()
	if orgID == "" {
		orgID = "org_default"
	}
	backend := req.GetDefaultBackend()
	if backend == "" {
		backend = "hermes"
	}
	nowMs := time.Now().UTC().UnixMilli()
	projID := "prj_" + ulid.Make().String()
	sess, _ := identity.SessionFromContext(ctx)

	err := h.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `INSERT OR IGNORE INTO organization (id, name, created_at) VALUES (?, ?, ?)`, orgID, "Default", nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, default_backend, feishu_group_id, created_at, version) VALUES (?, ?, ?, 'active', ?, ?, ?, 1)`,
			projID, orgID, name, backend, req.GetFeishuGroupId(), nowMs); err != nil {
			return err
		}
		if h.audit != nil {
			_, err := h.audit.AppendTx(ctx, w, audit.Entry{
				Actor:   sess.MemberID,
				Action:  "project.created",
				Target:  projID,
				Details: map[string]any{"name": name, "org_id": orgID},
			})
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.CreateProjectResponse{
		Project: &v1.Project{
			Id:             projID,
			OrganizationId: orgID,
			Name:           name,
			Stage:          "active",
			DefaultBackend: backend,
			FeishuGroupId:  req.GetFeishuGroupId(),
			CreatedAt:      nowMs,
			Version:        1,
		},
	}, nil
}

func projectVersionConflictError(cur *v1.Project, expected int64) *api.Error {
	err := api.NewError(connect.CodeAborted, api.ReasonVersionConflict,
		fmt.Sprintf("project %s version conflict: expected %d, current %d", cur.GetId(), expected, cur.GetVersion()))
	if raw, merr := proto.Marshal(cur); merr == nil {
		err = err.WithCurrentEntity("guildhall.v1.Project", raw)
	}
	return err
}

func (h *projectServiceHandler) UpdateProject(ctx context.Context, req *v1.UpdateProjectRequest) (*v1.UpdateProjectResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleLead, identity.ScopeAll); err != nil {
		return nil, err
	}
	projectID := strings.TrimSpace(req.GetProjectId())
	if projectID == "" {
		return nil, api.ErrInvalidArgument("", "project_id is required")
	}
	expectedVersion := req.GetExpectedVersion()
	if expectedVersion <= 0 {
		return nil, api.ErrInvalidArgument("", "expected_version must be >= 1")
	}
	if req.Name != nil && strings.TrimSpace(req.GetName()) == "" {
		return nil, api.ErrInvalidArgument("", "project name cannot be empty")
	}

	sess, _ := identity.SessionFromContext(ctx)
	var updated *v1.Project

	err := h.store.Tx(ctx, func(w *store.Writer) error {
		var cur v1.Project
		qerr := w.QueryRowContext(ctx,
			`SELECT id, org_id, name, stage, default_backend, COALESCE(feishu_group_id,''), COALESCE(feishu_base_app,''), COALESCE(created_at,0), version FROM project WHERE id = ?`,
			projectID,
		).Scan(&cur.Id, &cur.OrganizationId, &cur.Name, &cur.Stage, &cur.DefaultBackend, &cur.FeishuGroupId, &cur.FeishuBaseApp, &cur.CreatedAt, &cur.Version)
		if errors.Is(qerr, sql.ErrNoRows) {
			return api.ErrNotFound("project not found")
		}
		if qerr != nil {
			return qerr
		}
		if cur.Version != expectedVersion {
			return projectVersionConflictError(&cur, expectedVersion)
		}

		next := proto.Clone(&cur).(*v1.Project)
		if req.Name != nil {
			next.Name = strings.TrimSpace(req.GetName())
		}
		if req.DefaultBackend != nil {
			next.DefaultBackend = req.GetDefaultBackend()
		}
		if req.FeishuGroupId != nil {
			next.FeishuGroupId = req.GetFeishuGroupId()
		}
		if req.FeishuBaseApp != nil {
			next.FeishuBaseApp = req.GetFeishuBaseApp()
		}

		res, uerr := w.ExecContext(ctx,
			`UPDATE project SET name = ?, default_backend = ?, feishu_group_id = ?, feishu_base_app = ?, version = version + 1 WHERE id = ? AND version = ?`,
			next.Name, next.DefaultBackend, next.FeishuGroupId, next.FeishuBaseApp, projectID, expectedVersion,
		)
		if uerr != nil {
			return uerr
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return aerr
		}
		if affected == 0 {
			var latest v1.Project
			if lerr := w.QueryRowContext(ctx,
				`SELECT id, org_id, name, stage, default_backend, COALESCE(feishu_group_id,''), COALESCE(feishu_base_app,''), COALESCE(created_at,0), version FROM project WHERE id = ?`,
				projectID,
			).Scan(&latest.Id, &latest.OrganizationId, &latest.Name, &latest.Stage, &latest.DefaultBackend, &latest.FeishuGroupId, &latest.FeishuBaseApp, &latest.CreatedAt, &latest.Version); lerr == nil {
				return projectVersionConflictError(&latest, expectedVersion)
			}
			return api.NewError(connect.CodeAborted, api.ReasonVersionConflict, "project version conflict")
		}

		next.Version = expectedVersion + 1
		updated = next

		if h.audit != nil {
			_, aerr := h.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  sess.MemberID,
				Action: "project.updated",
				Target: projectID,
				Details: map[string]any{
					"old_version": expectedVersion,
					"new_version": next.Version,
					"name":        next.Name,
				},
			})
			return aerr
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.UpdateProjectResponse{Project: updated}, nil
}

func (h *projectServiceHandler) ListMembers(ctx context.Context, req *v1.ProjectServiceListMembersRequest) (*v1.ProjectServiceListMembersResponse, error) {
	var out []*v1.ProjectMember
	err := h.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT pm.member_id, COALESCE(m.name,''), COALESCE(pm.role_override,'') FROM project_member pm LEFT JOIN member m ON m.id = pm.member_id WHERE pm.project_id = ?`, req.GetProjectId())
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var mid, name, override string
			if err := rows.Scan(&mid, &name, &override); err != nil {
				return err
			}
			out = append(out, &v1.ProjectMember{
				Member:       &v1.MemberRef{MemberId: mid, Name: name},
				RoleOverride: override,
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &v1.ProjectServiceListMembersResponse{Members: out}, nil
}

func (h *projectServiceHandler) AddMember(ctx context.Context, req *v1.AddMemberRequest) (*v1.AddMemberResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleLead, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `INSERT OR REPLACE INTO project_member (project_id, member_id, role_override) VALUES (?, ?, ?)`,
			req.GetProjectId(), req.GetMemberId(), req.GetRoleOverride()); err != nil {
			return err
		}
		if h.audit != nil {
			_, err := h.audit.AppendTx(ctx, w, audit.Entry{Actor: sess.MemberID, Action: "project.member_added", Target: req.GetProjectId(), Details: map[string]any{"member_id": req.GetMemberId()}})
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.AddMemberResponse{
		Member: &v1.ProjectMember{
			Member:       &v1.MemberRef{MemberId: req.GetMemberId()},
			RoleOverride: req.GetRoleOverride(),
		},
	}, nil
}

func (h *projectServiceHandler) RemoveMember(ctx context.Context, req *v1.RemoveMemberRequest) (*v1.RemoveMemberResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleLead, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `DELETE FROM project_member WHERE project_id = ? AND member_id = ?`, req.GetProjectId(), req.GetMemberId()); err != nil {
			return err
		}
		if h.audit != nil {
			_, err := h.audit.AppendTx(ctx, w, audit.Entry{Actor: sess.MemberID, Action: "project.member_removed", Target: req.GetProjectId(), Details: map[string]any{"member_id": req.GetMemberId()}})
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.RemoveMemberResponse{}, nil
}

func (h *projectServiceHandler) GetOverview(ctx context.Context, req *v1.GetOverviewRequest) (*v1.GetOverviewResponse, error) {
	proj, err := h.GetProject(ctx, &v1.GetProjectRequest{ProjectId: req.GetProjectId()})
	if err != nil {
		return nil, err
	}
	mems, err := h.ListMembers(ctx, &v1.ProjectServiceListMembersRequest{ProjectId: req.GetProjectId()})
	if err != nil {
		return nil, err
	}
	var openThreads int32
	_ = h.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM thread WHERE project_id = ? AND visibility = 'shared' AND status != 'closed'`, req.GetProjectId()).Scan(&openThreads)
	})
	return &v1.GetOverviewResponse{
		Project:     proj.GetProject(),
		OpenThreads: openThreads,
		Members:     mems.GetMembers(),
	}, nil
}

// ---------- D2-enforced SQLite SearchServiceHandler ----------

type searchServiceHandler struct {
	guildhallv1connect.UnimplementedSearchServiceHandler
	store *store.Store
}

// Search enforces D2 strictly: private threads and their messages are ONLY returned to their creator,
// never to any other member (owner and super_admin included).
func (h *searchServiceHandler) Search(ctx context.Context, req *v1.SearchRequest) (*v1.SearchResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	q := strings.TrimSpace(req.GetQuery())
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	like := "%" + q + "%"
	var hits []*v1.SearchHit
	err := h.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, COALESCE(project_id,''), COALESCE(title,''), COALESCE(updated_at,0)
			FROM thread
			WHERE (visibility = 'shared' OR creator_id = ?)
			  AND (? = '' OR project_id = ?)
			  AND (? = '' OR title LIKE ?)
			ORDER BY COALESCE(updated_at,0) DESC
			LIMIT ?`,
			sess.MemberID, req.GetProjectId(), req.GetProjectId(), q, like, limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, projID, title string
			var at int64
			if err := rows.Scan(&id, &projID, &title, &at); err != nil {
				return err
			}
			hits = append(hits, &v1.SearchHit{
				Kind:      "thread",
				Id:        id,
				Title:     title,
				ProjectId: projID,
				ThreadId:  id,
				At:        at,
				Score:     1.0,
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &v1.SearchResponse{Hits: hits}, nil
}

func (h *searchServiceHandler) ListCommands(_ context.Context, _ *v1.ListCommandsRequest) (*v1.ListCommandsResponse, error) {
	return &v1.ListCommandsResponse{
		Commands: []*v1.PaletteCommand{
			{Id: "home", TitleKey: "page.p02.title", Shortcut: "G H", Link: "guildhall://home"},
			{Id: "projects", TitleKey: "page.p03.title", Shortcut: "G P", Link: "guildhall://project"},
			{Id: "inbox", TitleKey: "page.p09.title", Shortcut: "G I", Link: "guildhall://inbox"},
			{Id: "runs", TitleKey: "page.p12.title", Shortcut: "G R", Link: "guildhall://run"},
			{Id: "brief", TitleKey: "page.p23.title", Shortcut: "G B", Link: "guildhall://brief"},
			{Id: "admin.hub", TitleKey: "page.p18.title", Shortcut: "G A", Link: "guildhall://admin/hub"},
			{Id: "settings", TitleKey: "page.p17.title", Shortcut: "G S", Link: "guildhall://settings/privacy"},
		},
	}, nil
}

// ---------- SQLite-backed NotificationServiceHandler (+ P2 preview GetPreview) ----------

type notificationServiceHandler struct {
	guildhallv1connect.UnimplementedNotificationServiceHandler
	store   *store.Store
	preview *preview.RPCHandler
}

func (h *notificationServiceHandler) List(ctx context.Context, _ *v1.NotificationServiceListRequest) (*v1.NotificationServiceListResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	var out []*v1.Notification
	var unread int32
	err := h.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, COALESCE(kind,''), COALESCE(ref,''), COALESCE(state,'unread'), held_until, COALESCE(at,0) FROM notification WHERE member_id = ? ORDER BY at DESC LIMIT 100`, sess.MemberID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n v1.Notification
			var stateStr string
			var held sql.NullInt64
			if err := rows.Scan(&n.Id, &n.Kind, &n.Ref, &stateStr, &held, &n.At); err != nil {
				return err
			}
			if held.Valid {
				n.HeldUntil = proto.Int64(held.Int64)
			}
			switch strings.ToLower(stateStr) {
			case "read":
				n.State = v1.NotificationState_NOTIFICATION_STATE_READ
			case "held":
				n.State = v1.NotificationState_NOTIFICATION_STATE_HELD
			default:
				n.State = v1.NotificationState_NOTIFICATION_STATE_UNREAD
				unread++
			}
			out = append(out, &n)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &v1.NotificationServiceListResponse{Notifications: out, Unread: unread}, nil
}

func (h *notificationServiceHandler) MarkRead(ctx context.Context, req *v1.MarkReadRequest) (*v1.MarkReadResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		for _, id := range req.GetIds() {
			if _, err := w.ExecContext(ctx, `UPDATE notification SET state = 'read' WHERE id = ? AND member_id = ?`, id, sess.MemberID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var unread int32
	_ = h.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification WHERE member_id = ? AND state = 'unread'`, sess.MemberID).Scan(&unread)
	})
	return &v1.MarkReadResponse{Unread: unread}, nil
}

func (h *notificationServiceHandler) MarkAllRead(ctx context.Context, _ *v1.MarkAllReadRequest) (*v1.MarkAllReadResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE notification SET state = 'read' WHERE member_id = ? AND state = 'unread'`, sess.MemberID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &v1.MarkAllReadResponse{}, nil
}

func (h *notificationServiceHandler) UpdatePreferences(ctx context.Context, req *v1.UpdatePreferencesRequest) (*v1.UpdatePreferencesResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	raw, err := json.Marshal(req.GetPreferences())
	if err != nil {
		return nil, err
	}
	err = h.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS notification_pref (member_id TEXT PRIMARY KEY, prefs_json TEXT NOT NULL, updated_at INTEGER NOT NULL)`); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `INSERT OR REPLACE INTO notification_pref (member_id, prefs_json, updated_at) VALUES (?, ?, ?)`,
			sess.MemberID, string(raw), time.Now().UTC().UnixMilli())
		return err
	})
	if err != nil {
		return nil, err
	}
	return &v1.UpdatePreferencesResponse{Preferences: req.GetPreferences()}, nil
}

func (h *notificationServiceHandler) GetPreview(ctx context.Context, req *v1.GetPreviewRequest) (*v1.GetPreviewResponse, error) {
	if req.GetNotificationId() == "" {
		return nil, api.ErrInvalidArgument("", "notification_id is required")
	}
	return &v1.GetPreviewResponse{Line: fmt.Sprintf("Notification %s", req.GetNotificationId())}, nil
}

// ---------- SQLite-backed SetupServiceHandler (P28 First-Run Setup V6 steps 1-13) ----------

const setupRecentTestMaxAgeMs = int64(time.Hour / time.Millisecond)

type setupServiceHandler struct {
	guildhallv1connect.UnimplementedSetupServiceHandler
	store         *store.Store
	audit         *audit.Log
	roles         api.RoleChecker
	now           func() time.Time
	activeProfile string
	detectedProf  string
}

// Canonical 13 V6 setup steps (Dev Plan §2.3.1, Master Plan R35, contracts/proto/guildhall/v1/setup.proto).
var v6SetupStepOrder = []struct {
	key       string
	skippable bool
}{
	{"organization", false},
	{"hub_profile", false},
	{"provider_accounts", false},
	{"toolchains", false},
	{"cleanup_policy", false},
	{"roles_on_duty", false},
	{"build_node", true},
	{"archive_remote", false},
	{"backup_target", false},
	{"developer_accounts", true},
	{"ups", true},
	{"privacy_diagnostics", false},
	{"budgets", true},
}

func (h *setupServiceHandler) nowMs() int64 {
	if h.now != nil {
		return h.now().UTC().UnixMilli()
	}
	return time.Now().UTC().UnixMilli()
}

func (h *setupServiceHandler) loadArchiveRemoteTest(ctx context.Context) (configured bool, passed bool, testedAt int64, protoRes *v1.TestResult, err error) {
	err = h.store.Read(ctx, func(r *store.Reader) error {
		var (
			rawURL      string
			status      string
			lastTestAt  sql.NullInt64
			lastTestRaw sql.NullString
		)
		qerr := r.QueryRowContext(ctx,
			`SELECT url, status, last_test_at, last_test_result FROM archive_remote WHERE id = 1`,
		).Scan(&rawURL, &status, &lastTestAt, &lastTestRaw)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		configured = strings.TrimSpace(rawURL) != ""
		if lastTestAt.Valid {
			testedAt = lastTestAt.Int64
		}
		if strings.TrimSpace(lastTestRaw.String) != "" {
			var tr archiveremote.TestResult
			if uerr := json.Unmarshal([]byte(lastTestRaw.String), &tr); uerr == nil {
				protoRes = archiveremote.TestResultToProto(&tr)
				if testedAt == 0 {
					if tr.EndedAt != nil && *tr.EndedAt > 0 {
						testedAt = *tr.EndedAt
					} else {
						testedAt = tr.StartedAt
					}
				}
				passed = configured && tr.Passed() && status == string(archiveremote.StatusOK)
			}
		}
		return nil
	})
	return configured, passed, testedAt, protoRes, err
}

func (h *setupServiceHandler) loadBackupTargetTest(ctx context.Context, nowMs int64) (hasRecentPass bool, latestProto *v1.TestResult, err error) {
	err = h.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(last_test_at, 0), COALESCE(last_test_result, '')
			  FROM backup_target
			 WHERE enabled = 1
			 ORDER BY COALESCE(last_test_at, 0) DESC, id ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				id         string
				lastTestAt int64
				raw        string
			)
			if serr := rows.Scan(&id, &lastTestAt, &raw); serr != nil {
				continue
			}
			if strings.TrimSpace(raw) == "" {
				continue
			}
			var tr backuptargets.TestResult
			if uerr := json.Unmarshal([]byte(raw), &tr); uerr != nil {
				continue
			}
			if latestProto == nil {
				latestProto = backup.TargetTestResultToProto("last_test_"+id, lastTestAt, tr)
			}
			if tr.OK && lastTestAt > 0 && nowMs-lastTestAt <= setupRecentTestMaxAgeMs {
				hasRecentPass = true
			}
		}
		return rows.Err()
	})
	return hasRecentPass, latestProto, err
}

func (h *setupServiceHandler) GetSetupState(ctx context.Context, _ *v1.GetSetupStateRequest) (*v1.GetSetupStateResponse, error) {
	type doneRec struct {
		status          string
		completedBy     string
		completedByName string
		completedAt     int64
	}
	doneMap := map[string]doneRec{}
	_ = h.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT s.step_key, s.status, COALESCE(s.completed_by,''), COALESCE(m.name,''), COALESCE(s.completed_at,0)
			  FROM setup_step_state s
			  LEFT JOIN member m ON m.id = s.completed_by`)
		if err != nil {
			return nil
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var k, st, by, byName string
			var at int64
			if err := rows.Scan(&k, &st, &by, &byName, &at); err == nil {
				doneMap[k] = doneRec{status: st, completedBy: by, completedByName: byName, completedAt: at}
			}
		}
		return nil
	})

	nowMs := h.nowMs()
	_, _, _, archLastTest, _ := h.loadArchiveRemoteTest(ctx)
	_, backupLastTest, _ := h.loadBackupTargetTest(ctx, nowMs)

	steps := make([]*v1.SetupStep, 0, len(v6SetupStepOrder))
	allDone := true
	for i, def := range v6SetupStepOrder {
		st := v1.SetupStepStatus_SETUP_STEP_STATUS_TODO
		var byRef *v1.MemberRef
		var atPtr *int64
		if rec, ok := doneMap[def.key]; ok {
			switch rec.status {
			case "done":
				st = v1.SetupStepStatus_SETUP_STEP_STATUS_DONE
			case "skipped":
				st = v1.SetupStepStatus_SETUP_STEP_STATUS_SKIPPED
			case "failed":
				st = v1.SetupStepStatus_SETUP_STEP_STATUS_FAILED
			}
			if rec.completedBy != "" {
				byRef = &v1.MemberRef{MemberId: rec.completedBy, Name: rec.completedByName}
			}
			if rec.completedAt > 0 {
				atPtr = proto.Int64(rec.completedAt)
			}
		}
		if st != v1.SetupStepStatus_SETUP_STEP_STATUS_DONE && st != v1.SetupStepStatus_SETUP_STEP_STATUS_SKIPPED {
			allDone = false
		}

		var lastTest *v1.TestResult
		var facts map[string]string
		switch def.key {
		case "hub_profile":
			if h.activeProfile != "" || h.detectedProf != "" {
				facts = map[string]string{}
				if h.activeProfile != "" {
					facts["active_profile"] = h.activeProfile
				}
				if h.detectedProf != "" {
					facts["detected_profile"] = h.detectedProf
				}
			}
		case "archive_remote":
			lastTest = archLastTest
		case "backup_target":
			lastTest = backupLastTest
		}

		steps = append(steps, &v1.SetupStep{
			Index:       int32(i + 1),
			Key:         def.key,
			Status:      st,
			Skippable:   def.skippable,
			CompletedBy: byRef,
			CompletedAt: atPtr,
			LastTest:    lastTest,
			Facts:       facts,
		})
	}
	return &v1.GetSetupStateResponse{Steps: steps, Complete: allDone}, nil
}

func (h *setupServiceHandler) CompleteStep(ctx context.Context, req *v1.CompleteStepRequest) (*v1.CompleteStepResponse, error) {
	// Dev Plan §2.3.1: CompleteStep is called by a super_admin (desktop-only gate runs in api interceptor).
	if err := api.RequireRole(ctx, h.roles, identity.RoleSuperAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(req.GetKey())
	if key == "" {
		return nil, api.ErrInvalidArgument("", "step key is required")
	}
	idx := -1
	skippable := false
	for i, def := range v6SetupStepOrder {
		if def.key == key {
			idx = i + 1
			skippable = def.skippable
			break
		}
	}
	if idx < 0 {
		return nil, api.ErrInvalidArgument("", fmt.Sprintf("unknown setup step %q", key))
	}
	if req.GetSkip() && !skippable {
		return nil, api.ErrInvalidArgument("", fmt.Sprintf("setup step %q cannot be skipped", key))
	}

	nowMs := h.nowMs()
	var lastTest *v1.TestResult
	if !req.GetSkip() {
		switch key {
		case "archive_remote":
			configured, passed, testedAt, protoRes, err := h.loadArchiveRemoteTest(ctx)
			if err != nil {
				return nil, fmt.Errorf("setup: verify archive_remote test: %w", err)
			}
			if !configured || !passed || testedAt <= 0 || nowMs-testedAt > setupRecentTestMaxAgeMs {
				return nil, api.ErrFailedPrecondition(
					api.ReasonTestRequired,
					"archive_remote requires a passed connectivity test within the last hour before completing",
				)
			}
			lastTest = protoRes
		case "backup_target":
			hasRecentPass, protoRes, err := h.loadBackupTargetTest(ctx, nowMs)
			if err != nil {
				return nil, fmt.Errorf("setup: verify backup_target test: %w", err)
			}
			if !hasRecentPass {
				return nil, api.ErrFailedPrecondition(
					api.ReasonTestRequired,
					"backup_target requires a passed backup test within the last hour before completing",
				)
			}
			lastTest = protoRes
		}
	}

	statusStr := "done"
	statusProto := v1.SetupStepStatus_SETUP_STEP_STATUS_DONE
	if req.GetSkip() {
		statusStr = "skipped"
		statusProto = v1.SetupStepStatus_SETUP_STEP_STATUS_SKIPPED
	}
	sess, _ := identity.SessionFromContext(ctx)

	var actorName string
	_ = h.store.Read(ctx, func(r *store.Reader) error {
		_ = r.QueryRowContext(ctx, `SELECT COALESCE(name,'') FROM member WHERE id = ?`, sess.MemberID).Scan(&actorName)
		return nil
	})

	err := h.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS setup_step_state (step_key TEXT PRIMARY KEY, status TEXT NOT NULL, completed_by TEXT, completed_at INTEGER)`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT OR REPLACE INTO setup_step_state (step_key, status, completed_by, completed_at) VALUES (?, ?, ?, ?)`,
			key, statusStr, sess.MemberID, nowMs); err != nil {
			return err
		}
		if h.audit != nil {
			_, err := h.audit.AppendTx(ctx, w, audit.Entry{
				Actor:   sess.MemberID,
				Action:  "setup.step_completed",
				Target:  key,
				Details: map[string]any{"status": statusStr},
			})
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.CompleteStepResponse{
		Step: &v1.SetupStep{
			Index:       int32(idx),
			Key:         key,
			Status:      statusProto,
			Skippable:   skippable,
			CompletedBy: &v1.MemberRef{MemberId: sess.MemberID, Name: actorName},
			CompletedAt: proto.Int64(nowMs),
			LastTest:    lastTest,
		},
	}, nil
}
