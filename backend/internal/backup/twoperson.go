package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/oklog/ulid/v2"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// SaveTargetManagedInput carries policy, client-kind, and write-only secret inputs for
// WP-189 AdminService.SaveBackupTarget.
type SaveTargetManagedInput struct {
	ActorID         string
	ClientKind      identity.ClientKind
	IdempotencyKey  string
	ID              string
	Name            string
	Kind            targets.Kind
	ExternalDisk    *targets.ExternalDiskConfig
	NAS             *targets.NASConfig
	S3              *targets.S3Config
	Git             *targets.GitConfig
	Secret          secrets.Secret // write-only; zeroed on return
	SecretProvided  bool
	ExtraRecipients []string
	Enabled         bool
	ExpectedVersion int64
}

// SaveTargetManagedResult returns either the newly saved Target or the unchanged Target plus
// a pending TwoPerson request when replacing an existing target's credentials.
type SaveTargetManagedResult struct {
	Target    Target
	TwoPerson *twoperson.Request
}

// DeleteTargetManagedInput carries inputs for WP-189 AdminService.DeleteBackupTarget.
type DeleteTargetManagedInput struct {
	ActorID        string
	ClientKind     identity.ClientKind
	IdempotencyKey string
	ID             string
	ConfirmName    string
}

// RegisterTwoPersonExecutor registers the atomic SQLite executor for `replace_backup_credentials`
// onto tp so confirmations by a second super_admin/owner or 10-minute solo-mode delays apply
// target credential updates atomically without storing secret values in two_person_request.
func (m *Manager) RegisterTwoPersonExecutor(tp *twoperson.Manager) {
	if tp == nil {
		return
	}
	tp.RegisterExecutor(twoperson.ActionReplaceBackupCredentials, twoperson.ActionExecutorFunc(m.executeTwoPersonReplaceTargetTx))
}

// ListTargetsForActor enforces `hub.view` before listing configured backup targets.
func (m *Manager) ListTargetsForActor(ctx context.Context, actorID string) ([]Target, error) {
	if err := m.requireViewActor(ctx, actorID); err != nil {
		return nil, err
	}
	return m.ListTargets(ctx)
}

// ListBackupsForActor enforces `hub.view` before listing local or target backup sets.
func (m *Manager) ListBackupsForActor(ctx context.Context, actorID, targetID string) ([]SetInfo, error) {
	if err := m.requireViewActor(ctx, actorID); err != nil {
		return nil, err
	}
	return m.ListBackups(ctx, targetID)
}

