package backup

import (
	"context"
	"fmt"
	"strings"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// AdminHandler exposes Connect RPC methods for AdminService backup target and test endpoints:
// ListBackupTargets, SaveBackupTarget, DeleteBackupTarget, TestBackupTarget, RunBackupTest,
// RunRestoreTest, ListBackups, and RunBackupNow (storage.proto, WP-189).
type AdminHandler struct {
	mgr *Manager
}

// NewAdminHandler wraps mgr as a Connect RPC adapter for AdminService.
func NewAdminHandler(mgr *Manager) *AdminHandler {
	return &AdminHandler{mgr: mgr}
}

// ListBackupTargets implements AdminService.ListBackupTargets.
func (h *AdminHandler) ListBackupTargets(
	ctx context.Context,
	_ *v1.ListBackupTargetsRequest,
) (*v1.ListBackupTargetsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	list, err := h.mgr.ListTargetsForActor(ctx, sess.MemberID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.BackupTarget, 0, len(list))
	for _, t := range list {
		out = append(out, TargetToProto(t))
	}
	return &v1.ListBackupTargetsResponse{Targets: out}, nil
}

// SaveBackupTarget implements AdminService.SaveBackupTarget.
func (h *AdminHandler) SaveBackupTarget(
	ctx context.Context,
	req *v1.SaveBackupTargetRequest,
) (*v1.SaveBackupTargetResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	in, err := saveTargetRequestFromProto(req, sess)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.mgr.SaveTargetManaged(ctx, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)

	out := &v1.SaveBackupTargetResponse{
		Target: TargetToProto(res.Target),
	}
	if res.TwoPerson != nil {
		out.TwoPerson = twoperson.PendingToProto(*res.TwoPerson)
	}
	return out, nil
}

// DeleteBackupTarget implements AdminService.DeleteBackupTarget.
func (h *AdminHandler) DeleteBackupTarget(
	ctx context.Context,
	req *v1.DeleteBackupTargetRequest,
) (*v1.DeleteBackupTargetResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if err := h.mgr.DeleteTargetManaged(ctx, DeleteTargetManagedInput{
		ActorID:        sess.MemberID,
		ClientKind:     sess.ClientKind,
		IdempotencyKey: req.GetIdempotencyKey(),
		ID:             req.GetId(),
		ConfirmName:    req.GetConfirmName(),
	}); err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.DeleteBackupTargetResponse{}, nil
}

// TestBackupTarget implements AdminService.TestBackupTarget (saved target or unsaved draft).
func (h *AdminHandler) TestBackupTarget(
	ctx context.Context,
	req *v1.TestBackupTargetRequest,
) (*v1.TestBackupTargetResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if isMobileOrH5Client(sess.ClientKind) {
		return nil, ToConnectError(newWireErr(ErrDesktopRequired, "testing a backup target requires a desktop client", nil))
	}
	if err := h.mgr.requireManageActor(ctx, sess.MemberID); err != nil {
		return nil, ToConnectError(err)
	}

	startedAt := h.mgr.now().UTC().UnixMilli()
	testID := "tst_" + ulid.Make().String()

	var (
		res       targets.TestResult
		subjectID string
	)
	if d := req.GetDraft(); d != nil {
		in, perr := saveTargetRequestFromProto(d, sess)
		if perr != nil {
			return nil, ToConnectError(perr)
		}
		defer in.Secret.Zero()
		spec := targets.TargetSpec{
			ID:           in.ID,
			Name:         in.Name,
			Kind:         in.Kind,
			HubID:        h.mgr.hubID,
			ExternalDisk: in.ExternalDisk,
			NAS:          in.NAS,
			S3:           in.S3,
			Git:          in.Git,
		}
		sec := secrets.Secret{}
		if in.SecretProvided && !in.Secret.IsEmpty() {
			raw := in.Secret.Bytes()
			sec = secrets.NewSecretBytes(raw)
			secrets.ZeroBytes(raw)
		} else {
			existingID := strings.TrimSpace(in.ID)
			if existingID == "" {
				existingID = strings.TrimSpace(req.GetId())
			}
			if existingID != "" {
				if cur, gerr := h.mgr.GetTarget(ctx, existingID); gerr == nil {
					if creds, cerr := h.mgr.loadTargetCredentials(ctx, cur); cerr == nil {
						sec = creds.Value
					}
				}
			}
		}
		defer sec.Zero()
		res, err = h.mgr.TestTargetDraft(ctx, spec, sec)
		if err != nil {
			return nil, ToConnectError(err)
		}
		subjectID = spec.ID
		if subjectID == "" {
			subjectID = "draft:" + spec.Name
		}
		h.mgr.recordAuditBestEffort(ctx, AuditEvent{
			Actor:  sess.MemberID,
			Action: AuditTargetTested,
			Target: subjectID,
			Details: map[string]any{
				"draft":   true,
				"name":    spec.Name,
				"kind":    string(spec.Kind),
				"ok":      res.OK,
				"summary": res.Summary,
			},
		})
	} else {
		id := strings.TrimSpace(req.GetId())
		if id == "" {
			return nil, ToConnectError(newWireErr(ErrInvalidArgument, "target id or draft is required", nil))
		}
		res, err = h.mgr.TestConnection(ctx, id, sess.MemberID)
		if err != nil {
			return nil, ToConnectError(err)
		}
		subjectID = id
	}

	protoRes := TargetTestResultToProto(testID, startedAt, res)
	h.mgr.publishTestEventBestEffort(ctx, "test.completed", &v1.TestPayload{
		TestId:    testID,
		Kind:      "backup_target",
		SubjectId: subjectID,
		Result:    protoRes,
	})
	api.MarkAuditRecorded(ctx)
	return &v1.TestBackupTargetResponse{Result: protoRes}, nil
}

// RunBackupTest implements AdminService.RunBackupTest ("Test backup now", async).
func (h *AdminHandler) RunBackupTest(
	ctx context.Context,
	req *v1.RunBackupTestRequest,
) (*v1.RunBackupTestResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	testID, err := h.mgr.StartBackupTestAsync(ctx, req.GetTargetId(), sess.MemberID, sess.ClientKind)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.RunBackupTestResponse{TestId: testID}, nil
}

// RunRestoreTest implements AdminService.RunRestoreTest ("Test restore of the latest set", async).
func (h *AdminHandler) RunRestoreTest(
	ctx context.Context,
	req *v1.RunRestoreTestRequest,
) (*v1.RunRestoreTestResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	setID := ""
	if req.SetId != nil {
		setID = req.GetSetId()
	}
	testID, err := h.mgr.StartRestoreTestAsync(ctx, req.GetTargetId(), setID, sess.MemberID, sess.ClientKind)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.RunRestoreTestResponse{TestId: testID}, nil
}

// ListBackups implements AdminService.ListBackups.
func (h *AdminHandler) ListBackups(
	ctx context.Context,
	req *v1.ListBackupsRequest,
) (*v1.ListBackupsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	sets, err := h.mgr.ListBackupsForActor(ctx, sess.MemberID, req.GetTargetId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.BackupSet, 0, len(sets))
	for _, s := range sets {
		out = append(out, &v1.BackupSet{
			Id:        s.ID,
			Tier:      string(s.Tier),
			TargetId:  s.TargetID,
			CreatedAt: s.CreatedAt,
			SizeBytes: s.SizeBytes,
			Verified:  s.Verified,
		})
	}
	return &v1.ListBackupsResponse{Sets: out}, nil
}

// RunBackupNow implements AdminService.RunBackupNow.
func (h *AdminHandler) RunBackupNow(
	ctx context.Context,
	req *v1.RunBackupNowRequest,
) (*v1.RunBackupNowResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if isMobileOrH5Client(sess.ClientKind) {
		return nil, ToConnectError(newWireErr(ErrDesktopRequired, "running a manual backup requires a desktop client", nil))
	}
	if err := h.mgr.requireManageActor(ctx, sess.MemberID); err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.mgr.RunBackupNow(ctx, req.GetTargetId(), sess.MemberID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.RunBackupNowResponse{JobId: res.SetID}, nil
}

func (h *AdminHandler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok && sess.MemberID != "" {
		return sess, nil
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return identity.Session{}, newWireErr(ErrUnauthenticated, "missing authentication", nil)
	}
	tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
	if !ok {
		return identity.Session{}, newWireErr(ErrUnauthenticated, "missing bearer token", nil)
	}
	if h.mgr.verifier == nil {
		return identity.Session{}, newWireErr(ErrUnauthenticated, "token verifier not configured", nil)
	}
	return h.mgr.verifier.VerifyAccessToken(ctx, tok)
}

// --- Protobuf conversions (zero secret values ever returned) ---

// TargetToProto converts a Target row into *guildhallv1.BackupTarget with zero secret material.
func TargetToProto(t Target) *v1.BackupTarget {
	out := &v1.BackupTarget{
		Id:              t.ID,
		Name:            t.Name,
		Kind:            TargetKindToProto(t.Kind),
		SecretSet:       t.SecretSet,
		ExtraRecipients: append([]string(nil), t.ExtraRecipients...),
		Enabled:         t.Enabled,
		Version:         t.Version,
	}
	if t.LastBackupAt > 0 {
		out.LastBackupAt = proto.Int64(t.LastBackupAt)
	}
	if t.LastTestResult != nil {
		out.LastTest = TargetTestResultToProto("last_test_"+t.ID, t.LastTestAt, *t.LastTestResult)
	}
	if t.LastRestoreTestResult != nil {
		out.LastRestoreTest = TargetTestResultToProto("last_restore_"+t.ID, t.LastRestoreTestAt, *t.LastRestoreTestResult)
	}

	spec := t.ToSpec("")
	if targets.ParseConfig(&spec) == nil {
		switch t.Kind {
		case targets.KindExternalDisk:
			if spec.ExternalDisk != nil {
				out.Config = &v1.BackupTarget_ExternalDisk{
					ExternalDisk: &v1.ExternalDiskConfig{
						MountPath:  spec.ExternalDisk.MountPath,
						VolumeUuid: spec.ExternalDisk.VolumeUUID,
					},
				}
			}
		case targets.KindNAS:
			if spec.NAS != nil {
				out.Config = &v1.BackupTarget_Nas{
					Nas: &v1.NasConfig{
						Protocol: spec.NAS.Protocol,
						Path:     spec.NAS.Path,
						Username: spec.NAS.Username,
					},
				}
			}
		case targets.KindS3:
			if spec.S3 != nil {
				out.Config = &v1.BackupTarget_S3{
					S3: &v1.S3Config{
						Endpoint:    spec.S3.Endpoint,
						Bucket:      spec.S3.Bucket,
						Prefix:      spec.S3.Prefix,
						Region:      spec.S3.Region,
						AccessKeyId: spec.S3.AccessKeyID,
					},
				}
			}
		case targets.KindGit:
			if spec.Git != nil {
				out.Config = &v1.BackupTarget_Git{
					Git: &v1.GitTargetConfig{
						Url:          spec.Git.URL,
						AuthKind:     gitAuthKindToProto(spec.Git.AuthKind),
						SshPublicKey: spec.Git.SSHPublicKey,
					},
				}
			}
		}
	}
	return out
}

// TargetKindToProto converts targets.Kind to guildhall.v1.BackupTargetKind.
func TargetKindToProto(k targets.Kind) v1.BackupTargetKind {
	switch k {
	case targets.KindExternalDisk:
		return v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK
	case targets.KindNAS:
		return v1.BackupTargetKind_BACKUP_TARGET_KIND_NAS
	case targets.KindS3:
		return v1.BackupTargetKind_BACKUP_TARGET_KIND_S3
	case targets.KindGit:
		return v1.BackupTargetKind_BACKUP_TARGET_KIND_GIT
	default:
		return v1.BackupTargetKind_BACKUP_TARGET_KIND_UNSPECIFIED
	}
}

// TargetKindFromProto converts guildhall.v1.BackupTargetKind to targets.Kind.
func TargetKindFromProto(k v1.BackupTargetKind) (targets.Kind, error) {
	switch k {
	case v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK:
		return targets.KindExternalDisk, nil
	case v1.BackupTargetKind_BACKUP_TARGET_KIND_NAS:
		return targets.KindNAS, nil
	case v1.BackupTargetKind_BACKUP_TARGET_KIND_S3:
		return targets.KindS3, nil
	case v1.BackupTargetKind_BACKUP_TARGET_KIND_GIT:
		return targets.KindGit, nil
	default:
		return "", newWireErr(ErrInvalidArgument, fmt.Sprintf("invalid backup target kind %v", k), nil)
	}
}

func gitAuthKindToProto(k targets.GitAuthKind) v1.GitAuthKind {
	switch k {
	case targets.GitAuthSSHDeployKey:
		return v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY
	case targets.GitAuthHTTPSToken:
		return v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN
	default:
		return v1.GitAuthKind_GIT_AUTH_KIND_UNSPECIFIED
	}
}

func gitAuthKindFromProto(k v1.GitAuthKind) targets.GitAuthKind {
	switch k {
	case v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY:
		return targets.GitAuthSSHDeployKey
	case v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN:
		return targets.GitAuthHTTPSToken
	default:
		return ""
	}
}

func saveTargetRequestFromProto(req *v1.SaveBackupTargetRequest, sess identity.Session) (SaveTargetManagedInput, error) {
	if req == nil {
		return SaveTargetManagedInput{}, newWireErr(ErrInvalidArgument, "request is required", nil)
	}
	kind, err := TargetKindFromProto(req.GetKind())
	if err != nil {
		return SaveTargetManagedInput{}, err
	}
	in := SaveTargetManagedInput{
		ActorID:         sess.MemberID,
		ClientKind:      sess.ClientKind,
		IdempotencyKey:  req.GetIdempotencyKey(),
		ID:              req.GetId(),
		Name:            req.GetName(),
		Kind:            kind,
		ExtraRecipients: append([]string(nil), req.GetExtraRecipients()...),
		Enabled:         req.GetEnabled(),
		ExpectedVersion: req.GetExpectedVersion(),
	}
	if req.Secret != nil {
		in.SecretProvided = true
		in.Secret = secrets.NewSecret(req.GetSecret())
	}
	switch kind {
	case targets.KindExternalDisk:
		ed := req.GetExternalDisk()
		if ed == nil {
			return SaveTargetManagedInput{}, newWireErr(ErrInvalidArgument, "external_disk config is required", nil)
		}
		in.ExternalDisk = &targets.ExternalDiskConfig{
			MountPath:  ed.GetMountPath(),
			VolumeUUID: ed.GetVolumeUuid(),
		}
	case targets.KindNAS:
		nas := req.GetNas()
		if nas == nil {
			return SaveTargetManagedInput{}, newWireErr(ErrInvalidArgument, "nas config is required", nil)
		}
		in.NAS = &targets.NASConfig{
			Protocol: nas.GetProtocol(),
			Path:     nas.GetPath(),
			Username: nas.GetUsername(),
		}
	case targets.KindS3:
		s3c := req.GetS3()
		if s3c == nil {
			return SaveTargetManagedInput{}, newWireErr(ErrInvalidArgument, "s3 config is required", nil)
		}
		in.S3 = &targets.S3Config{
			Endpoint:    s3c.GetEndpoint(),
			Bucket:      s3c.GetBucket(),
			Prefix:      s3c.GetPrefix(),
			Region:      s3c.GetRegion(),
			AccessKeyID: s3c.GetAccessKeyId(),
		}
	case targets.KindGit:
		gc := req.GetGit()
		if gc == nil {
			return SaveTargetManagedInput{}, newWireErr(ErrInvalidArgument, "git config is required", nil)
		}
		in.Git = &targets.GitConfig{
			URL:          gc.GetUrl(),
			AuthKind:     gitAuthKindFromProto(gc.GetAuthKind()),
			SSHPublicKey: gc.GetSshPublicKey(),
		}
	}
	return in, nil
}
