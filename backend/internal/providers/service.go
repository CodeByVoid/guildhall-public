package providers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	defaultWindowDuration   = 15 * time.Minute
	defaultExpiryWarnBefore = 72 * time.Hour
	termsRecheckGrace       = 14 * 24 * time.Hour
	softAlertPercent        = 80
)

// Service owns organizations, provider accounts, model bindings, budgets, usage metering,
// per-org executor config directories, vendor subscription login streaming, and account tests (C8).
type Service struct {
	store            *store.Store
	secrets          *secrets.Store
	providersDir     string
	windowDefault    time.Duration
	expiryWarnBefore time.Duration
	deps             Deps
	logger           *slog.Logger
	now              func() time.Time

	mu              sync.RWMutex
	orgVersions     map[string]int64
	acctVersions    map[string]int64
	acctStatus      map[string]AccountStatus
	acctLastTest    map[string]*TestResult
	acctLoginBy     map[string]string
	testingAccounts map[string]bool

	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	wg              sync.WaitGroup
}

// New constructs a providers Service backed by st and encrypted secrets store sec.
func New(ctx context.Context, st *store.Store, sec *secrets.Store, cfg Config, deps Deps) (*Service, error) {
	if st == nil {
		return nil, newError(ErrInvalidArgument, "store is required", nil)
	}
	if sec == nil {
		return nil, newError(ErrInvalidArgument, "secrets store is required", nil)
	}
	dir := strings.TrimSpace(cfg.ProvidersDir)
	if dir == "" {
		return nil, newError(ErrInvalidArgument, "providers directory is required", nil)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("providers: abs dir: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("providers: mkdir %s: %w", absDir, err)
	}
	if err := os.Chmod(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("providers: chmod %s: %w", absDir, err)
	}

	if deps.Audit == nil {
		deps.Audit = nopAuditSink{}
	}
	if deps.Alerts == nil {
		deps.Alerts = nopAlertSink{}
	}
	if deps.Publisher == nil {
		deps.Publisher = nopPublisher{}
	}
	if deps.LoginRunner == nil {
		deps.LoginRunner = &ExecLoginRunner{Now: deps.Now}
	}
	if deps.AccountTester == nil {
		deps.AccountTester = &HTTPAccountTester{Now: deps.Now}
	}
	if deps.Metrics == nil {
		deps.Metrics = nopMetrics{}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	winDef := cfg.WindowDefault
	if winDef <= 0 {
		winDef = defaultWindowDuration
	}
	warnBefore := cfg.ExpiryWarnBefore
	if warnBefore <= 0 {
		warnBefore = defaultExpiryWarnBefore
	}

	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	svc := &Service{
		store:            st,
		secrets:          sec,
		providersDir:     absDir,
		windowDefault:    winDef,
		expiryWarnBefore: warnBefore,
		deps:             deps,
		logger:           logger,
		now:              now,
		orgVersions:      make(map[string]int64),
		acctVersions:     make(map[string]int64),
		acctStatus:       make(map[string]AccountStatus),
		acctLastTest:     make(map[string]*TestResult),
		acctLoginBy:      make(map[string]string),
		testingAccounts:  make(map[string]bool),
		lifecycleCtx:     lifeCtx,
		lifecycleCancel:  lifeCancel,
	}

	if err := svc.seedVersionCache(ctx); err != nil {
		lifeCancel()
		return nil, err
	}
	return svc, nil
}

// Close cancels background login stream forwarders and waits for them to exit cleanly.
func (s *Service) Close() error {
	s.lifecycleCancel()
	s.wg.Wait()
	return nil
}

func (s *Service) seedVersionCache(ctx context.Context) error {
	return s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id FROM organization`)
		if err != nil {
			return fmt.Errorf("providers: load organizations: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			s.orgVersions[id] = 1
		}
		if err := rows.Err(); err != nil {
			return err
		}

		arows, err := r.QueryContext(ctx, `SELECT id FROM provider_account`)
		if err != nil {
			return fmt.Errorf("providers: load provider accounts: %w", err)
		}
		defer func() { _ = arows.Close() }()
		for arows.Next() {
			var id string
			if err := arows.Scan(&id); err != nil {
				return err
			}
			s.acctVersions[id] = 1
			s.acctStatus[id] = StatusUntested
		}
		return arows.Err()
	})
}

// ---------- Organizations ----------

// ListOrganizations returns all organizations ordered by creation time.
func (s *Service) ListOrganizations(ctx context.Context) ([]Organization, error) {
	var out []Organization
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, name, kind, COALESCE(billing_contact, ''), created_at FROM organization ORDER BY created_at ASC, id ASC`)
		if err != nil {
			return fmt.Errorf("providers: list organizations: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var o Organization
			var kind string
			if err := rows.Scan(&o.ID, &o.Name, &kind, &o.BillingContact, &o.CreatedAt); err != nil {
				return err
			}
			o.Kind = OrganizationKind(kind)
			o.Version = s.orgVersion(o.ID)
			out = append(out, o)
		}
		return rows.Err()
	})
	return out, err
}

// GetOrganization fetches one organization by ID.
func (s *Service) GetOrganization(ctx context.Context, id string) (Organization, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Organization{}, newError(ErrInvalidArgument, "organization id is required", nil)
	}
	var o Organization
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var kind string
		err := r.QueryRowContext(ctx, `SELECT id, name, kind, COALESCE(billing_contact, ''), created_at FROM organization WHERE id = ?`, id).
			Scan(&o.ID, &o.Name, &kind, &o.BillingContact, &o.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("organization %q not found", id), nil)
		}
		if err != nil {
			return fmt.Errorf("providers: get organization %s: %w", id, err)
		}
		o.Kind = OrganizationKind(kind)
		o.Version = s.orgVersion(o.ID)
		return nil
	})
	return o, err
}

// CreateOrganization creates a new organization and audits organization.saved.
func (s *Service) CreateOrganization(ctx context.Context, actorID string, in CreateOrganizationInput) (Organization, error) {
	return s.SaveOrganization(ctx, actorID, SaveOrganizationInput{
		Name:           in.Name,
		Kind:           in.Kind,
		BillingContact: in.BillingContact,
	})
}

// UpdateOrganization updates an existing organization with optimistic concurrency.
func (s *Service) UpdateOrganization(ctx context.Context, actorID string, in UpdateOrganizationInput) (Organization, error) {
	if strings.TrimSpace(in.ID) == "" {
		return Organization{}, newError(ErrInvalidArgument, "organization id is required", nil)
	}
	return s.SaveOrganization(ctx, actorID, SaveOrganizationInput(in))
}

// SaveOrganization creates (when ID is empty) or updates an organization (AdminService.SaveOrganization).
func (s *Service) SaveOrganization(ctx context.Context, actorID string, in SaveOrganizationInput) (Organization, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return Organization{}, newError(ErrInvalidArgument, "organization name is required", nil)
	}
	if in.Kind != OrgKindPersonal && in.Kind != OrgKindCompany {
		return Organization{}, newError(ErrInvalidArgument, fmt.Sprintf("organization kind must be personal or company, got %q", in.Kind), nil)
	}
	billing := strings.TrimSpace(in.BillingContact)
	id := strings.TrimSpace(in.ID)
	nowMs := s.now().UTC().UnixMilli()

	var org Organization
	isCreate := id == ""
	if isCreate {
		id = "org_" + ulid.Make().String()
		err := s.store.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx,
				`INSERT INTO organization (id, name, kind, billing_contact, created_at) VALUES (?, ?, ?, ?, ?)`,
				id, name, string(in.Kind), nullIfEmpty(billing), nowMs,
			)
			if err != nil {
				return fmt.Errorf("providers: insert organization: %w", err)
			}
			return nil
		})
		if err != nil {
			return Organization{}, err
		}
		s.mu.Lock()
		s.orgVersions[id] = 1
		s.mu.Unlock()
		org = Organization{
			ID:             id,
			Name:           name,
			Kind:           in.Kind,
			BillingContact: billing,
			CreatedAt:      nowMs,
			Version:        1,
		}
	} else {
		existing, err := s.GetOrganization(ctx, id)
		if err != nil {
			return Organization{}, err
		}
		if in.ExpectedVersion > 0 && in.ExpectedVersion != existing.Version {
			return Organization{}, newError(ErrVersionConflict,
				fmt.Sprintf("organization %s expected version %d, current version %d", id, in.ExpectedVersion, existing.Version), nil)
		}
		err = s.store.Tx(ctx, func(w *store.Writer) error {
			res, err := w.ExecContext(ctx,
				`UPDATE organization SET name = ?, kind = ?, billing_contact = ? WHERE id = ?`,
				name, string(in.Kind), nullIfEmpty(billing), id,
			)
			if err != nil {
				return fmt.Errorf("providers: update organization %s: %w", id, err)
			}
			n, _ := res.RowsAffected()
			if n == 0 {
				return newError(ErrNotFound, fmt.Sprintf("organization %q not found", id), nil)
			}
			return nil
		})
		if err != nil {
			return Organization{}, err
		}
		s.mu.Lock()
		nextVer := existing.Version + 1
		s.orgVersions[id] = nextVer
		s.mu.Unlock()
		org = Organization{
			ID:             id,
			Name:           name,
			Kind:           in.Kind,
			BillingContact: billing,
			CreatedAt:      existing.CreatedAt,
			Version:        nextVer,
		}
	}

	s.recordAudit(ctx, actorID, "organization.saved", org.ID, map[string]any{
		"created":         isCreate,
		"name":            org.Name,
		"kind":            string(org.Kind),
		"billing_contact": org.BillingContact,
		"version":         org.Version,
	})
	return org, nil
}