// SaveTargetManaged creates or updates a backup target with desktop-only gating, RBAC policy
// checks, write-only secret storage via internal/secrets, automatic ed25519 deploy-key generation
// for git ssh_deploy_key targets, and two-person approval (or 10m solo-mode delay) whenever
// credentials of an existing backup target are changed (Master Plan 11.7, C22; WP-189).
func (m *Manager) SaveTargetManaged(ctx context.Context, in SaveTargetManagedInput) (SaveTargetManagedResult, error) {
	defer in.Secret.Zero()

	if isMobileOrH5Client(in.ClientKind) {
		return SaveTargetManagedResult{}, newWireErr(ErrDesktopRequired, "configuring backup targets requires a desktop client", nil)
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" && m.policy != nil {
		return SaveTargetManagedResult{}, newWireErr(ErrUnauthenticated, "actor_id is required", nil)
	}
	if actor == "" {
		actor = "system"
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		return SaveTargetManagedResult{}, newWireErr(ErrInvalidArgument, "backup target name is required", nil)
	}
	if !in.Kind.Valid() {
		return SaveTargetManagedResult{}, newWireErr(ErrInvalidArgument, fmt.Sprintf("invalid backup target kind %q", in.Kind), nil)
	}

	// Copy typed config pointers so we never mutate caller's structs.
	spec := targets.TargetSpec{
		ID:    strings.TrimSpace(in.ID),
		Name:  name,
		Kind:  in.Kind,
		HubID: m.hubID,
	}
	if in.ExternalDisk != nil {
		cp := *in.ExternalDisk
		spec.ExternalDisk = &cp
	}
	if in.NAS != nil {
		cp := *in.NAS
		spec.NAS = &cp
	}
	if in.S3 != nil {
		cp := *in.S3
		spec.S3 = &cp
	}
	if in.Git != nil {
		cp := *in.Git
		spec.Git = &cp
	}

	// Validate kind-specific non-secret configuration up front.
	cfgJSON, err := targets.EncodeConfig(spec)
	if err != nil {
		return SaveTargetManagedResult{}, err
	}

	// Normalize and validate extra age recipients up front.
	cleanRecips, err := m.normalizeExtraRecipients(in.ExtraRecipients)
	if err != nil {
		return SaveTargetManagedResult{}, newWireErr(ErrInvalidArgument, err.Error(), err)
	}

	isCreate := strings.TrimSpace(in.ID) == ""
	var existing *Target
	if !isCreate {
		cur, gerr := m.GetTarget(ctx, strings.TrimSpace(in.ID))
		if gerr != nil {
			return SaveTargetManagedResult{}, gerr
		}
		existing = &cur
		if in.ExpectedVersion > 0 && cur.Version != in.ExpectedVersion {
			return SaveTargetManagedResult{}, newTargetVersionConflictError(cur)
		}
		// On disk-small, disabling the last enabled off-site target is refused.
		if m.retention.OffsiteRequired && cur.Enabled && !in.Enabled {
			enabled, lerr := m.ListEnabledTargets(ctx)
			if lerr != nil {
				return SaveTargetManagedResult{}, lerr
			}
			if len(enabled) <= 1 {
				return SaveTargetManagedResult{}, ErrLastOffsiteTarget
			}
		}
	}

	// Extra encryption recipient changes require super_admin (Master Plan C22).
	recipientsChanged := false
	if existing == nil {
		recipientsChanged = len(cleanRecips) > 0
	} else {
		recipientsChanged = !slices.Equal(existing.ExtraRecipients, cleanRecips)
	}
	if recipientsChanged && m.policy != nil {
		if err := m.requireSuperAdminActor(ctx, actor); err != nil {
			return SaveTargetManagedResult{}, err
		}
	}

	// Check whether creating a new target is missing a required secret.
	secretProvided := in.SecretProvided && !in.Secret.IsEmpty()
	if isCreate {
		if err := validateCreateSecretRequirement(in.Kind, spec, secretProvided); err != nil {
			return SaveTargetManagedResult{}, err
		}
	}

	// Determine whether credentials of an existing backup target are being replaced.
	isCredentialChange := false
	if existing != nil {
		isCredentialChange = secretProvided || existingCredentialsChanged(*existing, spec)
	}

	if !isCredentialChange {
		if err := m.requireManageActor(ctx, actor); err != nil {
			return SaveTargetManagedResult{}, err
		}
	}

	// Two-person approval (or 10m solo-mode delay) when changing credentials of an existing target.
	if isCredentialChange && m.twoperson != nil {
		return m.initiateTwoPersonTargetReplace(ctx, *existing, in, spec, cfgJSON, cleanRecips, actor)
	}
	if isCredentialChange && m.policy != nil {
		if err := m.requireSuperAdminActor(ctx, actor); err != nil {
			return SaveTargetManagedResult{}, err
		}
	}

	// For a new git target with ssh_deploy_key and no explicit private key, generate an ed25519 key pair.
	secretToStore := secrets.Secret{}
	if secretProvided {
		raw := in.Secret.Bytes()
		secretToStore = secrets.NewSecretBytes(raw)
		secrets.ZeroBytes(raw)
		defer secretToStore.Zero()
	} else if isCreate && in.Kind == targets.KindGit && spec.Git != nil && spec.Git.AuthKind == targets.GitAuthSSHDeployKey {
		priv, pubLine, kerr := generateGitTargetEd25519Key()
		if kerr != nil {
			return SaveTargetManagedResult{}, kerr
		}
		secretToStore = priv
		defer secretToStore.Zero()
		spec.Git.SSHPublicKey = pubLine
	}

	saved, err := m.SaveTarget(ctx, SaveTargetRequest{
		ID:              strings.TrimSpace(in.ID),
		Name:            name,
		Kind:            in.Kind,
		ExternalDisk:    spec.ExternalDisk,
		NAS:             spec.NAS,
		S3:              spec.S3,
		Git:             spec.Git,
		Secret:          secretToStore,
		ExtraRecipients: cleanRecips,
		Enabled:         in.Enabled,
		ExpectedVersion: in.ExpectedVersion,
		Actor:           actor,
	})
	if err != nil {
		return SaveTargetManagedResult{}, err
	}
	return SaveTargetManagedResult{Target: saved}, nil
}

