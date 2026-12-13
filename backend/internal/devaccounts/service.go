package devaccounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Service owns V6 developer accounts (`developer_account`), read-only vendor checks,
// confirmation & signing gate, live Windows signing summary, devinfo Git remote configuration
// & 6-check connectivity testing, and read-only GitHub team mirror drift reporting (WP-192).
type Service struct {
	store           *store.Store
	settings        *settings.Registry
	secrets         *secrets.Store
	policy          *policy.Engine
	verifier        TokenVerifier
	audit           AuditSink
	alerts          AlertRaiser
	deleter         Deleter
	remoteStore     DevinfoRemoteStore
	ascChecker      ASCChecker
	playChecker     PlayChecker
	windowsProvider WindowsProviderReader
	ghTeams         GitHubTeamReader
	releaseManagers ReleaseManagerLister

	hubRoot        string
	scratchBaseDir string
	gitBin         string
	httpClient     *http.Client
	gitCAFile      string
	lookupHost     LookupHostFunc
	dial           DialFunc
	confirmWindow  time.Duration
	now            func() time.Time
	logger         *slog.Logger

	remoteTestRunning atomic.Bool
	checkMu           sync.Mutex
	activeChecks      map[string]bool
}

// Compile-time interface assertions for WP-120 / WP-112 signing gates.
var (
	_ buildrun.DeveloperAccountChecker = (*Service)(nil)
	_ buildq.DeveloperAccountChecker   = (*Service)(nil)
)

// New constructs a devaccounts.Service from cfg.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, newError(ErrInvalidArgument, "store is required", nil)
	}
	hubRoot := strings.TrimSpace(cfg.HubRoot)
	if hubRoot != "" {
		abs, err := filepath.Abs(hubRoot)
		if err != nil {
			return nil, fmt.Errorf("devaccounts: resolve HubRoot: %w", err)
		}
		hubRoot = abs
	}
	scratchBase := strings.TrimSpace(cfg.ScratchBaseDir)
	if scratchBase == "" && hubRoot != "" {
		scratchBase = filepath.Join(hubRoot, "tmp")
	}

	remoteStore := cfg.RemoteStore
	if remoteStore == nil {
		if p := strings.TrimSpace(cfg.RemoteStatePath); p != "" {
			remoteStore = NewFileRemoteStore(p)
		} else if hubRoot != "" {
			remoteStore = NewFileRemoteStore(filepath.Join(hubRoot, "config", "devinfo-remote.json"))
		} else {
			remoteStore = &MemoryRemoteStore{}
		}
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
	confirmWin := cfg.ConfirmWindow
	if confirmWin <= 0 {
		confirmWin = DefaultConfirmWindow
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &Service{
		store:           cfg.Store,
		settings:        cfg.Settings,
		secrets:         cfg.Secrets,
		policy:          cfg.Policy,
		verifier:        cfg.Verifier,
		audit:           cfg.Audit,
		alerts:          cfg.Alerts,
		deleter:         cfg.Deleter,
		remoteStore:     remoteStore,
		ascChecker:      cfg.ASCChecker,
		playChecker:     cfg.PlayChecker,
		windowsProvider: cfg.WindowsProvider,
		ghTeams:         cfg.GitHubTeams,
		releaseManagers: cfg.ReleaseManagers,
		hubRoot:         hubRoot,
		scratchBaseDir:  scratchBase,
		gitBin:          gitBin,
		httpClient:      httpClient,
		gitCAFile:       strings.TrimSpace(cfg.GitCAFile),
		lookupHost:      lookup,
		dial:            dial,
		confirmWindow:   confirmWin,
		now:             nowFn,
		logger:          logger,
		activeChecks:    make(map[string]bool),
	}, nil
}

// ---------- RBAC enforcement (strictly via *policy.Engine, never reading role_grant directly) ----------

func (s *Service) authorizeView(ctx context.Context, actorID string) error {
	return s.authorizePolicy(ctx, actorID, "devinfo.screen")
}

func (s *Service) authorizeEditAccounts(ctx context.Context, actorID string) error {
	return s.authorizePolicy(ctx, actorID, "devinfo.accounts")
}

func (s *Service) authorizeSuperAdmin(ctx context.Context, actorID string) error {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		if s.policy == nil {
			return nil
		}
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.policy == nil {
		return nil
	}
	dec := s.policy.Evaluate(ctx, policy.Request{
		ActorIDs: []string{actorID},
		Action:   "devinfo.recipients",
		Target:   policy.Target{Kind: "devinfo", Scope: "all"},
	})
	if dec.Effect != policy.EffectAllow {
		reason := defaultReason(dec.Reason, ReasonSuperAdminOnly)
		sentinel := ErrPermissionDenied
		if reason == ReasonSuperAdminOnly {
			sentinel = ErrSuperAdminOnly
		}
		return &Error{
			Sentinel: sentinel,
			Code:     connect.CodePermissionDenied,
			Reason:   reason,
			Message:  dec.Message,
		}
	}
	return nil
}

func (s *Service) authorizePolicy(ctx context.Context, actorID, action string) error {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		if s.policy == nil {
			return nil
		}
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.policy == nil {
		return nil
	}
	dec := s.policy.Evaluate(ctx, policy.Request{
		ActorIDs: []string{actorID},
		Action:   action,
		Target:   policy.Target{Kind: "devinfo", Scope: "all"},
	})
	if dec.Effect != policy.EffectAllow {
		return &Error{
			Sentinel: ErrPermissionDenied,
			Code:     connect.CodePermissionDenied,
			Reason:   defaultReason(dec.Reason, ReasonRole),
			Message:  dec.Message,
		}
	}
	return nil
}

func defaultReason(r, fallback string) string {
	if strings.TrimSpace(r) != "" {
		return r
	}
	return fallback
}

// ---------- Developer Accounts CRUD, Check, Confirm, Play Internal Toggle, Windows Summary ----------

// ListAccounts returns all stored Apple and Google Play developer accounts with live
// `distribution.android.play_internal` reflected on Google Play rows (WP-192).
func (s *Service) ListAccounts(ctx context.Context, actorID string) ([]Account, error) {
	if err := s.authorizeView(ctx, actorID); err != nil {
		return nil, err
	}
	return s.listAccountsRaw(ctx)
}

func (s *Service) listAccountsRaw(ctx context.Context) ([]Account, error) {
	playInternal := s.readPlayInternalSetting(ctx)

	var accounts []Account
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT da.id, da.platform, da.account_key, da.fields_json, da.status,
			       da.last_check_at, da.last_check_result,
			       da.confirmed_by, COALESCE(m.name, ''), da.confirmed_at,
			       da.version, da.updated_by, da.updated_at
			  FROM developer_account da
			  LEFT JOIN member m ON m.id = da.confirmed_by
			 ORDER BY da.platform ASC, da.account_key ASC, da.id ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			acct, serr := scanAccountRow(rows, playInternal)
			if serr != nil {
				return serr
			}
			accounts = append(accounts, acct)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("devaccounts: list accounts: %w", err)
	}
	return accounts, nil
}