func (s *Service) orgVersion(id string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v, ok := s.orgVersions[id]; ok && v > 0 {
		return v
	}
	return 1
}

// ---------- Provider Accounts ----------

// ListProviderAccounts returns provider accounts (optionally filtered by orgID).
// Never decrypts secrets — works even when the secrets store is in degraded locked mode.
func (s *Service) ListProviderAccounts(ctx context.Context, orgID string) ([]ProviderAccount, error) {
	orgID = strings.TrimSpace(orgID)
	var out []ProviderAccount
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			rows *sql.Rows
			err  error
		)
		if orgID != "" {
			rows, err = r.QueryContext(ctx, `SELECT id, org_id, vendor, mode, COALESCE(label, ''), COALESCE(secret_ref, ''),
				COALESCE(config_dir, ''), COALESCE(terms_check, ''), COALESCE(enabled, 0), window_reset_at, COALESCE(limits, '')
				FROM provider_account WHERE org_id = ? ORDER BY id ASC`, orgID)
		} else {
			rows, err = r.QueryContext(ctx, `SELECT id, org_id, vendor, mode, COALESCE(label, ''), COALESCE(secret_ref, ''),
				COALESCE(config_dir, ''), COALESCE(terms_check, ''), COALESCE(enabled, 0), window_reset_at, COALESCE(limits, '')
				FROM provider_account ORDER BY org_id ASC, id ASC`)
		}
		if err != nil {
			return fmt.Errorf("providers: list accounts: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			acc, err := s.scanAccount(rows)
			if err != nil {
				return err
			}
			out = append(out, acc)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		s.enrichAccountMeta(ctx, &out[i])
	}
	return out, nil
}

// GetProviderAccount fetches one provider account by ID without decrypting its secret.
// Works even when the secrets store is in degraded locked mode.
func (s *Service) GetProviderAccount(ctx context.Context, accountID string) (ProviderAccount, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return ProviderAccount{}, newError(ErrInvalidArgument, "account_id is required", nil)
	}
	var acc ProviderAccount
	err := s.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx, `SELECT id, org_id, vendor, mode, COALESCE(label, ''), COALESCE(secret_ref, ''),
			COALESCE(config_dir, ''), COALESCE(terms_check, ''), COALESCE(enabled, 0), window_reset_at, COALESCE(limits, '')
			FROM provider_account WHERE id = ?`, accountID)
		var err error
		acc, err = s.scanAccount(row)
		if errors.Is(err, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("provider account %q not found", accountID), nil)
		}
		return err
	})
	if err != nil {
		return ProviderAccount{}, err
	}
	s.enrichAccountMeta(ctx, &acc)
	return acc, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Service) scanAccount(sc rowScanner) (ProviderAccount, error) {
	var (
		acc       ProviderAccount
		mode      string
		termsJSON string
		enabled   int
		winReset  sql.NullInt64
	)
	if err := sc.Scan(
		&acc.ID, &acc.OrgID, &acc.Vendor, &mode, &acc.Label, &acc.SecretRef,
		&acc.ConfigDir, &termsJSON, &enabled, &winReset, &acc.LimitsJSON,
	); err != nil {
		return ProviderAccount{}, err
	}
	acc.Mode = ProviderMode(mode)
	acc.Enabled = enabled != 0
	if winReset.Valid {
		v := winReset.Int64
		acc.WindowResetAt = &v
	}
	if strings.TrimSpace(termsJSON) != "" {
		var tc TermsCheck
		if err := json.Unmarshal([]byte(termsJSON), &tc); err == nil {
			acc.TermsCheck = &tc
		}
	}
	return acc, nil
}

func (s *Service) enrichAccountMeta(ctx context.Context, acc *ProviderAccount) {
	if acc.SecretRef != "" {
		if meta, err := s.secrets.Meta(acc.SecretRef); err == nil {
			acc.SecretSet = meta.SecretSet
			acc.SecretUpdatedAt = meta.UpdatedAt
		}
	}
	s.mu.RLock()
	if v, ok := s.acctVersions[acc.ID]; ok && v > 0 {
		acc.Version = v
	} else {
		acc.Version = 1
	}
	if st, ok := s.acctStatus[acc.ID]; ok && st != "" {
		acc.Status = st
	} else {
		acc.Status = StatusUntested
	}
	if lt, ok := s.acctLastTest[acc.ID]; ok && lt != nil {
		cp := *lt
		cp.Checks = append([]TestCheck(nil), lt.Checks...)
		acc.LastTest = &cp
	}
	acc.LoginStartedBy = s.acctLoginBy[acc.ID]
	s.mu.RUnlock()

	acc.TermsCheckState = s.computeTermsState(ctx, *acc)
}

func (s *Service) computeTermsState(ctx context.Context, acc ProviderAccount) TermsCheckState {
	nowMs := s.now().UTC().UnixMilli()
	if isTermsCheckValid(acc.TermsCheck, nowMs) {
		return TermsRecorded
	}
	if acc.Mode == ModeSubscription {
		if single, err := s.isSingleMemberOrg(ctx, acc.OrgID); err == nil && single {
			return TermsNotNeeded
		}
	}
	return TermsMissing
}

func isTermsCheckValid(tc *TermsCheck, nowMs int64) bool {
	if tc == nil {
		return false
	}
	if strings.TrimSpace(tc.Vendor) == "" ||
		strings.TrimSpace(tc.Plan) == "" ||
		strings.TrimSpace(tc.Use) == "" ||
		strings.TrimSpace(tc.CheckedOn) == "" ||
		strings.TrimSpace(tc.Link) == "" {
		return false
	}
	if tc.NeedsRecheckBy != nil && nowMs > *tc.NeedsRecheckBy {
		return false
	}
	return true
}