func (m *Manager) initiateTwoPersonTargetReplace(
	ctx context.Context,
	existing Target,
	in SaveTargetManagedInput,
	spec targets.TargetSpec,
	cfgJSON string,
	cleanRecips []string,
	actor string,
) (SaveTargetManagedResult, error) {
	if m.secrets == nil {
		return SaveTargetManagedResult{}, newWireErr(ErrInvalidArgument, "secrets store is required for backup target credentials", nil)
	}

	var (
		stagedRef     string
		secretChanged bool
	)
	secretProvided := in.SecretProvided && !in.Secret.IsEmpty()
	if secretProvided {
		stagedRef = fmt.Sprintf("backup/%s-%s", existing.ID, ulid.Make().String())
		if err := m.secrets.Put(ctx, stagedRef, in.Secret); err != nil {
			return SaveTargetManagedResult{}, mapSecretsError(err)
		}
		secretChanged = true
	} else if in.Kind == targets.KindGit && spec.Git != nil && spec.Git.AuthKind == targets.GitAuthSSHDeployKey {
		// Switching an existing git target to ssh_deploy_key generates a fresh ed25519 key pair.
		priv, pubLine, err := generateGitTargetEd25519Key()
		if err != nil {
			return SaveTargetManagedResult{}, err
		}
		defer priv.Zero()
		stagedRef = fmt.Sprintf("backup/%s-%s", existing.ID, ulid.Make().String())
		if err := m.secrets.Put(ctx, stagedRef, priv); err != nil {
			return SaveTargetManagedResult{}, mapSecretsError(err)
		}
		spec.Git.SSHPublicKey = pubLine
		var encErr error
		cfgJSON, encErr = targets.EncodeConfig(spec)
		if encErr != nil {
			_ = m.secrets.Delete(context.WithoutCancel(ctx), stagedRef)
			return SaveTargetManagedResult{}, encErr
		}
		secretChanged = true
	}

	recipBytes, err := json.Marshal(cleanRecips)
	if err != nil {
		if stagedRef != "" {
			_ = m.secrets.Delete(context.WithoutCancel(ctx), stagedRef)
		}
		return SaveTargetManagedResult{}, fmt.Errorf("backup: marshal recipients: %w", err)
	}

	// Non-secret payload ONLY (new_secret_ref / old_secret_ref — NEVER raw secret values).
	payload := map[string]any{
		"target_id":          existing.ID,
		"name":               strings.TrimSpace(in.Name),
		"kind":               string(in.Kind),
		"config_json":        cfgJSON,
		"recipients_json":    string(recipBytes),
		"enabled":            in.Enabled,
		"old_secret_ref":     existing.SecretRef,
		"credential_changed": secretChanged,
	}
	if stagedRef != "" {
		payload["new_secret_ref"] = stagedRef
	}

	tpReq, err := m.twoperson.Request(ctx, twoperson.RequestInput{
		Action:      twoperson.ActionReplaceBackupCredentials,
		Target:      existing.ID,
		Summary:     fmt.Sprintf("Replace credentials for backup target %s", existing.Name),
		Payload:     payload,
		InitiatorID: actor,
		ClientKind:  in.ClientKind,
	})
	if err != nil {
		if stagedRef != "" {
			_ = m.secrets.Delete(context.WithoutCancel(ctx), stagedRef)
		}
		return SaveTargetManagedResult{}, err
	}
	return SaveTargetManagedResult{
		Target:    existing,
		TwoPerson: &tpReq,
	}, nil
}