// GetAccount loads one developer account by ID.
func (s *Service) GetAccount(ctx context.Context, actorID, id string) (*Account, error) {
	if err := s.authorizeView(ctx, actorID); err != nil {
		return nil, err
	}
	return s.getAccountByID(ctx, id)
}

func (s *Service) getAccountByID(ctx context.Context, id string) (*Account, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, newError(ErrInvalidArgument, "developer account id is required", nil)
	}
	playInternal := s.readPlayInternalSetting(ctx)

	var out *Account
	err := s.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx, `
			SELECT da.id, da.platform, da.account_key, da.fields_json, da.status,
			       da.last_check_at, da.last_check_result,
			       da.confirmed_by, COALESCE(m.name, ''), da.confirmed_at,
			       da.version, da.updated_by, da.updated_at
			  FROM developer_account da
			  LEFT JOIN member m ON m.id = da.confirmed_by
			 WHERE da.id = ?`, id)
		acct, serr := scanAccountRow(row, playInternal)
		if errors.Is(serr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("developer account %q not found", id), serr)
		}
		if serr != nil {
			return serr
		}
		out = &acct
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SaveAccount creates or updates an Apple or Google Play developer account (WP-192).
// Saving changed fields on a `confirmed` account resets status back to `configured` and clears
// confirmation metadata. Enabling `play_internal_enabled` while Google Play is not `confirmed`
// is refused with a field error. Every save writes a hash-chained `developer_account.saved` audit row.
func (s *Service) SaveAccount(ctx context.Context, in SaveAccountInput) (*Account, error) {
	if isMobileOrH5Client(in.ClientKind) {
		return nil, newError(ErrDesktopRequired, "editing developer accounts requires a desktop client", nil)
	}
	if err := s.authorizeEditAccounts(ctx, in.ActorID); err != nil {
		return nil, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	var (
		accountKey       string
		fieldsJSON       string
		appleNorm        *AppleFields
		playNorm         *GooglePlayFields
		wantPlayInternal *bool
	)

	switch in.Platform {
	case PlatformApple:
		norm, ferrs := validateAppleFields(in.Apple)
		if len(ferrs) > 0 {
			return nil, newFieldError(ErrInvalidArgument, "invalid Apple developer account fields", ferrs...)
		}
		accountKey = norm.TeamID
		appleNorm = &norm
		b, err := json.Marshal(norm)
		if err != nil {
			return nil, fmt.Errorf("devaccounts: marshal apple fields: %w", err)
		}
		fieldsJSON = string(b)

	case PlatformGooglePlay:
		norm, ferrs := validateGooglePlayFields(in.GooglePlay)
		if len(ferrs) > 0 {
			return nil, newFieldError(ErrInvalidArgument, "invalid Google Play developer account fields", ferrs...)
		}
		accountKey = norm.DeveloperAccountID
		v := norm.PlayInternalEnabled
		wantPlayInternal = &v
		// Never store play_internal_enabled as source of truth in fields_json; live setting owns it.
		storedNorm := norm
		storedNorm.PlayInternalEnabled = false
		playNorm = &norm
		b, err := json.Marshal(storedNorm)
		if err != nil {
			return nil, fmt.Errorf("devaccounts: marshal google_play fields: %w", err)
		}
		fieldsJSON = string(b)

	default:
		return nil, newFieldError(ErrInvalidArgument, fmt.Sprintf("unsupported platform %q", in.Platform), FieldError{
			Field:   "platform",
			Reason:  "invalid_enum",
			Message: "platform must be apple or google_play",
		})
	}

	curPlayInternal := s.readPlayInternalSetting(ctx)
	nowMs := s.now().UTC().UnixMilli()

	var (
		existing *Account
		err      error
	)
	if id := strings.TrimSpace(in.ID); id != "" {
		existing, err = s.getAccountByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if existing.Platform != in.Platform {
			return nil, newFieldError(ErrInvalidArgument, "cannot change platform of an existing developer account", FieldError{
				Field:   "platform",
				Reason:  "immutable",
				Message: "platform cannot be changed after creation",
			})
		}
	} else {
		// Look up by unique (platform, account_key) when ID is omitted so saving the same key is idempotent-update.
		existing, err = s.findAccountByKey(ctx, in.Platform, accountKey)
		if err != nil {
			return nil, err
		}
	}

	if existing != nil && in.ExpectedVersion > 0 && in.ExpectedVersion != existing.Version {
		return nil, &Error{
			Sentinel:      ErrVersionConflict,
			Code:          connect.CodeAborted,
			Reason:        ReasonVersionConflict,
			Message:       fmt.Sprintf("developer account version conflict: expected %d, current %d", in.ExpectedVersion, existing.Version),
			CurrentEntity: AccountToProto(existing),
		}
	}

	// Determine changed non-toggle fields and resulting status.
	var (
		changedFields []string
		oldStatus     AccountStatus
		newStatus     AccountStatus
		keepConfirmed bool
	)
	if existing == nil {
		oldStatus = StatusUnconfigured
		newStatus = StatusConfigured
		changedFields = allFieldNamesForPlatform(in.Platform)
	} else {
		oldStatus = existing.Status
		changedFields = diffAccountFields(existing, appleNorm, playNorm)
		if existing.Status == StatusConfirmed {
			if len(changedFields) > 0 {
				// WP-192: Saving changed fields on a confirmed account resets status back to configured!
				newStatus = StatusConfigured
				keepConfirmed = false
			} else {
				newStatus = StatusConfirmed
				keepConfirmed = true
			}
		} else {
			newStatus = StatusConfigured
			if existing.Status == StatusFailed && len(changedFields) == 0 {
				newStatus = StatusFailed
			}
		}
	}

	// Enforce Play internal testing gate BEFORE persisting if the caller attempts to enable it!
	if in.Platform == PlatformGooglePlay && wantPlayInternal != nil && *wantPlayInternal && !curPlayInternal {
		if newStatus != StatusConfirmed {
			return nil, &Error{
				Sentinel: ErrDeveloperAccountUnconfirmed,
				Code:     connect.CodeFailedPrecondition,
				Reason:   ReasonDeveloperAccountUnconfirmed,
				Message:  "Google Play developer account must be confirmed before enabling Play internal testing",
				FieldErrors: []FieldError{{
					Field:   "play_internal_enabled",
					Reason:  ReasonDeveloperAccountUnconfirmed,
					Message: "confirm the Google Play developer account first",
				}},
				Params: map[string]string{"platform": string(PlatformGooglePlay)},
				Link:   LinkP19Signing,
			}
		}
	}

	var savedID string
	var newVersion int64
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if existing == nil {
			savedID = "dva_" + ulid.Make().String()
			newVersion = 1
			_, execErr := w.ExecContext(ctx, `
				INSERT INTO developer_account (
					id, platform, account_key, fields_json, status, version, updated_by, updated_at
				) VALUES (?, ?, ?, ?, ?, 1, ?, ?)`,
				savedID, string(in.Platform), accountKey, fieldsJSON, string(newStatus), actor, nowMs,
			)
			if execErr != nil {
				if strings.Contains(strings.ToLower(execErr.Error()), "unique") {
					return newError(ErrAlreadyExists, fmt.Sprintf("developer account (%s, %s) already exists", in.Platform, accountKey), execErr)
				}
				return fmt.Errorf("devaccounts: insert developer_account: %w", execErr)
			}
		} else {
			savedID = existing.ID
			newVersion = existing.Version + 1
			if keepConfirmed {
				_, execErr := w.ExecContext(ctx, `
					UPDATE developer_account
					   SET account_key = ?, fields_json = ?, status = ?, version = ?, updated_by = ?, updated_at = ?
					 WHERE id = ?`,
					accountKey, fieldsJSON, string(newStatus), newVersion, actor, nowMs, savedID,
				)
				if execErr != nil {
					return fmt.Errorf("devaccounts: update developer_account: %w", execErr)
				}
			} else {
				_, execErr := w.ExecContext(ctx, `
					UPDATE developer_account
					   SET account_key = ?, fields_json = ?, status = ?,
					       confirmed_by = NULL, confirmed_at = NULL,
					       version = ?, updated_by = ?, updated_at = ?
					 WHERE id = ?`,
					accountKey, fieldsJSON, string(newStatus), newVersion, actor, nowMs, savedID,
				)
				if execErr != nil {
					return fmt.Errorf("devaccounts: update developer_account (reset confirm): %w", execErr)
				}
			}
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor,
			Action: AuditDeveloperAccountSaved,
			Target: savedID,
			Details: map[string]any{
				"account_id":     savedID,
				"platform":       string(in.Platform),
				"account_key":    accountKey,
				"old_status":     string(oldStatus),
				"new_status":     string(newStatus),
				"changed_fields": changedFields,
				"version":        newVersion,
			},
		}); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordNonTxAuditFallback(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditDeveloperAccountSaved,
		Target: savedID,
		Details: map[string]any{
			"account_id":     savedID,
			"platform":       string(in.Platform),
			"account_key":    accountKey,
			"old_status":     string(oldStatus),
			"new_status":     string(newStatus),
			"changed_fields": changedFields,
			"version":        newVersion,
		},
	})

	// If caller toggled play_internal_enabled via SaveDeveloperAccount, update the hub setting via internal/settings!
	if in.Platform == PlatformGooglePlay && wantPlayInternal != nil && *wantPlayInternal != curPlayInternal && s.settings != nil {
		if err := s.applyPlayInternalSetting(ctx, actor, *wantPlayInternal); err != nil {
			return nil, err
		}
	}

	saved, err := s.getAccountByID(ctx, savedID)
	if err != nil {
		return nil, err
	}
	s.appendHubAccountEventBestEffort(ctx, EventDeveloperAccountSaved, saved)
	return saved, nil
}