func (s *Service) isSingleMemberOrg(ctx context.Context, orgID string) (bool, error) {
	var maxMembers int
	err := s.store.Read(ctx, func(r *store.Reader) error {
		// Check if any project in this org has >1 member.
		err := r.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(cnt), 0) FROM (
				SELECT COUNT(pm.member_id) AS cnt
				FROM project p
				LEFT JOIN project_member pm ON pm.project_id = p.id
				WHERE p.org_id = ?
				GROUP BY p.id
			)`, orgID).Scan(&maxMembers)
		if err != nil {
			return err
		}
		if maxMembers > 1 {
			return nil
		}
		// Also check active hub member count if org is company with multiple active members and no projects yet.
		var orgKind string
		if err := r.QueryRowContext(ctx, `SELECT kind FROM organization WHERE id = ?`, orgID).Scan(&orgKind); err != nil {
			return nil
		}
		if orgKind == string(OrgKindPersonal) {
			maxMembers = 1
		}
		return nil
	})
	return maxMembers <= 1, err
}

// SaveProviderAccount creates or updates a provider account across subscription, api_key, and cloud modes.
// Secret values are write-only, encrypted via internal/secrets, never written to SQLite, logs, or RPC
// responses, and audited as "[secret changed]" (Dev Plan §16.11).
func (s *Service) SaveProviderAccount(ctx context.Context, actorID string, in SaveProviderAccountInput) (ProviderAccount, error) {
	orgID := strings.TrimSpace(in.OrgID)
	vendor := strings.TrimSpace(in.Vendor)
	label := strings.TrimSpace(in.Label)
	limitsJSON := strings.TrimSpace(in.LimitsJSON)

	if orgID == "" {
		return ProviderAccount{}, newError(ErrInvalidArgument, "organization_id is required", nil)
	}
	if vendor == "" {
		return ProviderAccount{}, newError(ErrInvalidArgument, "vendor is required", nil)
	}
	if in.Mode != ModeSubscription && in.Mode != ModeAPIKey && in.Mode != ModeCloud {
		return ProviderAccount{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid provider mode %q", in.Mode), nil)
	}
	if limitsJSON != "" && !json.Valid([]byte(limitsJSON)) {
		return ProviderAccount{}, newError(ErrInvalidArgument, "limits_json must be valid JSON", nil)
	}
	if _, err := s.GetOrganization(ctx, orgID); err != nil {
		return ProviderAccount{}, err
	}

	executor := strings.TrimSpace(in.Executor)
	if executor == "" {
		executor = ExecutorForVendor(vendor)
	}
	dirs, err := EnsureExecutorDir(s.providersDir, orgID, executor)
	if err != nil {
		return ProviderAccount{}, err
	}

	id := strings.TrimSpace(in.ID)
	isCreate := id == ""
	var existing ProviderAccount
	if isCreate {
		id = "pva_" + ulid.Make().String()
	} else {
		existing, err = s.GetProviderAccount(ctx, id)
		if err != nil {
			return ProviderAccount{}, err
		}
		if in.ExpectedVersion > 0 && in.ExpectedVersion != existing.Version {
			return ProviderAccount{}, newError(ErrVersionConflict,
				fmt.Sprintf("provider account %s expected version %d, current version %d", id, in.ExpectedVersion, existing.Version), nil)
		}
	}

	secretRef := existing.SecretRef
	secretChanged := false
	if in.APIKey != nil {
		rawKey := strings.TrimSpace(*in.APIKey)
		if rawKey == "" {
			return ProviderAccount{}, newError(ErrSecretRequired, "api_key cannot be empty when supplied", nil)
		}
		secretRef = "providers/" + id
		secVal := secrets.NewSecret(rawKey)
		defer secVal.Zero()
		if err := s.secrets.Put(ctx, secretRef, secVal); err != nil {
			if errors.Is(err, secrets.ErrLocked) {
				return ProviderAccount{}, newError(ErrSecretsLocked, "cannot store provider credential while secrets are locked", err)
			}
			return ProviderAccount{}, fmt.Errorf("providers: store secret for %s: %w", id, err)
		}
		secretChanged = true
	}

	enabledInt := 0
	if in.Enabled {
		enabledInt = 1
	}

	if isCreate {
		err = s.store.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `INSERT INTO provider_account
				(id, org_id, vendor, mode, label, secret_ref, config_dir, terms_check, enabled, window_reset_at, limits)
				VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, NULL, ?)`,
				id, orgID, vendor, string(in.Mode), nullIfEmpty(label), nullIfEmpty(secretRef),
				dirs.ConfigDir, enabledInt, nullIfEmpty(limitsJSON),
			)
			if err != nil {
				return fmt.Errorf("providers: insert account %s: %w", id, err)
			}
			return nil
		})
		if err != nil {
			return ProviderAccount{}, err
		}
		s.mu.Lock()
		s.acctVersions[id] = 1
		s.acctStatus[id] = StatusUntested
		s.mu.Unlock()
	} else {
		err = s.store.Tx(ctx, func(w *store.Writer) error {
			res, err := w.ExecContext(ctx, `UPDATE provider_account
				SET org_id = ?, vendor = ?, mode = ?, label = ?, secret_ref = ?, config_dir = ?, enabled = ?, limits = ?
				WHERE id = ?`,
				orgID, vendor, string(in.Mode), nullIfEmpty(label), nullIfEmpty(secretRef),
				dirs.ConfigDir, enabledInt, nullIfEmpty(limitsJSON), id,
			)
			if err != nil {
				return fmt.Errorf("providers: update account %s: %w", id, err)
			}
			n, _ := res.RowsAffected()
			if n == 0 {
				return newError(ErrNotFound, fmt.Sprintf("provider account %q not found", id), nil)
			}
			return nil
		})
		if err != nil {
			return ProviderAccount{}, err
		}
		s.mu.Lock()
		s.acctVersions[id] = existing.Version + 1
		if secretChanged {
			s.acctStatus[id] = StatusUntested
		}
		s.mu.Unlock()
	}

	saved, err := s.GetProviderAccount(ctx, id)
	if err != nil {
		return ProviderAccount{}, err
	}

	auditDetails := map[string]any{
		"created":        isCreate,
		"org_id":         saved.OrgID,
		"vendor":         saved.Vendor,
		"mode":           string(saved.Mode),
		"label":          saved.Label,
		"enabled":        saved.Enabled,
		"secret_ref":     saved.SecretRef,
		"secret_set":     saved.SecretSet,
		"secret_changed": secretChanged,
		"version":        saved.Version,
	}
	if secretChanged {
		// Dev Plan §16.11: audit records "[secret changed]" instead of old and new values.
		auditDetails["secret_status"] = "[secret changed]"
	}
	s.recordAudit(ctx, actorID, "provider.account_saved", saved.ID, auditDetails)
	s.publishProviderState(ctx, saved)
	s.logger.Info("provider account saved",
		"account_id", saved.ID, "org_id", saved.OrgID, "vendor", saved.Vendor,
		"mode", saved.Mode, "secret_set", saved.SecretSet, "secret_changed", secretChanged)
	return saved, nil
}

// ExecutorEnv builds the isolated launch specification (dedicated mode-0700 HOME and config dir,
// non-secret env vars, and redacted *secrets.Secrets) for running an executor with accountID.
// Fails with ErrSecretsLocked if the account references an encrypted secret while the store is locked.
func (s *Service) ExecutorEnv(ctx context.Context, accountID, executor string) (ExecutorLaunchSpec, error) {
	acc, err := s.GetProviderAccount(ctx, accountID)
	if err != nil {
		return ExecutorLaunchSpec{}, err
	}
	if strings.TrimSpace(executor) == "" {
		executor = ExecutorForVendor(acc.Vendor)
	}
	dirs, err := EnsureExecutorDir(s.providersDir, acc.OrgID, executor)
	if err != nil {
		return ExecutorLaunchSpec{}, err
	}

	var secBag *secrets.Secrets
	if acc.SecretRef != "" {
		rawSec, err := s.secrets.Get(ctx, acc.SecretRef)
		if err != nil {
			if errors.Is(err, secrets.ErrLocked) {
				return ExecutorLaunchSpec{}, newError(ErrSecretsLocked, "cannot decrypt provider secret while secrets are locked", err)
			}
			return ExecutorLaunchSpec{}, fmt.Errorf("providers: load secret for %s: %w", acc.ID, err)
		}
		defer rawSec.Zero()
		secBag = populateSecretEnv(acc.Vendor, acc.Mode, rawSec)
	} else {
		secBag = secrets.NewSecrets(nil)
	}

	return ExecutorLaunchSpec{
		OrgID:     acc.OrgID,
		AccountID: acc.ID,
		Vendor:    acc.Vendor,
		Mode:      acc.Mode,
		Executor:  NormalizeExecutor(executor),
		ConfigDir: dirs.ConfigDir,
		HomeDir:   dirs.HomeDir,
		Env:       BaseExecutorEnv(dirs, executor),
		Secrets:   secBag,
	}, nil
}

// ExecutorHome ensures and returns the dedicated mode-0700 executor HOME directory for (orgID, executor).
func (s *Service) ExecutorHome(orgID, executor string) (ExecutorDirs, error) {
	return EnsureExecutorDir(s.providersDir, orgID, executor)
}

// ---------- Vendor Terms Check (Q22, Master Plan 10.5) ----------

// RecordTermsCheck stores and audits the vendor terms check record for accountID.
func (s *Service) RecordTermsCheck(ctx context.Context, actorID, accountID string, in TermsCheckInput) (ProviderAccount, error) {
	acc, err := s.GetProviderAccount(ctx, accountID)
	if err != nil {
		return ProviderAccount{}, err
	}
	vendor := strings.TrimSpace(in.Vendor)
	if vendor == "" {
		vendor = acc.Vendor
	}
	plan := strings.TrimSpace(in.Plan)
	use := strings.TrimSpace(in.Use)
	checkedOn := strings.TrimSpace(in.CheckedOn)
	if checkedOn == "" {
		checkedOn = s.now().UTC().Format("2006-01-02")
	}
	link := strings.TrimSpace(in.Link)
	if plan == "" || use == "" || link == "" {
		return ProviderAccount{}, newError(ErrInvalidArgument, "terms_check requires plan, use, and link", nil)
	}

	checkedByName := s.lookupMemberName(ctx, actorID)
	tc := TermsCheck{
		Vendor:        vendor,
		Plan:          plan,
		Use:           use,
		CheckedOn:     checkedOn,
		Link:          link,
		CheckedByID:   actorID,
		CheckedByName: checkedByName,
		Note:          strings.TrimSpace(in.Note),
	}
	raw, err := json.Marshal(tc)
	if err != nil {
		return ProviderAccount{}, fmt.Errorf("providers: marshal terms_check: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE provider_account SET terms_check = ? WHERE id = ?`, string(raw), acc.ID)
		return err
	})
	if err != nil {
		return ProviderAccount{}, fmt.Errorf("providers: save terms_check %s: %w", acc.ID, err)
	}

	s.mu.Lock()
	s.acctVersions[acc.ID] = acc.Version + 1
	s.mu.Unlock()

	updated, err := s.GetProviderAccount(ctx, acc.ID)
	if err != nil {
		return ProviderAccount{}, err
	}
	s.recordAudit(ctx, actorID, "provider.terms_recorded", updated.ID, map[string]any{
		"org_id":     updated.OrgID,
		"vendor":     tc.Vendor,
		"plan":       tc.Plan,
		"use":        tc.Use,
		"checked_on": tc.CheckedOn,
		"link":       tc.Link,
		"checked_by": actorID,
	})
	s.publishProviderState(ctx, updated)
	return updated, nil
}