func (m *Manager) executeTwoPersonReplaceTargetTx(ctx context.Context, w *store.Writer, req twoperson.Request) (string, func(context.Context), error) {
	targetID := payloadString(req.Payload, "target_id", req.Target)
	row := w.QueryRowContext(ctx,
		`SELECT id, name, kind, config_json, secret_ref, recipients_json, enabled,
		        last_test_at, last_test_result, last_backup_at,
		        last_restore_test_at, last_restore_test_result,
		        created_by, created_at, version, updated_at
		   FROM backup_target WHERE id = ?`, targetID)
	cur, err := scanTargetRow(row)
	if err != nil {
		return "", nil, fmt.Errorf("%w: target %q", ErrNotFound, targetID)
	}

	name := payloadString(req.Payload, "name", cur.Name)
	kind := payloadString(req.Payload, "kind", string(cur.Kind))
	cfgJSON := payloadString(req.Payload, "config_json", cur.ConfigJSON)
	recipJSON := payloadString(req.Payload, "recipients_json", "[]")
	newSecretRef := payloadString(req.Payload, "new_secret_ref", cur.SecretRef)
	oldSecretRef := payloadString(req.Payload, "old_secret_ref", cur.SecretRef)
	enabled := cur.Enabled
	if v, ok := req.Payload["enabled"].(bool); ok {
		enabled = v
	}
	secretChanged, _ := req.Payload["credential_changed"].(bool)

	enabledInt := 0
	if enabled {
		enabledInt = 1
	}
	nowMs := m.now().UTC().UnixMilli()
	nextVersion := cur.Version + 1

	// Replacing credentials resets last_test_* so the target returns to Untested (Master Plan 7.15).
	res, err := w.ExecContext(ctx, `
		UPDATE backup_target
		   SET name = ?, kind = ?, config_json = ?, secret_ref = ?,
		       recipients_json = ?, enabled = ?,
		       last_test_at = NULL, last_test_result = NULL,
		       version = ?, updated_at = ?
		 WHERE id = ? AND version = ?`,
		name, kind, cfgJSON, nullableString(newSecretRef),
		recipJSON, enabledInt,
		nextVersion, nowMs,
		cur.ID, cur.Version,
	)
	if err != nil {
		return "", nil, fmt.Errorf("backup: apply two-person credential update %s: %w", cur.ID, err)
	}
	aff, _ := res.RowsAffected()
	if aff == 0 {
		return "", nil, newTargetVersionConflictError(cur)
	}

	oldAudit := targetAuditSnapshot(&cur)
	newAudit := map[string]any{
		"target_id":          cur.ID,
		"name":               name,
		"kind":               kind,
		"enabled":            enabled,
		"secret_ref":         newSecretRef,
		"secret_set":         newSecretRef != "",
		"secret_changed":     secretChanged,
		"credential_status":  "changed",
		"version":            nextVersion,
		"two_person_request": req.ID,
		"second_approver":    req.SecondID,
		"solo_mode":          req.SecondID == "",
	}

	if err := m.recordAuditTx(ctx, w, AuditEvent{
		Actor:  req.InitiatorID,
		Action: AuditSettingChanged,
		Target: "backup_target:" + cur.ID,
		Details: map[string]any{
			"key":                "backup_target",
			"target_id":          cur.ID,
			"old":                oldAudit,
			"new":                newAudit,
			"secret_changed":     secretChanged,
			"two_person_request": req.ID,
			"second_approver":    req.SecondID,
			"solo_mode":          req.SecondID == "",
		},
	}); err != nil {
		return "", nil, err
	}
	if err := m.recordAuditTx(ctx, w, AuditEvent{
		Actor:  req.InitiatorID,
		Action: AuditCredentialReplaced,
		Target: cur.ID,
		Details: map[string]any{
			"target_id":          cur.ID,
			"name":               name,
			"kind":               kind,
			"secret_ref":         newSecretRef,
			"two_person_request": req.ID,
			"initiator_id":       req.InitiatorID,
			"second_approver":    req.SecondID,
			"solo_mode":          req.SecondID == "",
			"version":            nextVersion,
		},
	}); err != nil {
		return "", nil, err
	}
	if err := m.recordAuditTx(ctx, w, AuditEvent{
		Actor:  req.InitiatorID,
		Action: AuditTargetSaved,
		Target: cur.ID,
		Details: map[string]any{
			"target_id":          cur.ID,
			"name":               name,
			"kind":               kind,
			"enabled":            enabled,
			"secret_ref":         newSecretRef,
			"secret_set":         newSecretRef != "",
			"secret_changed":     secretChanged,
			"two_person_request": req.ID,
			"version":            nextVersion,
		},
	}); err != nil {
		return "", nil, err
	}

	afterCommit := func(cbCtx context.Context) {
		if oldSecretRef != "" && newSecretRef != "" && oldSecretRef != newSecretRef && m.secrets != nil {
			_ = m.secrets.Delete(context.WithoutCancel(cbCtx), oldSecretRef)
		}
		if m.audit != nil {
			if _, isTx := m.audit.(TxAuditSink); !isTx {
				m.recordAuditBestEffort(cbCtx, AuditEvent{
					Actor:  req.InitiatorID,
					Action: AuditCredentialReplaced,
					Target: cur.ID,
					Details: map[string]any{
						"target_id":          cur.ID,
						"name":               name,
						"secret_ref":         newSecretRef,
						"two_person_request": req.ID,
						"second_approver":    req.SecondID,
						"solo_mode":          req.SecondID == "",
					},
				})
			}
		}
		m.publishStorageStatusBestEffort(cbCtx)
	}
	return fmt.Sprintf("backup_target:%s:v%d", cur.ID, nextVersion), afterCommit, nil
}