// CheckAccount executes read-only vendor API checks (ASC certificates + bundle IDs for Apple;
// Android Publisher applications / package for Google Play), stores the result, updates status
// (`failed` on failure, `configured` on pass unless already `confirmed`), audits
// `developer_account.checked`, and emits `developer_account.checked` on topic `hub` (WP-192).
func (s *Service) CheckAccount(ctx context.Context, in CheckAccountInput) (CheckAccountResult, error) {
	if isMobileOrH5Client(in.ClientKind) {
		return CheckAccountResult{}, newError(ErrDesktopRequired, "checking developer account access requires a desktop client", nil)
	}
	if err := s.authorizeEditAccounts(ctx, in.ActorID); err != nil {
		return CheckAccountResult{}, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	acct, err := s.getAccountByID(ctx, in.ID)
	if err != nil {
		return CheckAccountResult{}, err
	}

	if !s.acquireCheckSlot(acct.ID) {
		return CheckAccountResult{}, newError(ErrTestRunning, fmt.Sprintf("access check for %s is already running", acct.ID), nil)
	}
	defer s.releaseCheckSlot(acct.ID)

	startedAt := s.now().UTC().UnixMilli()
	testID := "chk_" + ulid.Make().String()

	var (
		checks  []TestCheck
		passed  bool
		summary string
	)

	switch acct.Platform {
	case PlatformApple:
		if s.ascChecker == nil {
			return CheckAccountResult{}, newError(ErrInvalidArgument, "App Store Connect checker is not configured", nil)
		}
		if acct.Apple == nil {
			return CheckAccountResult{}, newError(ErrInvalidArgument, "Apple account fields are missing", nil)
		}
		out, cerr := s.ascChecker.CheckApple(ctx, AppleCheckInput{
			AccountID:     acct.ID,
			TeamID:        acct.Apple.TeamID,
			ASCAPIKeyPath: acct.Apple.ASCAPIKeyPath,
		})
		if cerr != nil {
			passed = false
			summary = cerr.Error()
			checks = []TestCheck{{
				Key:       "certificates",
				State:     CheckFail,
				ErrorText: cerr.Error(),
			}}
		} else {
			checks = out.Checks
			passed = out.Passed
			summary = out.Summary
		}

	case PlatformGooglePlay:
		if s.playChecker == nil {
			return CheckAccountResult{}, newError(ErrInvalidArgument, "Google Play checker is not configured", nil)
		}
		if acct.GooglePlay == nil {
			return CheckAccountResult{}, newError(ErrInvalidArgument, "Google Play account fields are missing", nil)
		}
		out, cerr := s.playChecker.CheckGooglePlay(ctx, PlayCheckInput{
			AccountID:          acct.ID,
			DeveloperAccountID: acct.GooglePlay.DeveloperAccountID,
			ServiceAccountPath: acct.GooglePlay.ServiceAccountPath,
			CheckPackage:       acct.GooglePlay.CheckPackage,
		})
		if cerr != nil {
			passed = false
			summary = cerr.Error()
			checks = []TestCheck{{
				Key:       "apps",
				State:     CheckFail,
				ErrorText: cerr.Error(),
			}}
		} else {
			checks = out.Checks
			passed = out.Passed
			summary = out.Summary
		}

	default:
		return CheckAccountResult{}, newError(ErrInvalidArgument, fmt.Sprintf("cannot check platform %q", acct.Platform), nil)
	}

	endedAt := s.now().UTC().UnixMilli()
	state := TestFailed
	if passed {
		state = TestPassed
	}
	res := TestResult{
		TestID:    testID,
		State:     state,
		Checks:    checks,
		StartedAt: startedAt,
		EndedAt:   &endedAt,
		Summary:   summary,
	}

	resJSON, err := json.Marshal(res)
	if err != nil {
		return CheckAccountResult{}, fmt.Errorf("devaccounts: marshal check result: %w", err)
	}

	wasConfirmed := acct.Status == StatusConfirmed
	newStatus := acct.Status
	clearConfirm := false
	if passed {
		if acct.Status == StatusFailed || acct.Status == StatusUnconfigured {
			newStatus = StatusConfigured
		}
	} else {
		newStatus = StatusFailed
		if wasConfirmed {
			clearConfirm = true
		}
	}

	failedKeys := make([]string, 0)
	for _, c := range res.Checks {
		if c.State == CheckFail {
			failedKeys = append(failedKeys, c.Key)
		}
	}

	auditDetails := map[string]any{
		"account_id":  acct.ID,
		"platform":    string(acct.Platform),
		"account_key": acct.AccountKey,
		"test_id":     res.TestID,
		"ok":          passed,
		"failed_keys": failedKeys,
		"old_status":  string(acct.Status),
		"new_status":  string(newStatus),
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if clearConfirm {
			_, uerr := w.ExecContext(ctx, `
				UPDATE developer_account
				   SET status = ?, last_check_at = ?, last_check_result = ?,
				       confirmed_by = NULL, confirmed_at = NULL,
				       updated_by = ?, updated_at = ?
				 WHERE id = ?`,
				string(newStatus), endedAt, string(resJSON), actor, endedAt, acct.ID,
			)
			if uerr != nil {
				return fmt.Errorf("devaccounts: persist failed check: %w", uerr)
			}
		} else {
			_, uerr := w.ExecContext(ctx, `
				UPDATE developer_account
				   SET status = ?, last_check_at = ?, last_check_result = ?,
				       updated_by = ?, updated_at = ?
				 WHERE id = ?`,
				string(newStatus), endedAt, string(resJSON), actor, endedAt, acct.ID,
			)
			if uerr != nil {
				return fmt.Errorf("devaccounts: persist check result: %w", uerr)
			}
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actor,
			Action:  AuditDeveloperAccountChecked,
			Target:  acct.ID,
			Details: auditDetails,
		})
	})
	if err != nil {
		return CheckAccountResult{}, err
	}
	s.recordNonTxAuditFallback(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditDeveloperAccountChecked,
		Target:  acct.ID,
		Details: auditDetails,
	})

	// Per Dev Plan §21.18: if a previously confirmed account fails a re-check, raise a warning alert.
	if !passed && wasConfirmed && s.alerts != nil {
		_ = s.alerts.Raise(ctx, Alert{
			Kind:       AlertKindDevinfoVerifyFailed,
			Severity:   "warning",
			Source:     "devaccounts",
			SubjectRef: acct.ID,
			DedupeKey:  "devacct_check_failed:" + acct.ID,
			Detail: map[string]any{
				"account_id":  acct.ID,
				"platform":    string(acct.Platform),
				"account_key": acct.AccountKey,
				"summary":     res.Summary,
			},
		})
	} else if passed && s.alerts != nil {
		_ = s.alerts.Clear(ctx, "devacct_check_failed:"+acct.ID)
	}

	updated, err := s.getAccountByID(ctx, acct.ID)
	if err != nil {
		return CheckAccountResult{}, err
	}
	s.appendHubAccountEventBestEffort(ctx, EventDeveloperAccountChecked, updated)
	return CheckAccountResult{
		Result:  res,
		Account: *updated,
	}, nil
}