// MarkTermsNeedsRecheck records that plan or use changed on an existing terms check, granting a
// 14-day grace period before the binding gate applies again (Master Plan 10.5).
func (s *Service) MarkTermsNeedsRecheck(ctx context.Context, actorID, accountID, newPlan, newUse string) (ProviderAccount, error) {
	acc, err := s.GetProviderAccount(ctx, accountID)
	if err != nil {
		return ProviderAccount{}, err
	}
	if acc.TermsCheck == nil {
		return ProviderAccount{}, newError(ErrTermsCheckMissing, "no existing terms check to update", nil)
	}
	tc := *acc.TermsCheck
	if strings.TrimSpace(newPlan) != "" {
		tc.Plan = strings.TrimSpace(newPlan)
	}
	if strings.TrimSpace(newUse) != "" {
		tc.Use = strings.TrimSpace(newUse)
	}
	deadline := s.now().UTC().Add(termsRecheckGrace).UnixMilli()
	tc.NeedsRecheckBy = &deadline

	raw, err := json.Marshal(tc)
	if err != nil {
		return ProviderAccount{}, err
	}
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE provider_account SET terms_check = ? WHERE id = ?`, string(raw), acc.ID)
		return err
	}); err != nil {
		return ProviderAccount{}, err
	}
	updated, err := s.GetProviderAccount(ctx, acc.ID)
	if err != nil {
		return ProviderAccount{}, err
	}
	s.recordAudit(ctx, actorID, "provider.terms_recheck_required", updated.ID, map[string]any{
		"plan":             tc.Plan,
		"use":              tc.Use,
		"needs_recheck_by": deadline,
	})
	return updated, nil
}

// PrelaunchTermsChecklist returns the Q22 pre-launch terms check status for every provider account (C8).
func (s *Service) PrelaunchTermsChecklist(ctx context.Context) ([]TermsChecklistItem, error) {
	accounts, err := s.ListProviderAccounts(ctx, "")
	if err != nil {
		return nil, err
	}
	items := make([]TermsChecklistItem, 0, len(accounts))
	for _, a := range accounts {
		items = append(items, TermsChecklistItem{
			AccountID: a.ID,
			OrgID:     a.OrgID,
			Vendor:    a.Vendor,
			Mode:      a.Mode,
			Label:     a.Label,
			State:     a.TermsCheckState,
			Check:     a.TermsCheck,
		})
	}
	return items, nil
}

// CheckTermsForProject enforces the Master Plan 10.5 / C8 terms-check gate: a subscription account
// cannot be bound to or used by a project with more than one member until a valid terms check exists.
func (s *Service) CheckTermsForProject(ctx context.Context, accountID, projectID string) error {
	acc, err := s.GetProviderAccount(ctx, accountID)
	if err != nil {
		return err
	}
	if acc.Mode != ModeSubscription {
		return nil
	}
	memberCount, err := s.projectMemberCount(ctx, projectID)
	if err != nil {
		return err
	}
	if memberCount <= 1 {
		return nil
	}
	if !isTermsCheckValid(acc.TermsCheck, s.now().UTC().UnixMilli()) {
		err := newError(ErrTermsCheckMissing,
			fmt.Sprintf("subscription account %s requires a recorded vendor terms check for multi-member project %s", acc.ID, projectID), nil)
		err.Params = map[string]string{
			"account_id": acc.ID,
			"project_id": projectID,
		}
		return err
	}
	return nil
}

func (s *Service) projectMemberCount(ctx context.Context, projectID string) (int, error) {
	if strings.TrimSpace(projectID) == "" {
		return 0, nil
	}
	var count int
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_member WHERE project_id = ?`, projectID).Scan(&count)
	})
	return count, err
}

func (s *Service) lookupMemberName(ctx context.Context, memberID string) string {
	if strings.TrimSpace(memberID) == "" {
		return ""
	}
	var name string
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, memberID).Scan(&name)
	})
	if name == "" {
		return memberID
	}
	return name
}

// ---------- StartProviderLogin (Device Code Streaming to P19) ----------

// StartProviderLogin initiates an interactive subscription login inside the account's mode-0700
// config directory, returns the device-code verification URL and user code, and streams subsequent
// login lifecycle events to P19 via Publisher.
func (s *Service) StartProviderLogin(ctx context.Context, actorID, accountID string) (LoginStartResult, error) {
	acc, err := s.GetProviderAccount(ctx, accountID)
	if err != nil {
		return LoginStartResult{}, err
	}
	if acc.Mode != ModeSubscription {
		return LoginStartResult{}, newError(ErrInvalidArgument, "StartProviderLogin is only supported for subscription provider accounts", nil)
	}

	executor := ExecutorForVendor(acc.Vendor)
	dirs, err := EnsureExecutorDir(s.providersDir, acc.OrgID, executor)
	if err != nil {
		return LoginStartResult{}, err
	}

	sess, err := s.deps.LoginRunner.StartLogin(ctx, LoginRequest{
		AccountID: acc.ID,
		OrgID:     acc.OrgID,
		Vendor:    acc.Vendor,
		Executor:  executor,
		ConfigDir: dirs.ConfigDir,
		HomeDir:   dirs.HomeDir,
		Env:       BaseExecutorEnv(dirs, executor),
	})
	if err != nil {
		return LoginStartResult{}, fmt.Errorf("providers: start login %s: %w", acc.ID, err)
	}

	s.mu.Lock()
	s.acctLoginBy[acc.ID] = actorID
	s.mu.Unlock()

	initialEv := LoginEvent{
		AccountID: acc.ID,
		LoginURL:  sess.LoginURL,
		UserCode:  sess.UserCode,
		ExpiresAt: sess.ExpiresAt,
		State:     "pending",
		Message:   "device code ready",
	}
	_ = s.deps.Publisher.Publish(ctx, "hub", "provider.login.event", initialEv)

	s.recordAudit(ctx, actorID, "provider.login", acc.ID, map[string]any{
		"org_id":     acc.OrgID,
		"vendor":     acc.Vendor,
		"mode":       string(acc.Mode),
		"expires_at": sess.ExpiresAt,
	})

	if sess.Events != nil {
		s.wg.Add(1)
		go s.pumpLoginEvents(actorID, acc, sess.Events)
	}

	return LoginStartResult{
		LoginURL:  sess.LoginURL,
		UserCode:  sess.UserCode,
		ExpiresAt: sess.ExpiresAt,
	}, nil
}

func (s *Service) pumpLoginEvents(actorID string, acc ProviderAccount, ch <-chan LoginEvent) {
	defer s.wg.Done()
	for {
		select {
		case <-s.lifecycleCtx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.AccountID == "" {
				ev.AccountID = acc.ID
			}
			_ = s.deps.Publisher.Publish(s.lifecycleCtx, "hub", "provider.login.event", ev)
			switch ev.State {
			case "completed":
				s.mu.Lock()
				s.acctStatus[acc.ID] = StatusOK
				s.mu.Unlock()
				if fresh, err := s.GetProviderAccount(s.lifecycleCtx, acc.ID); err == nil {
					s.publishProviderState(s.lifecycleCtx, fresh)
				}
				s.recordAudit(s.lifecycleCtx, actorID, "provider.login_completed", acc.ID, map[string]any{
					"org_id": acc.OrgID,
					"vendor": acc.Vendor,
				})
			case "failed", "expired":
				s.mu.Lock()
				s.acctStatus[acc.ID] = StatusLoginExpired
				s.mu.Unlock()
				if fresh, err := s.GetProviderAccount(s.lifecycleCtx, acc.ID); err == nil {
					s.publishProviderState(s.lifecycleCtx, fresh)
				}
				_ = s.deps.Alerts.Raise(s.lifecycleCtx, Alert{
					Kind:      "provider_login_expired",
					Severity:  "warning",
					Subject:   "provider_account:" + acc.ID,
					DedupeKey: "provider_login_expired:" + acc.ID,
					Detail: map[string]any{
						"account_id": acc.ID,
						"org_id":     acc.OrgID,
						"vendor":     acc.Vendor,
						"state":      ev.State,
					},
				})
			}
		}
	}
}