// DeleteTargetManaged deletes a backup target with desktop-only gating, RBAC check,
// and confirm_name validation (storage.proto, Master Plan C22).
func (m *Manager) DeleteTargetManaged(ctx context.Context, in DeleteTargetManagedInput) error {
	if isMobileOrH5Client(in.ClientKind) {
		return newWireErr(ErrDesktopRequired, "deleting a backup target requires a desktop client", nil)
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" && m.policy != nil {
		return newWireErr(ErrUnauthenticated, "actor_id is required", nil)
	}
	if err := m.requireManageActor(ctx, actor); err != nil {
		return err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return newWireErr(ErrInvalidArgument, "target id is required", nil)
	}
	cur, err := m.GetTarget(ctx, id)
	if err != nil {
		return err
	}
	if confirm := strings.TrimSpace(in.ConfirmName); confirm != "" && confirm != cur.Name {
		return newWireErr(ErrInvalidArgument, fmt.Sprintf("confirm_name %q does not match target name %q", confirm, cur.Name), nil)
	}
	if err := m.DeleteTarget(ctx, id, actor); err != nil {
		return err
	}
	m.publishStorageStatusBestEffort(ctx)
	return nil
}

// --- Policy and validation helpers ---

func (m *Manager) requireViewActor(ctx context.Context, actorID string) error {
	if m.policy == nil {
		return nil
	}
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return newWireErr(ErrUnauthenticated, "authentication required", nil)
	}
	actor, err := m.policy.LoadActor(ctx, actorID)
	if err != nil {
		return mapPolicyLoadError(err)
	}
	dec := m.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "hub.view",
		Target: policy.Target{Scope: policy.ScopeAll},
	})
	if dec.Effect == policy.EffectAllow || dec.Effect == policy.EffectReadOnly {
		return nil
	}
	return mapPolicyDecision(dec)
}

func (m *Manager) requireManageActor(ctx context.Context, actorID string) error {
	if m.policy == nil {
		return nil
	}
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return newWireErr(ErrUnauthenticated, "authentication required", nil)
	}
	actor, err := m.policy.LoadActor(ctx, actorID)
	if err != nil {
		return mapPolicyLoadError(err)
	}
	dec := m.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "storage.targets",
		Target: policy.Target{Scope: policy.ScopeAll},
	})
	if dec.Allowed {
		return nil
	}
	return mapPolicyDecision(dec)
}

func (m *Manager) requireSuperAdminActor(ctx context.Context, actorID string) error {
	if m.policy == nil {
		return nil
	}
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return newWireErr(ErrUnauthenticated, "authentication required", nil)
	}
	actor, err := m.policy.LoadActor(ctx, actorID)
	if err != nil {
		return mapPolicyLoadError(err)
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return newWireErr(ErrMemberDeactivated, "caller account is not active", nil)
	}
	if actor.IsOwner {
		return nil
	}
	nowMs := m.now().UTC().UnixMilli()
	for _, g := range actor.Roles {
		if policy.IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Role == policy.RoleSuperAdmin && g.Scope == policy.ScopeAll {
			return nil
		}
	}
	return newWireErr(ErrSuperAdminOnly, "this backup action requires super_admin", nil)
}

func mapPolicyLoadError(err error) error {
	if errors.Is(err, policy.ErrNotFound) {
		return newWireErr(ErrUnauthenticated, "caller member not found", err)
	}
	return fmt.Errorf("backup: load actor policy: %w", err)
}