// ConfirmAccount marks a developer account `confirmed` only if its latest check passed within
// ConfirmWindow (default 24 h), records `confirmed_by` and `confirmed_at`, writes a hash-chained
// `developer_account.confirmed` audit row, and emits `developer_account.confirmed` on topic `hub` (WP-192).
func (s *Service) ConfirmAccount(ctx context.Context, in ConfirmAccountInput) (*Account, error) {
	if isMobileOrH5Client(in.ClientKind) {
		return nil, newError(ErrDesktopRequired, "confirming a developer account requires a desktop client", nil)
	}
	if err := s.authorizeEditAccounts(ctx, in.ActorID); err != nil {
		return nil, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	acct, err := s.getAccountByID(ctx, in.ID)
	if err != nil {
		return nil, err
	}

	if acct.LastCheck == nil || !acct.LastCheck.Passed() || acct.LastCheckAt == nil {
		return nil, newError(ErrCheckRequired, "run Check access and pass before confirming this developer account", nil)
	}

	nowMs := s.now().UTC().UnixMilli()
	age := time.Duration(nowMs-*acct.LastCheckAt) * time.Millisecond
	if age > s.confirmWindow {
		return nil, newError(ErrCheckStale, "last passed Check access is older than 24 hours; run Check access again first", nil)
	}

	newVersion := acct.Version + 1
	auditDetails := map[string]any{
		"account_id":  acct.ID,
		"platform":    string(acct.Platform),
		"account_key": acct.AccountKey,
		"old_status":  string(acct.Status),
		"new_status":  string(StatusConfirmed),
		"version":     newVersion,
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		_, uerr := w.ExecContext(ctx, `
			UPDATE developer_account
			   SET status = 'confirmed', confirmed_by = ?, confirmed_at = ?,
			       version = ?, updated_by = ?, updated_at = ?
			 WHERE id = ?`,
			actor, nowMs, newVersion, actor, nowMs, acct.ID,
		)
		if uerr != nil {
			return fmt.Errorf("devaccounts: confirm developer_account: %w", uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actor,
			Action:  AuditDeveloperAccountConfirmed,
			Target:  acct.ID,
			Details: auditDetails,
		})
	})
	if err != nil {
		return nil, err
	}
	s.recordNonTxAuditFallback(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditDeveloperAccountConfirmed,
		Target:  acct.ID,
		Details: auditDetails,
	})

	updated, err := s.getAccountByID(ctx, acct.ID)
	if err != nil {
		return nil, err
	}
	s.appendHubAccountEventBestEffort(ctx, EventDeveloperAccountConfirmed, updated)
	return updated, nil
}