// ---------- TestProviderAccount & Daily Health Check ----------

// TestProviderAccount verifies credentials and connectivity for accountID via AccountTester,
// updates account status/LastTest, alerts on expired/expiring logins, and audits the check.
// No credential value ever enters TestResult, logs, alerts, or audit rows.
func (s *Service) TestProviderAccount(ctx context.Context, actorID, accountID string) (TestResult, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return TestResult{}, newError(ErrInvalidArgument, "account_id is required", nil)
	}

	s.mu.Lock()
	if s.testingAccounts[accountID] {
		s.mu.Unlock()
		return TestResult{}, newError(ErrTestRunning, fmt.Sprintf("provider account %s test is already running", accountID), nil)
	}
	s.testingAccounts[accountID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.testingAccounts, accountID)
		s.mu.Unlock()
	}()

	acc, err := s.GetProviderAccount(ctx, accountID)
	if err != nil {
		return TestResult{}, err
	}

	spec, err := s.ExecutorEnv(ctx, acc.ID, "")
	if err != nil {
		return TestResult{}, err
	}
	defer spec.Secrets.Zero()

	startedAt := s.now().UTC().UnixMilli()
	testID := "tst_" + ulid.Make().String()

	out, testErr := s.deps.AccountTester.TestAccount(ctx, AccountTestInput{
		Account:   acc,
		ConfigDir: spec.ConfigDir,
		HomeDir:   spec.HomeDir,
		Env:       spec.Env,
		Secrets:   spec.Secrets,
	})
	endedAt := s.now().UTC().UnixMilli()

	// Defense in depth: scrub any credential values before storing, logging, auditing, or returning.
	scrub := func(text string) string {
		return spec.Secrets.Scrub(text)
	}

	res := TestResult{
		TestID:    testID,
		StartedAt: startedAt,
		EndedAt:   &endedAt,
		Summary:   scrub(out.Summary),
	}
	for _, c := range out.Checks {
		cc := TestCheck{
			Key:        c.Key,
			State:      c.State,
			ErrorText:  scrub(c.ErrorText),
			DurationMs: c.DurationMs,
		}
		if len(c.Facts) > 0 {
			cc.Facts = make(map[string]string, len(c.Facts))
			for k, v := range c.Facts {
				cc.Facts[k] = scrub(v)
			}
		}
		res.Checks = append(res.Checks, cc)
	}

	var newStatus AccountStatus
	if testErr != nil {
		res.State = TestStateFailed
		safeMsg := scrub(testErr.Error())
		if res.Summary == "" {
			res.Summary = safeMsg
		}
		res.Checks = append(res.Checks, TestCheck{
			Key:        "probe",
			State:      CheckStateFail,
			ErrorText:  safeMsg,
			DurationMs: endedAt - startedAt,
		})
		newStatus = StatusFailing
	} else if out.Passed {
		res.State = TestStatePassed
		newStatus = StatusOK
		if res.Summary == "" {
			res.Summary = "ok"
		}
	} else if out.LoginExpired {
		res.State = TestStateFailed
		newStatus = StatusLoginExpired
		if res.Summary == "" {
			res.Summary = "provider login expired"
		}
	} else {
		res.State = TestStateFailed
		newStatus = StatusFailing
		if res.Summary == "" {
			res.Summary = "provider test failed"
		}
	}

	s.mu.Lock()
	s.acctStatus[acc.ID] = newStatus
	cp := res
	cp.Checks = append([]TestCheck(nil), res.Checks...)
	s.acctLastTest[acc.ID] = &cp
	s.mu.Unlock()

	// Master Plan C8 failure mode: expired subscription/login disables the account and raises
	// provider_login_expired alert routed to the on-duty person.
	if newStatus == StatusLoginExpired {
		_ = s.store.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `UPDATE provider_account SET enabled = 0 WHERE id = ?`, acc.ID)
			return err
		})
		_ = s.deps.Alerts.Raise(ctx, Alert{
			Kind:      "provider_login_expired",
			Severity:  "warning",
			Subject:   "provider_account:" + acc.ID,
			DedupeKey: "provider_login_expired:" + acc.ID,
			Detail: map[string]any{
				"account_id": acc.ID,
				"org_id":     acc.OrgID,
				"vendor":     acc.Vendor,
				"label":      acc.Label,
				"expired":    true,
			},
		})
	} else if newStatus == StatusOK && out.ExpiresAt != nil {
		// Dev Plan §16.5: warn a few days before a known expiry (e.g. Google AI Ultra 7-day expiry).
		remaining := time.Duration(*out.ExpiresAt-endedAt) * time.Millisecond
		if remaining <= s.expiryWarnBefore {
			_ = s.deps.Alerts.Raise(ctx, Alert{
				Kind:      "provider_login_expired",
				Severity:  "warning",
				Subject:   "provider_account:" + acc.ID,
				DedupeKey: "provider_login_expiring:" + acc.ID,
				Detail: map[string]any{
					"account_id": acc.ID,
					"org_id":     acc.OrgID,
					"vendor":     acc.Vendor,
					"expires_at": *out.ExpiresAt,
				},
			})
		}
	}

	s.recordAudit(ctx, actorID, "provider.tested", acc.ID, map[string]any{
		"org_id":  acc.OrgID,
		"vendor":  acc.Vendor,
		"state":   string(res.State),
		"status":  string(newStatus),
		"summary": res.Summary,
	})
	if fresh, err := s.GetProviderAccount(ctx, acc.ID); err == nil {
		s.publishProviderState(ctx, fresh)
	}
	s.logger.Info("provider account tested",
		"account_id", acc.ID, "vendor", acc.Vendor, "state", res.State, "status", newStatus)
	return res, nil
}

// RunDailyTests executes TestProviderAccount across every enabled provider account (C8: 06:30 daily).
func (s *Service) RunDailyTests(ctx context.Context) error {
	accounts, err := s.ListProviderAccounts(ctx, "")
	if err != nil {
		return err
	}
	var errs []error
	for _, acc := range accounts {
		if !acc.Enabled {
			continue
		}
		if _, err := s.TestProviderAccount(ctx, "guildhall-hub", acc.ID); err != nil {
			errs = append(errs, fmt.Errorf("test %s: %w", acc.ID, err))
		}
	}
	return errors.Join(errs...)
}

