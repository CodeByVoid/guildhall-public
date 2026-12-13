package remote

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// Service owns the hub's single Git archive remote (table `archive_remote` and
// `archive_push_state`), ed25519 deploy key generation, 6-check connectivity runner,
// fast-forward-only archive pusher, lag monitor, and two-person credential replacement.
type Service struct {
	hubRoot          string
	archiveDir       string
	scratchBaseDir   string
	store            *store.Store
	secrets          *secrets.Store
	policy           *policy.Engine
	twoperson        *twoperson.Manager
	verifier         TokenVerifier
	deleter          Deleter
	alerts           AlertRaiser
	audit            AuditSink
	metrics          Metrics
	gitBin           string
	httpClient       *http.Client
	gitCAFile        string
	lookupHost       LookupHostFunc
	dial             DialFunc
	lagAlertAfter    time.Duration
	lagCriticalAfter time.Duration
	now              func() time.Time
	logger           *slog.Logger

	testRunning atomic.Bool
	projMuMap   sync.Mutex
	projLocks   map[string]*sync.Mutex
}

// New constructs a Git archive remote Service from cfg.
// If cfg.TwoPerson is provided, New automatically registers the two-person executor for
// `replace_archive_credentials` so confirmations and 10-minute solo-mode delays apply cleanly.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, newError(ErrInvalidArgument, "store is required", nil)
	}
	if cfg.Secrets == nil {
		return nil, newError(ErrInvalidArgument, "secrets store is required", nil)
	}

	hubRoot := strings.TrimSpace(cfg.HubRoot)
	if hubRoot != "" {
		abs, err := filepath.Abs(hubRoot)
		if err != nil {
			return nil, fmt.Errorf("archive/remote: resolve HubRoot: %w", err)
		}
		hubRoot = abs
	}
	archiveDir := strings.TrimSpace(cfg.ArchiveDir)
	if archiveDir == "" && hubRoot != "" {
		archiveDir = filepath.Join(hubRoot, "archive")
	}
	scratchBase := strings.TrimSpace(cfg.ScratchBaseDir)
	if scratchBase == "" && hubRoot != "" {
		scratchBase = filepath.Join(hubRoot, "backups", "drills")
	}

	gitBin := strings.TrimSpace(cfg.GitBin)
	if gitBin == "" {
		gitBin = "git"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				TLSHandshakeTimeout: 10 * time.Second,
				MaxIdleConns:        8,
				IdleConnTimeout:     60 * time.Second,
			},
		}
	}
	lookup := cfg.LookupHost
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	dial := cfg.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	lagWarn := cfg.LagAlertAfter
	if lagWarn <= 0 {
		lagWarn = DefaultLagAlertAfter
	}
	lagCrit := cfg.LagCriticalAfter
	if lagCrit <= 0 {
		lagCrit = DefaultLagCriticalAfter
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	svc := &Service{
		hubRoot:          hubRoot,
		archiveDir:       archiveDir,
		scratchBaseDir:   scratchBase,
		store:            cfg.Store,
		secrets:          cfg.Secrets,
		policy:           cfg.Policy,
		twoperson:        cfg.TwoPerson,
		verifier:         cfg.Verifier,
		deleter:          cfg.Deleter,
		alerts:           cfg.Alerts,
		audit:            cfg.Audit,
		metrics:          cfg.Metrics,
		gitBin:           gitBin,
		httpClient:       httpClient,
		gitCAFile:        strings.TrimSpace(cfg.GitCAFile),
		lookupHost:       lookup,
		dial:             dial,
		lagAlertAfter:    lagWarn,
		lagCriticalAfter: lagCrit,
		now:              nowFn,
		logger:           logger,
		projLocks:        make(map[string]*sync.Mutex),
	}
	if cfg.TwoPerson != nil {
		svc.RegisterTwoPersonExecutor(cfg.TwoPerson)
	}
	return svc, nil
}

// RegisterTwoPersonExecutor registers the atomic SQLite executor for `replace_archive_credentials`
// on tp so confirmations by a second super_admin/owner or 10-minute solo-mode delays apply changes
// atomically with hash-chained audit entries and zero secret values in payload_json.
func (s *Service) RegisterTwoPersonExecutor(tp *twoperson.Manager) {
	if tp == nil {
		return
	}
	tp.RegisterExecutor(twoperson.ActionReplaceArchiveCredentials, twoperson.ActionExecutorFunc(s.executeTwoPersonReplaceTx))
}