// SetPlayInternalEnabled toggles `distribution.android.play_internal` via internal/settings.
// Enabling is refused with a field error unless a Google Play developer_account is `confirmed` (WP-192).
func (s *Service) SetPlayInternalEnabled(ctx context.Context, in SetPlayInternalInput) (bool, error) {
	if isMobileOrH5Client(in.ClientKind) {
		return false, newError(ErrDesktopRequired, "changing Play internal testing requires a desktop client", nil)
	}
	if err := s.authorizeEditAccounts(ctx, in.ActorID); err != nil {
		return false, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	if in.Enabled {
		st, err := s.CheckDeveloperAccount(ctx, string(PlatformGooglePlay), "")
		if err != nil {
			return false, err
		}
		if !st.IsConfirmed() {
			return false, &Error{
				Sentinel: ErrDeveloperAccountUnconfirmed,
				Code:     connect.CodeFailedPrecondition,
				Reason:   ReasonDeveloperAccountUnconfirmed,
				Message:  "Google Play developer account must be confirmed before enabling Play internal testing",
				FieldErrors: []FieldError{{
					Field:   "play_internal_enabled",
					Reason:  ReasonDeveloperAccountUnconfirmed,
					Message: "confirm the Google Play developer account first",
				}},
				Params: map[string]string{"platform": string(PlatformGooglePlay)},
				Link:   LinkP19Signing,
			}
		}
	}

	if s.settings == nil {
		return false, newError(ErrInvalidArgument, "settings registry is not configured", nil)
	}
	if err := s.applyPlayInternalSetting(ctx, actor, in.Enabled); err != nil {
		return false, err
	}
	return in.Enabled, nil
}

func (s *Service) applyPlayInternalSetting(ctx context.Context, actorID string, enabled bool) error {
	entry, err := s.settings.GetEntry(ctx, settings.KeyAndroidPlayInternal)
	if err != nil {
		return fmt.Errorf("devaccounts: read %s: %w", settings.KeyAndroidPlayInternal, err)
	}
	valJSON := "false"
	if enabled {
		valJSON = "true"
	}
	roles := s.resolveSettingsRoles(ctx, actorID)
	_, err = s.settings.Set(ctx, settings.SetInput{
		Key:             settings.KeyAndroidPlayInternal,
		ValueJSON:       valJSON,
		ExpectedVersion: entry.Version,
		ActorID:         actorID,
		Roles:           roles,
		Confirm:         true,
	})
	if err != nil {
		var se *settings.Error
		if errors.As(err, &se) {
			if se.Reason == settings.ReasonDeveloperAccountUnconfirmed {
				return &Error{
					Sentinel: ErrDeveloperAccountUnconfirmed,
					Code:     connect.CodeFailedPrecondition,
					Reason:   ReasonDeveloperAccountUnconfirmed,
					Message:  se.Message,
					FieldErrors: []FieldError{{
						Field:   "play_internal_enabled",
						Reason:  ReasonDeveloperAccountUnconfirmed,
						Message: "confirm the Google Play developer account first",
					}},
					Params: map[string]string{"platform": string(PlatformGooglePlay)},
					Link:   LinkP19Signing,
					Cause:  err,
				}
			}
			return newError(ErrInvalidArgument, se.Message, err)
		}
		return err
	}
	return nil
}

func (s *Service) resolveSettingsRoles(ctx context.Context, actorID string) []identity.Role {
	if s.policy == nil {
		return []identity.Role{identity.RoleReleaseManager}
	}
	actor, err := s.policy.LoadActor(ctx, actorID)
	if err != nil {
		return nil
	}
	roles := make([]identity.Role, 0, len(actor.Roles))
	for _, g := range actor.Roles {
		if g.Scope == "" || g.Scope == identity.ScopeAll {
			roles = append(roles, identity.Role(g.Role))
		}
	}
	return roles
}

// GetWindowsSummary returns the live Windows signing provider status from signer.WindowsSigningService
// or internal/settings (`signing.windows.provider`, default `none` = "Unsigned") (WP-192 step 4).
func (s *Service) GetWindowsSummary(ctx context.Context, actorID string) (WindowsSummary, error) {
	if err := s.authorizeView(ctx, actorID); err != nil {
		return WindowsSummary{}, err
	}
	if s.windowsProvider != nil {
		return s.windowsProvider.GetWindowsSummary(ctx)
	}
	prov := settings.WindowsProviderNone
	if s.settings != nil {
		if v, err := settings.Get[string](ctx, s.settings, settings.KeyWindowsSigningProvider); err == nil && strings.TrimSpace(v) != "" {
			prov = strings.TrimSpace(v)
		}
	}
	return WindowsSummary{
		Provider:      prov,
		LabelKey:      windowsLabelKey(prov),
		Informational: prov == settings.WindowsProviderNone || prov == settings.WindowsProviderSelfSignedTest,
		Status:        StatusConfirmed,
	}, nil
}

// ---------- WP-120 / WP-112 Signing Gate (buildrun.DeveloperAccountChecker & buildq.DeveloperAccountChecker) ----------

// CheckDeveloperAccount implements buildrun.DeveloperAccountChecker so WP-120's early
// `developer_account_unconfirmed` gate reads live confirmed status from SQLite `developer_account`.
func (s *Service) CheckDeveloperAccount(ctx context.Context, platform, accountKey string) (buildrun.DeveloperAccountStatus, error) {
	plat := normalizeGatePlatform(platform)
	if plat == "" || plat == string(PlatformWindows) {
		return buildrun.DeveloperAccountStatus{
			Platform: plat,
			Status:   string(StatusConfirmed),
		}, nil
	}
	key := strings.TrimSpace(accountKey)
	out := buildrun.DeveloperAccountStatus{
		Platform:   plat,
		AccountKey: key,
		Status:     string(StatusUnconfigured),
	}
	err := s.store.Read(ctx, func(r *store.Reader) error {
		if key != "" {
			var status string
			qerr := r.QueryRowContext(ctx,
				`SELECT status FROM developer_account WHERE platform = ? AND account_key = ?`,
				plat, key,
			).Scan(&status)
			if qerr == nil {
				out.Status = status
				return nil
			}
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			return qerr
		}

		row := r.QueryRowContext(ctx, `
			SELECT account_key, status FROM developer_account
			 WHERE platform = ?
			 ORDER BY CASE status WHEN 'confirmed' THEN 0 WHEN 'configured' THEN 1 WHEN 'failed' THEN 2 ELSE 3 END,
			          COALESCE(updated_at, 0) DESC, id ASC
			 LIMIT 1`, plat)
		var ak, st string
		qerr := row.Scan(&ak, &st)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		out.AccountKey = ak
		out.Status = st
		return nil
	})
	if err != nil {
		return buildrun.DeveloperAccountStatus{}, fmt.Errorf("devaccounts: check signing gate (%s): %w", plat, err)
	}
	return out, nil
}

// IsAccountConfirmed implements buildq.DeveloperAccountChecker directly.
func (s *Service) IsAccountConfirmed(ctx context.Context, platform, _ string) (bool, error) {
	st, err := s.CheckDeveloperAccount(ctx, platform, "")
	if err != nil {
		return false, err
	}
	return st.IsConfirmed(), nil
}

// ---------- Cross-package read helpers for WP-194 Checklist Detectors ----------

// ListCheckedBundleIDs returns sorted Apple bundle IDs observed by the most recent passed Apple
// CheckDeveloperAccount result (filtered by teamID when non-empty).
func (s *Service) ListCheckedBundleIDs(ctx context.Context, teamID string) ([]string, error) {
	accounts, err := s.listAccountsRaw(ctx)
	if err != nil {
		return nil, err
	}
	teamID = strings.ToUpper(strings.TrimSpace(teamID))
	seen := make(map[string]bool)
	var out []string
	for _, a := range accounts {
		if a.Platform != PlatformApple || a.LastCheck == nil || !a.LastCheck.Passed() {
			continue
		}
		if teamID != "" && !strings.EqualFold(a.AccountKey, teamID) {
			continue
		}
		for _, c := range a.LastCheck.Checks {
			if c.Key != "bundle_ids" || c.State != CheckPass {
				continue
			}
			if csv := strings.TrimSpace(c.Facts["bundle_ids"]); csv != "" {
				for _, bid := range strings.Split(csv, ",") {
					b := strings.TrimSpace(bid)
					if b != "" && !seen[b] {
						seen[b] = true
						out = append(out, b)
					}
				}
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// ListCheckedPlayPackages returns sorted Android package names observed by the most recent passed
// Google Play CheckDeveloperAccount result.
func (s *Service) ListCheckedPlayPackages(ctx context.Context) ([]string, error) {
	accounts, err := s.listAccountsRaw(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out []string
	for _, a := range accounts {
		if a.Platform != PlatformGooglePlay || a.LastCheck == nil || !a.LastCheck.Passed() {
			continue
		}
		for _, c := range a.LastCheck.Checks {
			if c.Key != "apps" || c.State != CheckPass {
				continue
			}
			if csv := strings.TrimSpace(c.Facts["packages"]); csv != "" {
				for _, p := range strings.Split(csv, ",") {
					pkg := strings.TrimSpace(p)
					if pkg != "" && !seen[pkg] {
						seen[pkg] = true
						out = append(out, pkg)
					}
				}
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// IsAccountHolderOrOwner reports whether memberID/name/email is currently recorded as Apple Account
// Holder or Google Play account owner on any developer_account row (WP-194 remove_release_manager).
func (s *Service) IsAccountHolderOrOwner(ctx context.Context, memberID, name, email string) (bool, []string, error) {
	accounts, err := s.listAccountsRaw(ctx)
	if err != nil {
		return false, nil, err
	}
	memberID = strings.TrimSpace(memberID)
	name = strings.TrimSpace(name)
	email = strings.TrimSpace(email)

	var matched []string
	for _, a := range accounts {
		if a.Apple != nil {
			if (memberID != "" && (a.Apple.AccountHolderMember == memberID || a.Apple.AccountHolderMember == "member:"+memberID)) ||
				(name != "" && strings.EqualFold(a.Apple.AccountHolderName, name)) ||
				(email != "" && strings.EqualFold(a.Apple.AccountHolderAppleID, email)) {
				matched = append(matched, fmt.Sprintf("apple:%s", a.AccountKey))
			}
		}
		if a.GooglePlay != nil {
			if (name != "" && strings.EqualFold(a.GooglePlay.AccountOwner, name)) ||
				(email != "" && (strings.EqualFold(a.GooglePlay.AccountOwner, email) || strings.EqualFold(a.GooglePlay.AccountOwnerEmail, email))) ||
				(memberID != "" && strings.EqualFold(a.GooglePlay.AccountOwner, memberID)) {
				matched = append(matched, fmt.Sprintf("google_play:%s", a.AccountKey))
			}
		}
	}
	return len(matched) > 0, matched, nil
}

// ---------- Internal helpers ----------

func (s *Service) readPlayInternalSetting(ctx context.Context) bool {
	if s.settings == nil {
		return false
	}
	v, err := settings.Get[bool](ctx, s.settings, settings.KeyAndroidPlayInternal)
	if err != nil {
		return false
	}
	return v
}

func (s *Service) findAccountByKey(ctx context.Context, platform Platform, accountKey string) (*Account, error) {
	playInternal := s.readPlayInternalSetting(ctx)
	var out *Account
	err := s.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx, `
			SELECT da.id, da.platform, da.account_key, da.fields_json, da.status,
			       da.last_check_at, da.last_check_result,
			       da.confirmed_by, COALESCE(m.name, ''), da.confirmed_at,
			       da.version, da.updated_by, da.updated_at
			  FROM developer_account da
			  LEFT JOIN member m ON m.id = da.confirmed_by
			 WHERE da.platform = ? AND da.account_key = ?`, string(platform), accountKey)
		acct, serr := scanAccountRow(row, playInternal)
		if errors.Is(serr, sql.ErrNoRows) {
			return nil
		}
		if serr != nil {
			return serr
		}
		out = &acct
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAccountRow(sc rowScanner, playInternal bool) (Account, error) {
	var (
		acct            Account
		platformStr     string
		fieldsJSON      string
		statusStr       string
		lastCheckAt     sql.NullInt64
		lastCheckResult sql.NullString
		confirmedBy     sql.NullString
		confirmedByName string
		confirmedAt     sql.NullInt64
		updatedBy       sql.NullString
		updatedAt       sql.NullInt64
	)
	if err := sc.Scan(
		&acct.ID, &platformStr, &acct.AccountKey, &fieldsJSON, &statusStr,
		&lastCheckAt, &lastCheckResult,
		&confirmedBy, &confirmedByName, &confirmedAt,
		&acct.Version, &updatedBy, &updatedAt,
	); err != nil {
		return Account{}, err
	}
	acct.Platform = Platform(platformStr)
	acct.Status = AccountStatus(statusStr)
	if lastCheckAt.Valid {
		v := lastCheckAt.Int64
		acct.LastCheckAt = &v
	}
	if lastCheckResult.Valid && strings.TrimSpace(lastCheckResult.String) != "" {
		var tr TestResult
		if err := json.Unmarshal([]byte(lastCheckResult.String), &tr); err == nil {
			acct.LastCheck = &tr
		}
	}
	if confirmedBy.Valid {
		acct.ConfirmedBy = confirmedBy.String
		acct.ConfirmedByName = confirmedByName
	}
	if confirmedAt.Valid {
		v := confirmedAt.Int64
		acct.ConfirmedAt = &v
	}
	if updatedBy.Valid {
		acct.UpdatedBy = updatedBy.String
	}
	if updatedAt.Valid {
		v := updatedAt.Int64
		acct.UpdatedAt = &v
	}

	switch acct.Platform {
	case PlatformApple:
		var af AppleFields
		if strings.TrimSpace(fieldsJSON) != "" {
			_ = json.Unmarshal([]byte(fieldsJSON), &af)
		}
		if af.TeamID == "" {
			af.TeamID = acct.AccountKey
		}
		acct.Apple = &af
	case PlatformGooglePlay:
		var gf GooglePlayFields
		if strings.TrimSpace(fieldsJSON) != "" {
			_ = json.Unmarshal([]byte(fieldsJSON), &gf)
		}
		if gf.DeveloperAccountID == "" {
			gf.DeveloperAccountID = acct.AccountKey
		}
		gf.PlayInternalEnabled = playInternal
		acct.GooglePlay = &gf
	}
	return acct, nil
}

func allFieldNamesForPlatform(p Platform) []string {
	switch p {
	case PlatformApple:
		return []string{"program_type", "team_id", "account_holder_name", "account_holder_apple_id", "asc_api_key_path"}
	case PlatformGooglePlay:
		return []string{"developer_account_id", "account_owner", "service_account_path"}
	default:
		return nil
	}
}

func diffAccountFields(existing *Account, apple *AppleFields, play *GooglePlayFields) []string {
	var changed []string
	if existing.Platform == PlatformApple && apple != nil {
		cur := AppleFields{}
		if existing.Apple != nil {
			cur = *existing.Apple
		}
		if cur.ProgramType != apple.ProgramType {
			changed = append(changed, "program_type")
		}
		if cur.TeamID != apple.TeamID {
			changed = append(changed, "team_id")
		}
		if cur.TeamName != apple.TeamName {
			changed = append(changed, "team_name")
		}
		if cur.AccountHolderName != apple.AccountHolderName {
			changed = append(changed, "account_holder_name")
		}
		if cur.AccountHolderAppleID != apple.AccountHolderAppleID {
			changed = append(changed, "account_holder_apple_id")
		}
		if cur.AccountHolderMember != apple.AccountHolderMember {
			changed = append(changed, "account_holder_member")
		}
		if cur.ASCAPIKeyPath != apple.ASCAPIKeyPath {
			changed = append(changed, "asc_api_key_path")
		}
		if cur.MembershipExpires != apple.MembershipExpires {
			changed = append(changed, "membership_expires")
		}
	} else if existing.Platform == PlatformGooglePlay && play != nil {
		cur := GooglePlayFields{}
		if existing.GooglePlay != nil {
			cur = *existing.GooglePlay
		}
		if cur.DeveloperAccountID != play.DeveloperAccountID {
			changed = append(changed, "developer_account_id")
		}
		if cur.DeveloperName != play.DeveloperName {
			changed = append(changed, "developer_name")
		}
		if cur.AccountOwner != play.AccountOwner {
			changed = append(changed, "account_owner")
		}
		if cur.AccountOwnerEmail != play.AccountOwnerEmail {
			changed = append(changed, "account_owner_email")
		}
		if cur.ServiceAccountPath != play.ServiceAccountPath {
			changed = append(changed, "service_account_path")
		}
		if cur.ServiceAccountEmail != play.ServiceAccountEmail {
			changed = append(changed, "service_account_email")
		}
		if cur.RegistryAccount != play.RegistryAccount {
			changed = append(changed, "registry_account")
		}
		if cur.CheckPackage != play.CheckPackage {
			changed = append(changed, "check_package")
		}
	}
	return changed
}

func normalizeGatePlatform(platform string) string {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "apple", "ios", "macos", "ipados", "tvos":
		return string(PlatformApple)
	case "google_play", "android", "play":
		return string(PlatformGooglePlay)
	case "windows", "win", "msix":
		return string(PlatformWindows)
	default:
		return strings.ToLower(strings.TrimSpace(platform))
	}
}

func (s *Service) acquireCheckSlot(accountID string) bool {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	if s.activeChecks[accountID] {
		return false
	}
	s.activeChecks[accountID] = true
	return true
}

func (s *Service) releaseCheckSlot(accountID string) {
	s.checkMu.Lock()
	delete(s.activeChecks, accountID)
	s.checkMu.Unlock()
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

func (s *Service) recordNonTxAuditFallback(ctx context.Context, ev AuditEvent) {
	if s.audit == nil {
		return
	}
	if _, isTx := s.audit.(TxAuditSink); isTx {
		return
	}
	if err := s.audit.Record(ctx, ev); err != nil {
		s.logger.Warn("devaccounts: record audit failed", "action", ev.Action, "err", err)
	}
}

func (s *Service) recordAuditStandalone(ctx context.Context, ev AuditEvent) error {
	if s.audit == nil {
		return nil
	}
	return s.audit.Record(ctx, ev)
}

func (s *Service) appendHubAccountEventBestEffort(ctx context.Context, eventType string, acct *Account) {
	if s.store == nil || acct == nil {
		return
	}
	raw, err := protojson.Marshal(&v1.DeveloperAccountPayload{
		Account: AccountToProto(acct),
	})
	if err != nil {
		s.logger.Warn("devaccounts: marshal hub event failed", "event", eventType, "err", err)
		return
	}
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, aerr := w.AppendEvent(ctx, "hub", eventType, raw)
		return aerr
	}); err != nil {
		s.logger.Warn("devaccounts: append hub event failed", "event", eventType, "err", err)
	}
}