// MarkWindowExhausted marks an account's rate-limit window exhausted until resetAt (or now + 15m, C8).
func (s *Service) MarkWindowExhausted(ctx context.Context, accountID string, resetAt *int64) error {
	acc, err := s.GetProviderAccount(ctx, accountID)
	if err != nil {
		return err
	}
	until := s.now().UTC().Add(s.windowDefault).UnixMilli()
	if resetAt != nil && *resetAt > s.now().UTC().UnixMilli() {
		until = *resetAt
	}
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE provider_account SET window_reset_at = ? WHERE id = ?`, until, acc.ID)
		return err
	}); err != nil {
		return fmt.Errorf("providers: mark window exhausted %s: %w", acc.ID, err)
	}
	s.deps.Metrics.SetAccountWindowExhausted(acc.ID, true)
	if fresh, err := s.GetProviderAccount(ctx, acc.ID); err == nil {
		s.publishProviderState(ctx, fresh)
	}
	return nil
}

// ---------- Model Bindings & Routing/Fallback (Master Plan 10.3, C8) ----------

// ListModelBindings returns model bindings filtered by optional scopeKind and scopeID.
func (s *Service) ListModelBindings(ctx context.Context, scopeKind, scopeID string) ([]ModelBinding, error) {
	scopeKind = strings.TrimSpace(scopeKind)
	scopeID = strings.TrimSpace(scopeID)
	var out []ModelBinding
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var query strings.Builder
		query.WriteString(`SELECT id, scope_kind, scope_id, role, backend, model, COALESCE(effort, ''),
			COALESCE(account_ids, '[]'), COALESCE(version, 1), COALESCE(updated_by, ''), COALESCE(updated_at, 0)
			FROM model_binding WHERE 1=1`)
		var args []any
		if scopeKind != "" {
			query.WriteString(` AND scope_kind = ?`)
			args = append(args, scopeKind)
		}
		if scopeID != "" {
			query.WriteString(` AND scope_id = ?`)
			args = append(args, scopeID)
		}
		query.WriteString(` ORDER BY scope_kind ASC, scope_id ASC, role ASC`)

		rows, err := r.QueryContext(ctx, query.String(), args...)
		if err != nil {
			return fmt.Errorf("providers: list model bindings: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			b, err := scanModelBinding(rows)
			if err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

func scanModelBinding(sc rowScanner) (ModelBinding, error) {
	var (
		b       ModelBinding
		accJSON string
	)
	if err := sc.Scan(
		&b.ID, &b.ScopeKind, &b.ScopeID, &b.Role, &b.Backend, &b.Model,
		&b.Effort, &accJSON, &b.Version, &b.UpdatedBy, &b.UpdatedAt,
	); err != nil {
		return ModelBinding{}, err
	}
	if strings.TrimSpace(accJSON) != "" {
		_ = json.Unmarshal([]byte(accJSON), &b.AccountIDs)
	}
	return b, nil
}

// SaveModelBinding creates or updates a model binding, enforcing the Q22 terms-check gate for
// subscription accounts on multi-member projects (`failed_precondition/terms_check_missing`).
func (s *Service) SaveModelBinding(ctx context.Context, actorID string, in SaveModelBindingInput) (ModelBinding, error) {
	scopeKind := strings.TrimSpace(in.ScopeKind)
	scopeID := strings.TrimSpace(in.ScopeID)
	role := strings.TrimSpace(in.Role)
	backend := strings.TrimSpace(in.Backend)
	model := strings.TrimSpace(in.Model)
	effort := strings.TrimSpace(in.Effort)

	if scopeKind != "project" && scopeKind != "thread" {
		return ModelBinding{}, newError(ErrInvalidArgument, "scope_kind must be project or thread", nil)
	}
	if scopeID == "" || role == "" || backend == "" || model == "" {
		return ModelBinding{}, newError(ErrInvalidArgument, "scope_id, role, backend, and model are required", nil)
	}
	if len(in.AccountIDs) == 0 {
		return ModelBinding{}, newError(ErrInvalidArgument, "at least one provider account_id is required", nil)
	}

	projectID := scopeID
	if scopeKind == "thread" {
		if pid, err := s.threadProjectID(ctx, scopeID); err == nil {
			projectID = pid
		}
	}
	for _, aid := range in.AccountIDs {
		if err := s.CheckTermsForProject(ctx, aid, projectID); err != nil {
			return ModelBinding{}, err
		}
	}

	accJSON, err := json.Marshal(in.AccountIDs)
	if err != nil {
		return ModelBinding{}, err
	}
	nowMs := s.now().UTC().UnixMilli()
	id := strings.TrimSpace(in.ID)

	var saved ModelBinding
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if id == "" {
			id = "mbd_" + ulid.Make().String()
			_, err := w.ExecContext(ctx, `INSERT INTO model_binding
				(id, scope_kind, scope_id, role, backend, model, effort, account_ids, version, updated_by, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
				id, scopeKind, scopeID, role, backend, model, effort, string(accJSON), actorID, nowMs,
			)
			if err != nil {
				return fmt.Errorf("providers: insert model binding: %w", err)
			}
			saved = ModelBinding{
				ID:         id,
				ScopeKind:  scopeKind,
				ScopeID:    scopeID,
				Role:       role,
				Backend:    backend,
				Model:      model,
				Effort:     effort,
				AccountIDs: append([]string(nil), in.AccountIDs...),
				Version:    1,
				UpdatedBy:  actorID,
				UpdatedAt:  nowMs,
			}
			return nil
		}

		var curVer int64
		if err := w.QueryRowContext(ctx, `SELECT COALESCE(version, 1) FROM model_binding WHERE id = ?`, id).Scan(&curVer); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return newError(ErrNotFound, fmt.Sprintf("model binding %q not found", id), nil)
			}
			return err
		}
		if in.ExpectedVersion > 0 && in.ExpectedVersion != curVer {
			return newError(ErrVersionConflict,
				fmt.Sprintf("model binding %s expected version %d, current version %d", id, in.ExpectedVersion, curVer), nil)
		}
		nextVer := curVer + 1
		_, err := w.ExecContext(ctx, `UPDATE model_binding
			SET scope_kind = ?, scope_id = ?, role = ?, backend = ?, model = ?, effort = ?,
			    account_ids = ?, version = ?, updated_by = ?, updated_at = ?
			WHERE id = ?`,
			scopeKind, scopeID, role, backend, model, effort, string(accJSON), nextVer, actorID, nowMs, id,
		)
		if err != nil {
			return fmt.Errorf("providers: update model binding %s: %w", id, err)
		}
		saved = ModelBinding{
			ID:         id,
			ScopeKind:  scopeKind,
			ScopeID:    scopeID,
			Role:       role,
			Backend:    backend,
			Model:      model,
			Effort:     effort,
			AccountIDs: append([]string(nil), in.AccountIDs...),
			Version:    nextVer,
			UpdatedBy:  actorID,
			UpdatedAt:  nowMs,
		}
		return nil
	})
	if err != nil {
		return ModelBinding{}, err
	}

	s.recordAudit(ctx, actorID, "binding.saved", saved.ID, map[string]any{
		"scope_kind":  saved.ScopeKind,
		"scope_id":    saved.ScopeID,
		"role":        saved.Role,
		"backend":     saved.Backend,
		"model":       saved.Model,
		"account_ids": saved.AccountIDs,
		"version":     saved.Version,
	})
	return saved, nil
}