func mapPolicyDecision(dec policy.Decision) error {
	switch dec.Reason {
	case policy.ReasonMemberDeactivated:
		return newWireErr(ErrMemberDeactivated, dec.Message, nil)
	case policy.ReasonSuperAdminOnly:
		return newWireErr(ErrSuperAdminOnly, dec.Message, nil)
	default:
		return newWireErr(ErrRoleDenied, dec.Message, nil)
	}
}

func mapSecretsError(err error) error {
	if errors.Is(err, secrets.ErrLocked) {
		return newWireErr(ErrSecretsLocked, "hub secrets store is locked", err)
	}
	return fmt.Errorf("backup: secrets: %w", err)
}

func (m *Manager) normalizeExtraRecipients(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if err := m.encrypter.ValidateRecipient(r); err != nil {
			return nil, err
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	return out, nil
}

func validateCreateSecretRequirement(kind targets.Kind, spec targets.TargetSpec, secretProvided bool) error {
	switch kind {
	case targets.KindS3:
		if !secretProvided {
			return newWireErr(ErrSecretRequired, "s3 backup target requires secret_access_key", nil)
		}
	case targets.KindGit:
		if spec.Git != nil && spec.Git.AuthKind == targets.GitAuthHTTPSToken && !secretProvided {
			return newWireErr(ErrSecretRequired, "git backup target with https_token requires a token", nil)
		}
	}
	return nil
}

func existingCredentialsChanged(existing Target, next targets.TargetSpec) bool {
	if !existing.SecretSet {
		return false
	}
	curSpec := existing.ToSpec("")
	if err := targets.ParseConfig(&curSpec); err != nil {
		return false
	}
	if existing.Kind != next.Kind {
		return true
	}
	switch existing.Kind {
	case targets.KindS3:
		if curSpec.S3 != nil && next.S3 != nil {
			return curSpec.S3.AccessKeyID != next.S3.AccessKeyID
		}
	case targets.KindNAS:
		if curSpec.NAS != nil && next.NAS != nil {
			return curSpec.NAS.Username != next.NAS.Username
		}
	case targets.KindGit:
		if curSpec.Git != nil && next.Git != nil {
			return curSpec.Git.AuthKind != next.Git.AuthKind
		}
	}
	return false
}

func generateGitTargetEd25519Key() (priv secrets.Secret, pubAuthorized string, err error) {
	pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("backup: generate ed25519 key: %w", err)
	}
	defer func() {
		for i := range privKey {
			privKey[i] = 0
		}
	}()
	sshPub, err := ssh.NewPublicKey(pubKey)
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("backup: convert ssh public key: %w", err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(privKey, "guildhall-backup-deploy-key")
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("backup: marshal ssh private key: %w", err)
	}
	defer func() {
		for i := range pemBlock.Bytes {
			pemBlock.Bytes[i] = 0
		}
	}()
	var buf bytes.Buffer
	if err := pem.Encode(&buf, pemBlock); err != nil {
		return secrets.Secret{}, "", fmt.Errorf("backup: encode ssh private key: %w", err)
	}
	raw := buf.Bytes()
	sec := secrets.NewSecretBytes(raw)
	secrets.ZeroBytes(raw)
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " guildhall-backup"
	return sec, pubLine, nil
}

func (m *Manager) publishStorageStatusBestEffort(ctx context.Context) {
	list, err := m.ListTargets(ctx)
	if err != nil {
		return
	}
	protoTargets := make([]*v1.BackupTarget, 0, len(list))
	for _, t := range list {
		protoTargets = append(protoTargets, TargetToProto(t))
	}
	raw, err := protojson.Marshal(&v1.StorageStatus{Targets: protoTargets})
	if err != nil {
		return
	}
	_ = m.store.Tx(ctx, func(w *store.Writer) error {
		_, aerr := w.AppendEvent(ctx, "hub", "storage.status", raw)
		return aerr
	})
}

func targetAuditSnapshot(t *Target) map[string]any {
	if t == nil {
		return map[string]any{"exists": false}
	}
	return map[string]any{
		"exists":      true,
		"target_id":   t.ID,
		"name":        t.Name,
		"kind":        string(t.Kind),
		"enabled":     t.Enabled,
		"secret_ref":  t.SecretRef,
		"secret_set":  t.SecretSet,
		"extra_count": len(t.ExtraRecipients),
		"version":     t.Version,
	}
}

func payloadString(m map[string]any, key, fallback string) string {
	if m != nil {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return fallback
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}