// Get returns the configured Git archive remote (plus per-project push states),
// or (nil, nil) when no archive remote has been configured yet.
func (s *Service) Get(ctx context.Context) (*Remote, error) {
	var rem *Remote
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var loadErr error
		rem, loadErr = loadRemote(ctx, r)
		if loadErr != nil || rem == nil {
			return loadErr
		}
		projs, perr := loadProjectPushStates(ctx, r)
		if perr != nil {
			return perr
		}
		rem.Projects = projs
		return nil
	})
	if err != nil {
		return nil, err
	}
	if rem == nil {
		return nil, nil
	}
	rem.SecretSet = s.secretExists(rem.SecretRef)
	return rem, nil
}

// GetForActor enforces hub.view authorization (allowing admins, super_admins, and read-only
// hub viewers; denying plain members/builders/developers) before returning the archive remote.
func (s *Service) GetForActor(ctx context.Context, actorID string) (*Remote, error) {
	if err := s.requireViewActor(ctx, actorID); err != nil {
		return nil, err
	}
	return s.Get(ctx)
}

// Save creates or updates the hub's Git archive remote.
//
// Rules enforced:
//   - Desktop-only mutation (mobile/H5 refused with permission_denied/desktop_required).
//   - Creating the remote or updating non-credential metadata requires `storage.targets` (admin/super_admin).
//   - Changing URL, auth_kind, token, or SSH deploy key of an already-saved remote goes through
//     `twoperson.Manager` (`replace_archive_credentials`: requires 2nd super_admin/owner, or 10m solo delay
//     when a lone super_admin runs the hub). Any new secret is staged encrypted in `secrets.Store` and
//     referenced strictly by `new_secret_ref` in `two_person_request.payload_json`.
//   - `ssh_deploy_key` generates an ed25519 key pair in `secrets.Store` and returns the OpenSSH public key.
//   - `https_token` is write-only via `secrets.Store.Put` and is never returned, logged, or audited.
func (s *Service) Save(ctx context.Context, in SaveInput) (SaveResult, error) {
	defer in.Token.Zero()

	if isMobileOrH5Client(in.ClientKind) {
		return SaveResult{}, newError(ErrDesktopRequired, "configuring the archive remote requires a desktop client", nil)
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" && s.policy != nil {
		return SaveResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if actor == "" {
		actor = "system"
	}

	// Resolve effective URL (supporting either url or url_template for repo_per_project).
	rawURL := strings.TrimSpace(in.URL)
	urlTmpl := strings.TrimSpace(in.URLTemplate)
	if in.Layout == LayoutRepoPerProject {
		if urlTmpl != "" && rawURL == "" {
			rawURL = urlTmpl
		} else if urlTmpl != "" && rawURL != "" && urlTmpl != rawURL {
			return SaveResult{}, newError(ErrInvalidArgument, "url and url_template must match when both are set", nil)
		}
	}

	_, branchTmpl, err := ValidateArchiveConfig(rawURL, in.AuthKind, in.Layout, in.BranchTemplate)
	if err != nil {
		return SaveResult{}, err
	}

	existing, err := s.Get(ctx)
	if err != nil {
		return SaveResult{}, err
	}

	if existing != nil && in.ExpectedVersion > 0 && existing.Version != in.ExpectedVersion {
		return SaveResult{}, newVersionConflictError(existing)
	}

	// Determine whether this change modifies URL or credentials of an already-saved remote.
	tokenReplacing := in.TokenProvided && !in.Token.IsEmpty()
	isCredentialOrURLChange := existing != nil && (existing.URL != rawURL ||
		existing.AuthKind != in.AuthKind ||
		tokenReplacing ||
		in.GenerateSSHKey)

	// Enforce authorization: non-credential changes require storage.targets (admin/super_admin);
	// credential/URL replacements are authorized via twoperson (super_admin) when wired.
	if !isCredentialOrURLChange {
		if err := s.requireManageActor(ctx, actor); err != nil {
			return SaveResult{}, err
		}
	}

	// First-time creation validation for secrets.
	if existing == nil {
		if in.AuthKind == AuthHTTPSToken && !tokenReplacing {
			return SaveResult{}, newError(ErrSecretRequired, "https_token requires a non-empty token", nil)
		}
	} else if in.AuthKind == AuthHTTPSToken && existing.AuthKind != AuthHTTPSToken && !tokenReplacing {
		return SaveResult{}, newError(ErrSecretRequired, "switching to https_token requires a non-empty token", nil)
	}

	// Two-person flow when changing URL or credentials of an already-saved remote.
	if isCredentialOrURLChange && s.twoperson != nil {
		return s.initiateTwoPersonReplace(ctx, existing, in, actor, rawURL, branchTmpl)
	}
	if isCredentialOrURLChange && s.policy != nil {
		if err := s.requireSuperAdminActor(ctx, actor); err != nil {
			return SaveResult{}, err
		}
	}

	// Direct apply (initial save, non-credential/URL update, or unit test without twoperson).
	nowMs := s.now().UTC().UnixMilli()
	var (
		newSecretRef  string
		oldSecretRef  string
		sshPubKey     string
		secretChanged bool
		stagedNewRef  string
	)
	if existing != nil {
		newSecretRef = existing.SecretRef
		oldSecretRef = existing.SecretRef
		sshPubKey = existing.SSHPublicKey
	}

	switch in.AuthKind {
	case AuthSSHDeployKey:
		needNewKey := existing == nil || existing.AuthKind != AuthSSHDeployKey || in.GenerateSSHKey || !s.secretExists(newSecretRef)
		if needNewKey {
			priv, pubLine, kerr := generateEd25519DeployKey()
			if kerr != nil {
				return SaveResult{}, kerr
			}
			defer priv.Zero()
			ref := "archive/remote-" + ulid.Make().String()
			if perr := s.secrets.Put(ctx, ref, priv); perr != nil {
				return SaveResult{}, mapSecretsError(perr)
			}
			stagedNewRef = ref
			newSecretRef = ref
			sshPubKey = pubLine
			secretChanged = true
		}
	case AuthHTTPSToken:
		sshPubKey = ""
		if tokenReplacing {
			ref := "archive/remote-" + ulid.Make().String()
			if perr := s.secrets.Put(ctx, ref, in.Token); perr != nil {
				return SaveResult{}, mapSecretsError(perr)
			}
			stagedNewRef = ref
			newSecretRef = ref
			secretChanged = true
		}
	}

	// Preserve or update host_key_pin & status.
	hostKeyPin := ""
	status := StatusUntested
	var (
		lastTestAt     *int64
		lastTestResult string
		lastPushAt     *int64
		lagSeconds     *int64
	)
	if existing != nil {
		urlOrAuthOrLayoutChanged := existing.URL != rawURL || existing.AuthKind != in.AuthKind || existing.Layout != in.Layout || secretChanged
		if !urlOrAuthOrLayoutChanged {
			hostKeyPin = existing.HostKeyPin
			status = existing.Status
			lastTestAt = existing.LastTestAt
			if existing.LastTest != nil {
				if raw, merr := json.Marshal(existing.LastTest); merr == nil {
					lastTestResult = string(raw)
				}
			}
		}
		lastPushAt = existing.LastPushAt
		lagSeconds = existing.LagSeconds
	}
	if in.ConfirmHostKey != nil && strings.TrimSpace(*in.ConfirmHostKey) != "" {
		// Allow explicit fingerprint confirmation without overwriting a richer authorized_key pin
		// that already matches the same fingerprint.
		confirmed := strings.TrimSpace(*in.ConfirmHostKey)
		if hostKeyPin == "" || fingerprintForPin(hostKeyPin) != confirmed {
			hostKeyPin = confirmed
		}
	}

	var savedVersion int64 = 1
	if existing != nil {
		savedVersion = existing.Version + 1
	}

	oldAudit := remoteAuditSnapshot(existing)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if existing == nil {
			_, ierr := w.ExecContext(ctx, `
				INSERT INTO archive_remote (
					id, url, auth_kind, secret_ref, ssh_public_key, host_key_pin,
					layout, branch_template, last_push_at, lag_seconds, status,
					last_test_at, last_test_result, version, updated_by, updated_at
				) VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
				rawURL, string(in.AuthKind), nullableString(newSecretRef), nullableString(sshPubKey), nullableString(hostKeyPin),
				string(in.Layout), branchTmpl, nullableInt64(lastPushAt), nullableInt64(lagSeconds), string(status),
				nullableInt64(lastTestAt), nullableString(lastTestResult), actor, nowMs,
			)
			if ierr != nil {
				return fmt.Errorf("archive/remote: insert archive_remote: %w", ierr)
			}
		} else {
			res, uerr := w.ExecContext(ctx, `
				UPDATE archive_remote
				   SET url = ?, auth_kind = ?, secret_ref = ?, ssh_public_key = ?, host_key_pin = ?,
				       layout = ?, branch_template = ?, status = ?, last_test_at = ?, last_test_result = ?,
				       version = ?, updated_by = ?, updated_at = ?
				 WHERE id = 1 AND version = ?`,
				rawURL, string(in.AuthKind), nullableString(newSecretRef), nullableString(sshPubKey), nullableString(hostKeyPin),
				string(in.Layout), branchTmpl, string(status), nullableInt64(lastTestAt), nullableString(lastTestResult),
				savedVersion, actor, nowMs, existing.Version,
			)
			if uerr != nil {
				return fmt.Errorf("archive/remote: update archive_remote: %w", uerr)
			}
			aff, _ := res.RowsAffected()
			if aff == 0 {
				return newVersionConflictError(existing)
			}
		}

		newAudit := map[string]any{
			"url":                  rawURL,
			"auth_kind":            string(in.AuthKind),
			"layout":               string(in.Layout),
			"branch_template":      branchTmpl,
			"secret_ref":           newSecretRef,
			"secret_set":           newSecretRef != "",
			"host_key_fingerprint": fingerprintForPin(hostKeyPin),
			"status":               string(status),
			"version":              savedVersion,
		}
		if secretChanged {
			newAudit["secret_changed"] = true
			newAudit["credential_status"] = "changed"
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor,
			Action: AuditSettingChanged,
			Target: "archive_remote",
			Details: map[string]any{
				"key":            "archive_remote",
				"old":            oldAudit,
				"new":            newAudit,
				"secret_changed": secretChanged,
			},
		}); err != nil {
			return err
		}
		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor,
			Action: AuditArchiveRemoteSave,
			Target: "archive_remote",
			Details: map[string]any{
				"url":            rawURL,
				"auth_kind":      string(in.AuthKind),
				"layout":         string(in.Layout),
				"secret_ref":     newSecretRef,
				"secret_changed": secretChanged,
				"version":        savedVersion,
			},
		}); err != nil {
			return err
		}
		return s.appendStorageStatusTx(ctx, w, status, lastPushAt, lagSeconds)
	})
	if err != nil {
		if stagedNewRef != "" {
			_ = s.secrets.Delete(context.WithoutCancel(ctx), stagedNewRef)
		}
		return SaveResult{}, err
	}

	// Best-effort cleanup of superseded secret file after commit.
	if oldSecretRef != "" && newSecretRef != "" && oldSecretRef != newSecretRef {
		_ = s.secrets.Delete(context.WithoutCancel(ctx), oldSecretRef)
	}

	// If audit sink is non-transactional, record outside tx.
	if s.audit != nil {
		if _, isTx := s.audit.(TxAuditSink); !isTx {
			s.recordAuditBestEffort(ctx, AuditEvent{
				Actor:  actor,
				Action: AuditSettingChanged,
				Target: "archive_remote",
				Details: map[string]any{
					"key":            "archive_remote",
					"old":            oldAudit,
					"new":            map[string]any{"url": rawURL, "auth_kind": string(in.AuthKind), "layout": string(in.Layout), "version": savedVersion},
					"secret_changed": secretChanged,
				},
			})
			s.recordAuditBestEffort(ctx, AuditEvent{
				Actor:  actor,
				Action: AuditArchiveRemoteSave,
				Target: "archive_remote",
				Details: map[string]any{
					"url":            rawURL,
					"auth_kind":      string(in.AuthKind),
					"layout":         string(in.Layout),
					"secret_ref":     newSecretRef,
					"secret_changed": secretChanged,
					"version":        savedVersion,
				},
			})
		}
	}

	saved, err := s.Get(ctx)
	if err != nil {
		return SaveResult{}, err
	}
	return SaveResult{Remote: saved}, nil
}

func (s *Service) initiateTwoPersonReplace(
	ctx context.Context,
	existing *Remote,
	in SaveInput,
	actor string,
	rawURL string,
	branchTmpl string,
) (SaveResult, error) {
	var (
		stagedRef     string
		newSSHPubKey  = existing.SSHPublicKey
		secretChanged bool
	)

	tokenReplacing := in.TokenProvided && !in.Token.IsEmpty()
	switch in.AuthKind {
	case AuthSSHDeployKey:
		needNewKey := existing.AuthKind != AuthSSHDeployKey || in.GenerateSSHKey || !s.secretExists(existing.SecretRef)
		if needNewKey {
			priv, pubLine, err := generateEd25519DeployKey()
			if err != nil {
				return SaveResult{}, err
			}
			defer priv.Zero()
			stagedRef = "archive/remote-" + ulid.Make().String()
			if err := s.secrets.Put(ctx, stagedRef, priv); err != nil {
				return SaveResult{}, mapSecretsError(err)
			}
			newSSHPubKey = pubLine
			secretChanged = true
		}
	case AuthHTTPSToken:
		newSSHPubKey = ""
		if tokenReplacing {
			stagedRef = "archive/remote-" + ulid.Make().String()
			if err := s.secrets.Put(ctx, stagedRef, in.Token); err != nil {
				return SaveResult{}, mapSecretsError(err)
			}
			secretChanged = true
		}
	}

	// Non-secret payload ONLY (secret_ref / new_secret_ref / ssh_public_key — never raw secret values).
	payload := map[string]any{
		"url":                rawURL,
		"auth_kind":          string(in.AuthKind),
		"layout":             string(in.Layout),
		"branch_template":    branchTmpl,
		"old_secret_ref":     existing.SecretRef,
		"expected_version":   existing.Version,
		"url_changed":        existing.URL != rawURL,
		"credential_changed": secretChanged,
	}
	if stagedRef != "" {
		payload["new_secret_ref"] = stagedRef
	}
	if newSSHPubKey != "" {
		payload["ssh_public_key"] = newSSHPubKey
	}
	if in.ConfirmHostKey != nil && strings.TrimSpace(*in.ConfirmHostKey) != "" {
		payload["confirm_host_key"] = strings.TrimSpace(*in.ConfirmHostKey)
	}

	tpReq, err := s.twoperson.Request(ctx, twoperson.RequestInput{
		Action:      twoperson.ActionReplaceArchiveCredentials,
		Target:      "archive_remote",
		Summary:     fmt.Sprintf("Replace Git archive remote configuration (%s)", rawURL),
		Payload:     payload,
		InitiatorID: actor,
		ClientKind:  in.ClientKind,
	})
	if err != nil {
		if stagedRef != "" {
			_ = s.secrets.Delete(context.WithoutCancel(ctx), stagedRef)
		}
		return SaveResult{}, err
	}
	return SaveResult{
		Remote:    existing,
		TwoPerson: &tpReq,
	}, nil
}

func (s *Service) executeTwoPersonReplaceTx(ctx context.Context, w *store.Writer, req twoperson.Request) (string, func(context.Context), error) {
	cur, err := loadRemote(ctx, w)
	if err != nil {
		return "", nil, err
	}
	if cur == nil {
		return "", nil, newError(ErrNotFound, "archive remote no longer exists", nil)
	}

	p := req.Payload
	newURL := payloadString(p, "url", cur.URL)
	newAuth := AuthKind(payloadString(p, "auth_kind", string(cur.AuthKind)))
	newLayout := Layout(payloadString(p, "layout", string(cur.Layout)))
	newBranch := payloadString(p, "branch_template", cur.BranchTemplate)
	newSecretRef := payloadString(p, "new_secret_ref", cur.SecretRef)
	oldSecretRef := payloadString(p, "old_secret_ref", cur.SecretRef)
	newSSHPub := payloadString(p, "ssh_public_key", "")
	if newAuth == AuthSSHDeployKey && newSSHPub == "" {
		newSSHPub = cur.SSHPublicKey
	}
	if newAuth == AuthHTTPSToken {
		newSSHPub = ""
	}
	secretChanged, _ := p["credential_changed"].(bool)
	urlChanged := newURL != cur.URL

	hostKeyPin := cur.HostKeyPin
	if urlChanged || newAuth != cur.AuthKind {
		hostKeyPin = ""
	}
	if confirmHK := payloadString(p, "confirm_host_key", ""); confirmHK != "" {
		hostKeyPin = confirmHK
	}

	nowMs := s.now().UTC().UnixMilli()
	nextVersion := cur.Version + 1
	oldAudit := remoteAuditSnapshot(cur)

	res, err := w.ExecContext(ctx, `
		UPDATE archive_remote
		   SET url = ?, auth_kind = ?, secret_ref = ?, ssh_public_key = ?, host_key_pin = ?,
		       layout = ?, branch_template = ?, status = 'untested',
		       last_test_at = NULL, last_test_result = NULL,
		       version = ?, updated_by = ?, updated_at = ?
		 WHERE id = 1 AND version = ?`,
		newURL, string(newAuth), nullableString(newSecretRef), nullableString(newSSHPub), nullableString(hostKeyPin),
		string(newLayout), newBranch, nextVersion, req.InitiatorID, nowMs, cur.Version,
	)
	if err != nil {
		return "", nil, fmt.Errorf("archive/remote: apply two-person update: %w", err)
	}
	aff, _ := res.RowsAffected()
	if aff == 0 {
		return "", nil, newVersionConflictError(cur)
	}

	newAudit := map[string]any{
		"url":                  newURL,
		"auth_kind":            string(newAuth),
		"layout":               string(newLayout),
		"branch_template":      newBranch,
		"secret_ref":           newSecretRef,
		"secret_set":           newSecretRef != "",
		"host_key_fingerprint": fingerprintForPin(hostKeyPin),
		"status":               string(StatusUntested),
		"version":              nextVersion,
		"two_person_request":   req.ID,
		"second_approver":      req.SecondID,
		"solo_mode":            req.SecondID == "",
	}
	if secretChanged {
		newAudit["secret_changed"] = true
		newAudit["credential_status"] = "changed"
	}

	if err := s.recordAuditTx(ctx, w, AuditEvent{
		Actor:  req.InitiatorID,
		Action: AuditSettingChanged,
		Target: "archive_remote",
		Details: map[string]any{
			"key":                "archive_remote",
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
	if err := s.recordAuditTx(ctx, w, AuditEvent{
		Actor:  req.InitiatorID,
		Action: AuditArchiveRemoteSave,
		Target: "archive_remote",
		Details: map[string]any{
			"url":                newURL,
			"auth_kind":          string(newAuth),
			"layout":             string(newLayout),
			"secret_ref":         newSecretRef,
			"secret_changed":     secretChanged,
			"two_person_request": req.ID,
			"second_approver":    req.SecondID,
			"solo_mode":          req.SecondID == "",
			"version":            nextVersion,
		},
	}); err != nil {
		return "", nil, err
	}
	if err := s.appendStorageStatusTx(ctx, w, StatusUntested, cur.LastPushAt, cur.LagSeconds); err != nil {
		return "", nil, err
	}

	afterCommit := func(cbCtx context.Context) {
		if oldSecretRef != "" && newSecretRef != "" && oldSecretRef != newSecretRef {
			_ = s.secrets.Delete(context.WithoutCancel(cbCtx), oldSecretRef)
		}
		if s.audit != nil {
			if _, isTx := s.audit.(TxAuditSink); !isTx {
				s.recordAuditBestEffort(cbCtx, AuditEvent{
					Actor:  req.InitiatorID,
					Action: AuditSettingChanged,
					Target: "archive_remote",
					Details: map[string]any{
						"key":                "archive_remote",
						"old":                oldAudit,
						"new":                newAudit,
						"secret_changed":     secretChanged,
						"two_person_request": req.ID,
					},
				})
			}
		}
	}
	return fmt.Sprintf("archive_remote:v%d", nextVersion), afterCommit, nil
}

// --- SQLite query helpers ---

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func loadRemote(ctx context.Context, q queryRower) (*Remote, error) {
	var (
		rem          Remote
		authKindStr  string
		secretRef    sql.NullString
		sshPubKey    sql.NullString
		hostKeyPin   sql.NullString
		layoutStr    string
		lastPushAt   sql.NullInt64
		lagSeconds   sql.NullInt64
		statusStr    string
		lastTestAt   sql.NullInt64
		lastTestJSON sql.NullString
		updatedBy    sql.NullString
		updatedAt    sql.NullInt64
	)

	err := q.QueryRowContext(ctx, `
		SELECT url, auth_kind, secret_ref, ssh_public_key, host_key_pin,
		       layout, branch_template, last_push_at, lag_seconds, status,
		       last_test_at, last_test_result, version, updated_by, updated_at
		  FROM archive_remote
		 WHERE id = 1`).Scan(
		&rem.URL, &authKindStr, &secretRef, &sshPubKey, &hostKeyPin,
		&layoutStr, &rem.BranchTemplate, &lastPushAt, &lagSeconds, &statusStr,
		&lastTestAt, &lastTestJSON, &rem.Version, &updatedBy, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("archive/remote: query archive_remote: %w", err)
	}

	rem.AuthKind = AuthKind(authKindStr)
	rem.Layout = Layout(layoutStr)
	rem.Status = Status(statusStr)
	if secretRef.Valid {
		rem.SecretRef = secretRef.String
	}
	if sshPubKey.Valid {
		rem.SSHPublicKey = sshPubKey.String
	}
	if hostKeyPin.Valid {
		rem.HostKeyPin = hostKeyPin.String
		rem.HostKeyFingerprint = fingerprintForPin(hostKeyPin.String)
	}
	if lastPushAt.Valid {
		v := lastPushAt.Int64
		rem.LastPushAt = &v
	}
	if lagSeconds.Valid {
		v := lagSeconds.Int64
		rem.LagSeconds = &v
	}
	if lastTestAt.Valid {
		v := lastTestAt.Int64
		rem.LastTestAt = &v
	}
	if lastTestJSON.Valid && strings.TrimSpace(lastTestJSON.String) != "" {
		var tr TestResult
		if json.Unmarshal([]byte(lastTestJSON.String), &tr) == nil {
			rem.LastTest = &tr
		}
	}
	if updatedBy.Valid {
		rem.UpdatedBy = updatedBy.String
	}
	if updatedAt.Valid {
		v := updatedAt.Int64
		rem.UpdatedAt = &v
	}
	return &rem, nil
}

func loadProjectPushStates(ctx context.Context, q queryRower) ([]ProjectPushState, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT s.project_id, COALESCE(p.name, ''), COALESCE(s.last_pushed_commit, ''),
		       s.last_push_at, s.oldest_unpushed_at, s.consecutive_failures, COALESCE(s.last_error, '')
		  FROM archive_push_state s
		  LEFT JOIN project p ON p.id = s.project_id
		 ORDER BY s.project_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("archive/remote: list archive_push_state: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ProjectPushState
	for rows.Next() {
		var (
			ps               ProjectPushState
			lastPushAt       sql.NullInt64
			oldestUnpushedAt sql.NullInt64
		)
		if err := rows.Scan(
			&ps.ProjectID, &ps.ProjectName, &ps.LastPushedCommit,
			&lastPushAt, &oldestUnpushedAt, &ps.ConsecutiveFailures, &ps.LastError,
		); err != nil {
			return nil, fmt.Errorf("archive/remote: scan archive_push_state: %w", err)
		}
		if lastPushAt.Valid {
			v := lastPushAt.Int64
			ps.LastPushAt = &v
		}
		if oldestUnpushedAt.Valid {
			v := oldestUnpushedAt.Int64
			ps.OldestUnpushedAt = &v
		}
		out = append(out, ps)
	}
	return out, rows.Err()
}

// --- Policy, secrets, audit, events, and scratch helpers ---

func (s *Service) requireViewActor(ctx context.Context, actorID string) error {
	if s.policy == nil {
		return nil
	}
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return newError(ErrUnauthenticated, "authentication required", nil)
	}
	actor, err := s.policy.LoadActor(ctx, actorID)
	if err != nil {
		return mapPolicyLoadError(err)
	}
	dec := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "hub.view",
		Target: policy.Target{Scope: policy.ScopeAll},
	})
	if dec.Effect == policy.EffectAllow || dec.Effect == policy.EffectReadOnly {
		return nil
	}
	return mapPolicyDecision(dec)
}

func (s *Service) requireManageActor(ctx context.Context, actorID string) error {
	if s.policy == nil {
		return nil
	}
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return newError(ErrUnauthenticated, "authentication required", nil)
	}
	actor, err := s.policy.LoadActor(ctx, actorID)
	if err != nil {
		return mapPolicyLoadError(err)
	}
	dec := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "storage.targets",
		Target: policy.Target{Scope: policy.ScopeAll},
	})
	if dec.Allowed {
		return nil
	}
	return mapPolicyDecision(dec)
}

func (s *Service) requireSuperAdminActor(ctx context.Context, actorID string) error {
	if s.policy == nil {
		return nil
	}
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return newError(ErrUnauthenticated, "authentication required", nil)
	}
	actor, err := s.policy.LoadActor(ctx, actorID)
	if err != nil {
		return mapPolicyLoadError(err)
	}
	nowMs := s.now().UTC().UnixMilli()
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	if actor.IsOwner {
		return nil
	}
	for _, g := range actor.Roles {
		if policy.IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Role == policy.RoleSuperAdmin && g.Scope == policy.ScopeAll {
			return nil
		}
	}
	return newError(ErrSuperAdminOnly, "replacing archive remote credentials requires super_admin", nil)
}

func mapPolicyLoadError(err error) error {
	if errors.Is(err, policy.ErrNotFound) {
		return newError(ErrUnauthenticated, "caller member not found", err)
	}
	return fmt.Errorf("archive/remote: load actor policy: %w", err)
}

func mapPolicyDecision(dec policy.Decision) error {
	switch dec.Reason {
	case policy.ReasonMemberDeactivated:
		return newError(ErrMemberDeactivated, dec.Message, nil)
	case policy.ReasonSuperAdminOnly:
		return newError(ErrSuperAdminOnly, dec.Message, nil)
	default:
		return newError(ErrRoleDenied, dec.Message, nil)
	}
}

func mapSecretsError(err error) error {
	if errors.Is(err, secrets.ErrLocked) {
		return newError(ErrSecretsLocked, "hub secrets store is locked", err)
	}
	return fmt.Errorf("archive/remote: secrets: %w", err)
}

func (s *Service) secretExists(ref string) bool {
	if strings.TrimSpace(ref) == "" || s.secrets == nil {
		return false
	}
	ok, err := s.secrets.Exists(ref)
	return err == nil && ok
}

func (s *Service) loadSecret(ctx context.Context, ref string) (secrets.Secret, error) {
	if strings.TrimSpace(ref) == "" {
		return secrets.Secret{}, nil
	}
	sec, err := s.secrets.Get(ctx, ref)
	if err != nil {
		return secrets.Secret{}, mapSecretsError(err)
	}
	return sec, nil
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

func (s *Service) recordAuditBestEffort(ctx context.Context, ev AuditEvent) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Record(ctx, ev); err != nil {
		s.logger.Warn("archive/remote: audit record failed", "action", ev.Action, "err", err)
	}
}

func (s *Service) raiseAlertBestEffort(ctx context.Context, a Alert) {
	if s.alerts == nil {
		return
	}
	if err := s.alerts.Raise(ctx, a); err != nil {
		s.logger.Warn("archive/remote: raise alert failed", "kind", a.Kind, "dedupe_key", a.DedupeKey, "err", err)
	}
}

func (s *Service) clearAlertBestEffort(ctx context.Context, dedupeKey string) {
	if s.alerts == nil {
		return
	}
	if err := s.alerts.Clear(ctx, dedupeKey); err != nil {
		s.logger.Warn("archive/remote: clear alert failed", "dedupe_key", dedupeKey, "err", err)
	}
}

func (s *Service) appendStorageStatusTx(ctx context.Context, w *store.Writer, status Status, lastPushAt, lagSeconds *int64) error {
	msg := &v1.StorageStatus{
		ArchiveStatus: StatusToProto(status),
	}
	if lastPushAt != nil {
		msg.LastPushAt = proto.Int64(*lastPushAt)
	}
	if lagSeconds != nil {
		msg.LagSeconds = proto.Int64(*lagSeconds)
	}
	raw, err := protojson.Marshal(msg)
	if err != nil {
		return fmt.Errorf("archive/remote: marshal storage.status: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "hub", "storage.status", raw); err != nil {
		return fmt.Errorf("archive/remote: append storage.status event: %w", err)
	}
	return nil
}

func (s *Service) appendTestCompletedTx(ctx context.Context, w *store.Writer, tr TestResult) error {
	raw, err := protojson.Marshal(&v1.TestPayload{
		TestId:    tr.TestID,
		Kind:      "archive_remote",
		SubjectId: "archive_remote",
		Result:    TestResultToProto(&tr),
	})
	if err != nil {
		return fmt.Errorf("archive/remote: marshal test.completed: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "hub", "test.completed", raw); err != nil {
		return fmt.Errorf("archive/remote: append test.completed event: %w", err)
	}
	return nil
}

func (s *Service) makeScratchDir(prefix string) (string, func(), error) {
	base := s.scratchBaseDir
	if base != "" {
		if err := os.MkdirAll(base, 0o700); err != nil {
			return "", nil, fmt.Errorf("archive/remote: mkdir scratch base %s: %w", base, err)
		}
	}
	dir, err := os.MkdirTemp(base, "scratch-"+prefix+"-")
	if err != nil {
		return "", nil, fmt.Errorf("archive/remote: create scratch dir: %w", err)
	}
	cleanupFn := func() {
		if s.deleter != nil {
			if err := s.deleter.Delete(context.Background(), dir); err == nil {
				return
			}
		}
		_ = removeTreeBottomUp(dir)
	}
	return dir, cleanupFn, nil
}

// removeTreeBottomUp removes files and empty subdirectories using only os.Remove (never os.RemoveAll).
func removeTreeBottomUp(root string) error {
	var paths []string
	_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err == nil {
			paths = append(paths, p)
		}
		return nil
	})
	for i := len(paths) - 1; i >= 0; i-- {
		_ = os.Remove(paths[i])
	}
	return nil
}

func remoteAuditSnapshot(r *Remote) map[string]any {
	if r == nil {
		return map[string]any{"configured": false}
	}
	return map[string]any{
		"configured":           true,
		"url":                  r.URL,
		"auth_kind":            string(r.AuthKind),
		"layout":               string(r.Layout),
		"branch_template":      r.BranchTemplate,
		"secret_ref":           r.SecretRef,
		"secret_set":           r.SecretSet,
		"host_key_fingerprint": r.HostKeyFingerprint,
		"status":               string(r.Status),
		"version":              r.Version,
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

func nullableString(s string) sql.NullString {
	if strings.TrimSpace(s) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullableInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}