func (s *Service) threadProjectID(ctx context.Context, threadID string) (string, error) {
	var pid sql.NullString
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT project_id FROM thread WHERE id = ?`, threadID).Scan(&pid)
	})
	return pid.String, err
}

// Resolve selects the first eligible provider account from the thread or project model binding
// and constructs its isolated ExecutorLaunchSpec (Master Plan 10.3, C8).
func (s *Service) Resolve(ctx context.Context, projectID, threadID, role string) (ResolvedProvider, error) {
	var binding ModelBinding
	found := false
	if strings.TrimSpace(threadID) != "" {
		if b, ok, err := s.findBinding(ctx, "thread", threadID, role); err != nil {
			return ResolvedProvider{}, err
		} else if ok {
			binding, found = b, true
		}
	}
	if !found && strings.TrimSpace(projectID) != "" {
		if b, ok, err := s.findBinding(ctx, "project", projectID, role); err != nil {
			return ResolvedProvider{}, err
		} else if ok {
			binding, found = b, true
		}
	}
	if !found {
		return ResolvedProvider{}, newError(ErrNotFound, fmt.Sprintf("no model binding for role %q", role), nil)
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		earliestReset int64
		hadQuota      bool
		hadBudgetCap  bool
		lastBudgetRes BudgetCheckResult
		termsErr      error
	)

	for _, aid := range binding.AccountIDs {
		acc, err := s.GetProviderAccount(ctx, aid)
		if err != nil || !acc.Enabled {
			continue
		}
		if acc.WindowResetAt != nil && *acc.WindowResetAt > nowMs {
			hadQuota = true
			if earliestReset == 0 || *acc.WindowResetAt < earliestReset {
				earliestReset = *acc.WindowResetAt
			}
			continue
		}
		if err := s.CheckTermsForProject(ctx, acc.ID, projectID); err != nil {
			termsErr = err
			continue
		}
		// Hard budget stops apply ONLY to api_key/cloud accounts AND only when an explicit non-null cap is set (R50, C8).
		if acc.Mode == ModeAPIKey || acc.Mode == ModeCloud {
			scopes := []BudgetScope{{ScopeKind: "organization", ScopeID: acc.OrgID, Period: "month"}}
			if projectID != "" {
				scopes = append(scopes, BudgetScope{ScopeKind: "project", ScopeID: projectID, Period: "month"})
			}
			if threadID != "" {
				scopes = append(scopes, BudgetScope{ScopeKind: "thread", ScopeID: threadID, Period: "month"})
			}
			bRes, err := s.CheckBudget(ctx, scopes)
			if err != nil {
				return ResolvedProvider{}, err
			}
			if !bRes.Allowed {
				hadBudgetCap = true
				lastBudgetRes = bRes
				if bRes.ExceededScope != nil {
					s.maybeRaiseHardBudgetAlert(ctx, bRes.ExceededScope.ScopeKind, bRes.ExceededScope.ScopeID, bRes.ExceededScope.Period, bRes.CapMicro, bRes.SpentMicro)
				}
				continue
			}
		}

		spec, err := s.ExecutorEnv(ctx, acc.ID, binding.Backend)
		if err != nil {
			return ResolvedProvider{}, err
		}
		return ResolvedProvider{
			Binding:    binding,
			Account:    acc,
			LaunchSpec: spec,
		}, nil
	}

	if hadQuota {
		err := newError(ErrQuotaExhausted, "all provider accounts for this binding have exhausted rate-limit windows", nil)
		err.Params = map[string]string{"next_reset_at": strconv.FormatInt(earliestReset, 10)}
		return ResolvedProvider{}, err
	}
	if hadBudgetCap {
		return ResolvedProvider{}, budgetCapError(lastBudgetRes)
	}
	if termsErr != nil {
		return ResolvedProvider{}, termsErr
	}
	return ResolvedProvider{}, newError(ErrNotFound, "no enabled provider account available for model binding", nil)
}

func (s *Service) findBinding(ctx context.Context, scopeKind, scopeID, role string) (ModelBinding, bool, error) {
	var b ModelBinding
	var found bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx, `SELECT id, scope_kind, scope_id, role, backend, model, COALESCE(effort, ''),
			COALESCE(account_ids, '[]'), COALESCE(version, 1), COALESCE(updated_by, ''), COALESCE(updated_at, 0)
			FROM model_binding WHERE scope_kind = ? AND scope_id = ? AND role = ?`, scopeKind, scopeID, role)
		var err error
		b, err = scanModelBinding(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	return b, found, err
}

// ---------- Budgets & Usage Metering (R50 / Q6 Nullable Unlimited) ----------

// ListBudgets returns budgets (optionally filtered by scopeKind) along with current-period spend.
// Every unset cap is returned as CapMicro == nil (Unlimited, R50).
func (s *Service) ListBudgets(ctx context.Context, scopeKind string) ([]Budget, error) {
	scopeKind = strings.TrimSpace(scopeKind)
	var out []Budget
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			rows *sql.Rows
			err  error
		)
		if scopeKind != "" {
			rows, err = r.QueryContext(ctx, `SELECT scope_kind, scope_id, period, cap_micro
				FROM budget WHERE scope_kind = ? ORDER BY scope_kind, scope_id, period`, scopeKind)
		} else {
			rows, err = r.QueryContext(ctx, `SELECT scope_kind, scope_id, period, cap_micro
				FROM budget ORDER BY scope_kind, scope_id, period`)
		}
		if err != nil {
			return fmt.Errorf("providers: list budgets: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var b Budget
			var capNull sql.NullInt64
			if err := rows.Scan(&b.ScopeKind, &b.ScopeID, &b.Period, &capNull); err != nil {
				return err
			}
			if capNull.Valid {
				v := capNull.Int64
				b.CapMicro = &v
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		spent, err := s.spentForScope(ctx, out[i].ScopeKind, out[i].ScopeID, out[i].Period)
		if err != nil {
			return nil, err
		}
		out[i].SpentMicro = spent
	}
	return out, nil
}

// SaveBudget sets an explicit positive cap or clears a scope back to Unlimited (CapMicro == nil).
// Never stores 0 to mean Unlimited (Dev Plan §16.11, R50).
func (s *Service) SaveBudget(ctx context.Context, actorID string, in SaveBudgetInput) (Budget, error) {
	scopeKind := strings.TrimSpace(in.ScopeKind)
	scopeID := strings.TrimSpace(in.ScopeID)
	period := strings.TrimSpace(in.Period)
	if !validBudgetScopeKind(scopeKind) {
		return Budget{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid budget scope_kind %q", scopeKind), nil)
	}
	if scopeID == "" {
		return Budget{}, newError(ErrInvalidArgument, "budget scope_id is required", nil)
	}
	if !validBudgetPeriod(period) {
		return Budget{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid budget period %q", period), nil)
	}
	if in.CapMicro != nil && *in.CapMicro <= 0 {
		return Budget{}, newError(ErrInvalidArgument, "cap_micro must be positive or omitted (null = Unlimited; never store 0)", nil)
	}

	var oldCap *int64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var capNull sql.NullInt64
		err := r.QueryRowContext(ctx, `SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
			scopeKind, scopeID, period).Scan(&capNull)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if capNull.Valid {
			v := capNull.Int64
			oldCap = &v
		}
		return nil
	})
	if err != nil {
		return Budget{}, err
	}

	// Master Plan C8: raising an existing cap or removing a cap (back to Unlimited) goes through
	// red-line category 1 approval when a BudgetApprovalHook is wired.
	isRaising := oldCap != nil && (in.CapMicro == nil || *in.CapMicro > *oldCap)
	if isRaising && s.deps.BudgetApproval != nil {
		if err := s.deps.BudgetApproval.RequireBudgetRaiseApproval(ctx, actorID, BudgetScope{
			ScopeKind: scopeKind, ScopeID: scopeID, Period: period,
		}, oldCap, in.CapMicro); err != nil {
			return Budget{}, err
		}
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if in.CapMicro == nil {
			if _, err := w.ExecContext(ctx,
				`DELETE FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
				scopeKind, scopeID, period,
			); err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx,
				`DELETE FROM budget_alert WHERE scope_kind = ? AND scope_id = ? AND (period = ? OR period LIKE ?)`,
				scopeKind, scopeID, period, period+":%",
			); err != nil {
				return err
			}
			return nil
		}
		_, err := w.ExecContext(ctx, `INSERT INTO budget (scope_kind, scope_id, period, cap_micro)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(scope_kind, scope_id, period) DO UPDATE SET cap_micro = excluded.cap_micro`,
			scopeKind, scopeID, period, *in.CapMicro,
		)
		return err
	})
	if err != nil {
		return Budget{}, fmt.Errorf("providers: save budget: %w", err)
	}

	spent, err := s.spentForScope(ctx, scopeKind, scopeID, period)
	if err != nil {
		return Budget{}, err
	}
	res := Budget{
		ScopeKind:  scopeKind,
		ScopeID:    scopeID,
		Period:     period,
		CapMicro:   cloneInt64Ptr(in.CapMicro),
		SpentMicro: spent,
	}

	target := fmt.Sprintf("budget:%s:%s:%s", scopeKind, scopeID, period)
	s.recordAudit(ctx, actorID, "setting.changed", target, map[string]any{
		"key":        target,
		"scope_kind": scopeKind,
		"scope_id":   scopeID,
		"period":     period,
		"old":        formatCapForAudit(oldCap),
		"new":        formatCapForAudit(in.CapMicro),
	})
	return res, nil
}

// CheckBudget evaluates nullable budget caps across scopes.
// Per R50 / Q6: when every scope has cap_micro = NULL (or no row), returns Allowed=true,
// Unlimited=true, Warnings=nil, writes zero budget_alert rows, and raises zero alerts.
func (s *Service) CheckBudget(ctx context.Context, scopes []BudgetScope) (BudgetCheckResult, error) {
	result := BudgetCheckResult{
		Allowed:   true,
		Unlimited: true,
	}
	for _, sc := range scopes {
		if sc.ScopeKind == "" || sc.ScopeID == "" {
			continue
		}
		period := sc.Period
		if period == "" {
			period = "month"
		}
		capMicro, hasCap, err := s.lookupBudgetCap(ctx, sc.ScopeKind, sc.ScopeID, period)
		if err != nil {
			return BudgetCheckResult{}, err
		}
		if !hasCap {
			// Null = Unlimited (R50): never compare, never warn, never write budget_alert.
			continue
		}
		result.Unlimited = false
		spent, err := s.spentForScope(ctx, sc.ScopeKind, sc.ScopeID, period)
		if err != nil {
			return BudgetCheckResult{}, err
		}
		scopeLabel := fmt.Sprintf("%s:%s:%s", sc.ScopeKind, sc.ScopeID, period)
		s.deps.Metrics.SetBudgetRatio(scopeLabel, float64(spent)/float64(capMicro))

		if spent >= capMicro {
			result.Allowed = false
			result.Exceeded = true
			exceeded := BudgetScope{ScopeKind: sc.ScopeKind, ScopeID: sc.ScopeID, Period: period}
			result.ExceededScope = &exceeded
			result.CapMicro = capMicro
			result.SpentMicro = spent
			s.recordAudit(ctx, "guildhall-hub", "budget.hard_stop", scopeLabel, map[string]any{
				"scope_kind":  sc.ScopeKind,
				"scope_id":    sc.ScopeID,
				"period":      period,
				"cap_micro":   capMicro,
				"spent_micro": spent,
			})
		}
		if spent*100 >= capMicro*softAlertPercent {
			result.Warnings = append(result.Warnings, BudgetWarning{
				ScopeKind:  sc.ScopeKind,
				ScopeID:    sc.ScopeID,
				Period:     period,
				CapMicro:   capMicro,
				SpentMicro: spent,
				Level:      softAlertPercent,
			})
			s.maybeRaiseSoftBudgetAlert(ctx, sc.ScopeKind, sc.ScopeID, period, capMicro, spent)
		}
	}
	return result, nil
}

// RecordUsage appends a usage row (always on, even when budgets are Unlimited, R50) and checks
// any explicitly configured non-null budget caps.
func (s *Service) RecordUsage(ctx context.Context, rec UsageRecord) (BudgetCheckResult, error) {
	at := rec.At
	if at == 0 {
		at = s.now().UTC().UnixMilli()
	}
	id := "usg_" + ulid.Make().String()
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `INSERT INTO usage
			(id, turn_id, run_id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, nullIfEmpty(rec.TurnID), nullIfEmpty(rec.RunID), nullIfEmpty(rec.OrgID),
			nullIfEmpty(rec.ProviderAccountID), nullIfEmpty(rec.Model),
			rec.TokensIn, rec.TokensOut, rec.CostMicro, at,
		)
		return err
	})
	if err != nil {
		return BudgetCheckResult{}, fmt.Errorf("providers: record usage: %w", err)
	}

	if rec.TokensIn > 0 {
		s.deps.Metrics.IncUsageTokens(rec.OrgID, rec.ProviderAccountID, rec.Model, "in", rec.TokensIn)
	}
	if rec.TokensOut > 0 {
		s.deps.Metrics.IncUsageTokens(rec.OrgID, rec.ProviderAccountID, rec.Model, "out", rec.TokensOut)
	}
	if rec.CostMicro > 0 {
		s.deps.Metrics.AddUsageCostMicro(rec.OrgID, rec.CostMicro)
	}

	var scopes []BudgetScope
	if rec.OrgID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "organization", ScopeID: rec.OrgID, Period: "month"})
	}
	if rec.ProjectID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "project", ScopeID: rec.ProjectID, Period: "month"})
	}
	if rec.ThreadID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "thread", ScopeID: rec.ThreadID, Period: "month"})
	}
	if rec.MemberID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "member", ScopeID: rec.MemberID, Period: "month"})
	}
	bRes, err := s.CheckBudget(ctx, scopes)
	if err != nil {
		return BudgetCheckResult{}, err
	}
	// Subscription accounts are tracked by windows only and never hard-stopped (Master Plan C8).
	if !bRes.Allowed && rec.ProviderAccountID != "" {
		if acc, err := s.GetProviderAccount(ctx, rec.ProviderAccountID); err == nil && acc.Mode == ModeSubscription {
			bRes.Allowed = true
			bRes.Exceeded = false
			bRes.ExceededScope = nil
		}
	}
	return bRes, nil
}

func (s *Service) lookupBudgetCap(ctx context.Context, scopeKind, scopeID, period string) (int64, bool, error) {
	var capNull sql.NullInt64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		if scopeKind == "thread" {
			// Check thread.budget_cap_micro first, then budget table.
			err := r.QueryRowContext(ctx, `SELECT budget_cap_micro FROM thread WHERE id = ?`, scopeID).Scan(&capNull)
			if err == nil && capNull.Valid && capNull.Int64 > 0 {
				return nil
			}
		}
		err := r.QueryRowContext(ctx, `SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
			scopeKind, scopeID, period).Scan(&capNull)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return 0, false, err
	}
	if !capNull.Valid || capNull.Int64 <= 0 {
		return 0, false, nil
	}
	return capNull.Int64, true, nil
}

func (s *Service) spentForScope(ctx context.Context, scopeKind, scopeID, period string) (int64, error) {
	since := periodStartMs(s.now().UTC(), period)
	var spent int64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		switch scopeKind {
		case "organization":
			return r.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_micro), 0) FROM usage WHERE org_id = ? AND at >= ?`,
				scopeID, since).Scan(&spent)
		case "project":
			return r.QueryRowContext(ctx, `SELECT COALESCE(SUM(u.cost_micro), 0)
				FROM usage u
				JOIN turn t ON t.id = u.turn_id
				JOIN thread th ON th.id = t.thread_id
				WHERE th.project_id = ? AND u.at >= ?`,
				scopeID, since).Scan(&spent)
		case "thread":
			return r.QueryRowContext(ctx, `SELECT COALESCE(SUM(u.cost_micro), 0)
				FROM usage u
				JOIN turn t ON t.id = u.turn_id
				WHERE t.thread_id = ? AND u.at >= ?`,
				scopeID, since).Scan(&spent)
		case "member":
			return r.QueryRowContext(ctx, `SELECT COALESCE(SUM(u.cost_micro), 0)
				FROM usage u
				JOIN turn t ON t.id = u.turn_id
				WHERE t.initiator_id = ? AND u.at >= ?`,
				scopeID, since).Scan(&spent)
		default:
			return nil
		}
	})
	return spent, err
}

func (s *Service) maybeRaiseSoftBudgetAlert(ctx context.Context, scopeKind, scopeID, period string, capMicro, spent int64) {
	periodKey := periodBucketKey(s.now().UTC(), period)
	nowMs := s.now().UTC().UnixMilli()
	var inserted bool
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `INSERT OR IGNORE INTO budget_alert (scope_kind, scope_id, period, level, sent_at)
			VALUES (?, ?, ?, ?, ?)`,
			scopeKind, scopeID, periodKey, softAlertPercent, nowMs,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		inserted = n > 0
		return nil
	})
	if err != nil || !inserted {
		return
	}
	target := fmt.Sprintf("%s:%s:%s", scopeKind, scopeID, period)
	_ = s.deps.Alerts.Raise(ctx, Alert{
		Kind:      "budget_threshold",
		Severity:  "warning",
		Subject:   target,
		DedupeKey: "budget_threshold:" + scopeKind + ":" + scopeID + ":" + periodKey,
		Detail: map[string]any{
			"scope_kind":  scopeKind,
			"scope_id":    scopeID,
			"period":      period,
			"level":       softAlertPercent,
			"cap_micro":   capMicro,
			"spent_micro": spent,
		},
	})
	s.recordAudit(ctx, "guildhall-hub", "budget.alert", target, map[string]any{
		"scope_kind":  scopeKind,
		"scope_id":    scopeID,
		"period":      period,
		"level":       softAlertPercent,
		"cap_micro":   capMicro,
		"spent_micro": spent,
	})
}

func periodStartMs(now time.Time, period string) int64 {
	y, m, d := now.Date()
	switch period {
	case "day":
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).UnixMilli()
	case "week":
		offset := (int(now.Weekday()) + 6) % 7 // Monday = 0
		return time.Date(y, m, d-offset, 0, 0, 0, 0, time.UTC).UnixMilli()
	default: // month
		return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	}
}

func periodBucketKey(now time.Time, period string) string {
	switch period {
	case "day":
		return "day:" + now.Format("2006-01-02")
	case "week":
		y, w := now.ISOWeek()
		return fmt.Sprintf("week:%04d-W%02d", y, w)
	default:
		return "month:" + now.Format("2006-01")
	}
}

func validBudgetScopeKind(k string) bool {
	switch k {
	case "member", "project", "organization", "thread":
		return true
	default:
		return false
	}
}

func validBudgetPeriod(p string) bool {
	switch p {
	case "day", "week", "month":
		return true
	default:
		return false
	}
}

func formatCapForAudit(capMicro *int64) any {
	if capMicro == nil {
		return "Unlimited"
	}
	return *capMicro
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Service) recordAudit(ctx context.Context, actorID, action, target string, details map[string]any) {
	if actorID == "" {
		actorID = "guildhall-hub"
	}
	if err := s.deps.Audit.Record(ctx, AuditEvent{
		Actor:   actorID,
		Action:  action,
		Target:  target,
		Details: details,
	}); err != nil {
		s.logger.Warn("providers: audit record failed", "action", action, "target", target, "err", err)
	}
}

func (s *Service) publishProviderState(ctx context.Context, acc ProviderAccount) {
	// Never include secret values or SecretRef in published events.
	_ = s.deps.Publisher.Publish(ctx, "hub", "provider.state", map[string]any{
		"account_id":        acc.ID,
		"organization_id":   acc.OrgID,
		"vendor":            acc.Vendor,
		"mode":              string(acc.Mode),
		"label":             acc.Label,
		"secret_set":        acc.SecretSet,
		"enabled":           acc.Enabled,
		"status":            string(acc.Status),
		"terms_check_state": string(acc.TermsCheckState),
		"version":           acc.Version,
	})
}
