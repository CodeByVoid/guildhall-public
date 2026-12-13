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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ---------- Vendor read-only check ports ----------

// ASCCertificateSummary summarizes one Apple certificate without exposing private keys.
type ASCCertificateSummary struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	CertificateType string `json:"certificate_type"`
	ExpirationDate  string `json:"expiration_date,omitempty"`
}

// AppleCheckInput supplies non-secret metadata for a read-only App Store Connect check.
type AppleCheckInput struct {
	AccountID     string
	TeamID        string
	ASCAPIKeyPath string
}

// AppleCheckOutput captures read-only App Store Connect check results (zero secrets).
type AppleCheckOutput struct {
	Checks       []TestCheck
	Certificates []ASCCertificateSummary
	BundleIDs    []string
	Summary      string
	Passed       bool
}

// ASCChecker runs read-only Apple App Store Connect API calls (list certificates & bundle IDs)
// inside an isolated signer RAM-disk session without exposing key material (WP-192, R44).
type ASCChecker interface {
	CheckApple(ctx context.Context, in AppleCheckInput) (AppleCheckOutput, error)
}

// PlayCheckInput supplies non-secret metadata for a read-only Android Publisher check.
type PlayCheckInput struct {
	AccountID          string
	DeveloperAccountID string
	ServiceAccountPath string
	CheckPackage       string
}

// PlayCheckOutput captures read-only Google Play Android Publisher check results (zero secrets).
type PlayCheckOutput struct {
	Checks   []TestCheck
	Packages []string
	Summary  string
	Passed   bool
}

// PlayChecker runs read-only Google Play Android Publisher API calls (list apps / verify package
// visibility without creating permanent edits or uploading anything; WP-192, R44).
type PlayChecker interface {
	CheckGooglePlay(ctx context.Context, in PlayCheckInput) (PlayCheckOutput, error)
}

// SignerRAMDiskRunner models executing a read-only credential check inside guild-signer's
// isolated RAM-disk session so decrypted key material never hits disk and is wiped on return.
type SignerRAMDiskRunner interface {
	WithDecryptedCredential(ctx context.Context, devinfoPath string, fn func(ctx context.Context, material []byte) error) error
}

// ---------- GitHub team mirror (read-only by construction) ----------

// GitHubTeamReader reads members of a GitHub team without any write/mutation methods (WP-192, §21.17).
type GitHubTeamReader interface {
	ListTeamMembers(ctx context.Context, org, teamSlug string) ([]string, error)
}

// ReleaseManagerMember describes an active Guild Hall release_manager member.
type ReleaseManagerMember struct {
	MemberID    string
	Name        string
	GitHubLogin string
}

// ReleaseManagerLister lists active Guild Hall release_manager holders without reading `role_grant`
// directly from devaccounts (AGENTS.md §4 package boundary).
type ReleaseManagerLister interface {
	ListReleaseManagers(ctx context.Context) ([]ReleaseManagerMember, error)
}

// NewIdentityReleaseManagerLister adapts *identity.Service + *store.Store (for member profile fields)
// onto ReleaseManagerLister without querying `role_grant` directly.
func NewIdentityReleaseManagerLister(idSvc *identity.Service, st *store.Store) ReleaseManagerLister {
	if idSvc == nil {
		return nil
	}
	return &identityReleaseManagerLister{idSvc: idSvc, store: st}
}

type identityReleaseManagerLister struct {
	idSvc *identity.Service
	store *store.Store
}

func (l *identityReleaseManagerLister) ListReleaseManagers(ctx context.Context) ([]ReleaseManagerMember, error) {
	_, grants, err := l.idSvc.ListRoles(ctx, identity.ListRolesFilter{Role: identity.RoleReleaseManager})
	if err != nil {
		return nil, fmt.Errorf("devaccounts: list release_manager grants: %w", err)
	}
	seen := make(map[string]bool, len(grants))
	memberIDs := make([]string, 0, len(grants))
	for _, g := range grants {
		if g.MemberID == "" || seen[g.MemberID] {
			continue
		}
		seen[g.MemberID] = true
		memberIDs = append(memberIDs, g.MemberID)
	}
	slices.Sort(memberIDs)

	out := make([]ReleaseManagerMember, 0, len(memberIDs))
	if l.store == nil {
		for _, id := range memberIDs {
			out = append(out, ReleaseManagerMember{MemberID: id})
		}
		return out, nil
	}
	err = l.store.Read(ctx, func(r *store.Reader) error {
		for _, id := range memberIDs {
			var name, status, ghLogin string
			qerr := r.QueryRowContext(ctx,
				`SELECT COALESCE(name, ''), COALESCE(status, ''), COALESCE(github_login, '') FROM member WHERE id = ?`,
				id,
			).Scan(&name, &status, &ghLogin)
			if errors.Is(qerr, sql.ErrNoRows) {
				continue
			}
			if qerr != nil {
				return qerr
			}
			if status != "" && status != "active" {
				continue
			}
			out = append(out, ReleaseManagerMember{
				MemberID:    id,
				Name:        name,
				GitHubLogin: strings.TrimSpace(ghLogin),
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("devaccounts: load release_manager member profiles: %w", err)
	}
	return out, nil
}

// ---------- Windows live provider port ----------

// WindowsProviderReader reads live Windows signing provider metadata (WP-192 step 4, WP-193).
type WindowsProviderReader interface {
	GetWindowsSummary(ctx context.Context) (WindowsSummary, error)
}

// NewWindowsSigningServiceAdapter adapts *signer.WindowsSigningService onto WindowsProviderReader.
func NewWindowsSigningServiceAdapter(svc *signer.WindowsSigningService) WindowsProviderReader {
	if svc == nil {
		return nil
	}
	return windowsServiceAdapter{svc: svc}
}

type windowsServiceAdapter struct {
	svc *signer.WindowsSigningService
}

func (a windowsServiceAdapter) GetWindowsSummary(ctx context.Context) (WindowsSummary, error) {
	prov, err := a.svc.GetProvider(ctx, "system", []identity.Role{identity.RoleAdmin})
	if err != nil {
		return WindowsSummary{}, err
	}
	kindStr := settings.WindowsProviderNone
	switch prov.GetProvider() {
	case v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST:
		kindStr = settings.WindowsProviderSelfSignedTest
	case v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_LOCAL_PFX:
		kindStr = settings.WindowsProviderLocalPFX
	case v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_EXTERNAL:
		kindStr = settings.WindowsProviderExternal
	}
	var exp *int64
	if prov.CertExpiresAt != nil {
		v := *prov.CertExpiresAt
		exp = &v
	}
	informational := kindStr == settings.WindowsProviderNone || kindStr == settings.WindowsProviderSelfSignedTest
	status := StatusConfirmed
	if kindStr == settings.WindowsProviderLocalPFX && (prov.GetLastTest() == nil || prov.GetLastTest().GetState() != v1.TestState_TEST_STATE_PASSED) {
		status = StatusConfigured
	}
	return WindowsSummary{
		Provider:         kindStr,
		LabelKey:         windowsLabelKey(kindStr),
		PublisherSubject: prov.GetPublisherSubject(),
		CertExpiresAt:    exp,
		Informational:    informational,
		Status:           status,
	}, nil
}

// ---------- Devinfo remote persistence port (never touches hub_setting in SQL, zero secrets) ----------

// DevinfoRemoteStore persists non-secret DevinfoRemote metadata atomically.
type DevinfoRemoteStore interface {
	Load(ctx context.Context) (*DevinfoRemote, error)
	Save(ctx context.Context, remote DevinfoRemote) error
}

// MemoryRemoteStore is an in-memory DevinfoRemoteStore suitable for unit/acceptance tests without a HubRoot.
type MemoryRemoteStore struct {
	mu  sync.RWMutex
	val *DevinfoRemote
}

func (m *MemoryRemoteStore) Load(_ context.Context) (*DevinfoRemote, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.val == nil {
		return nil, nil
	}
	return cloneDevinfoRemote(m.val), nil
}

func (m *MemoryRemoteStore) Save(_ context.Context, r DevinfoRemote) error {
	m.mu.Lock()
	m.val = cloneDevinfoRemote(&r)
	m.mu.Unlock()
	return nil
}

// FileRemoteStore atomically persists non-secret DevinfoRemote JSON to disk (mode 0600).
type FileRemoteStore struct {
	path string
	mu   sync.Mutex
}

// NewFileRemoteStore constructs a FileRemoteStore storing non-secret devinfo remote metadata at path.
func NewFileRemoteStore(path string) *FileRemoteStore {
	return &FileRemoteStore{path: strings.TrimSpace(path)}
}

func (f *FileRemoteStore) Load(_ context.Context) (*DevinfoRemote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("devaccounts: read devinfo remote state %s: %w", f.path, err)
	}
	var r DevinfoRemote
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("devaccounts: decode devinfo remote state %s: %w", f.path, err)
	}
	return &r, nil
}

func (f *FileRemoteStore) Save(_ context.Context, r DevinfoRemote) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return fmt.Errorf("devaccounts: mkdir devinfo remote dir: %w", err)
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("devaccounts: marshal devinfo remote state: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".devinfo-remote-*.tmp")
	if err != nil {
		return fmt.Errorf("devaccounts: create temp devinfo remote file: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, f.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("devaccounts: rename devinfo remote state: %w", err)
	}
	return nil
}

func cloneDevinfoRemote(r *DevinfoRemote) *DevinfoRemote {
	if r == nil {
		return nil
	}
	cp := *r
	cp.DriftLines = append([]string(nil), r.DriftLines...)
	if r.DriftReportedAt != nil {
		v := *r.DriftReportedAt
		cp.DriftReportedAt = &v
	}
	if r.UpdatedAt != nil {
		v := *r.UpdatedAt
		cp.UpdatedAt = &v
	}
	if r.LastTest != nil {
		tr := *r.LastTest
		if r.LastTest.EndedAt != nil {
			v := *r.LastTest.EndedAt
			tr.EndedAt = &v
		}
		tr.Checks = make([]TestCheck, len(r.LastTest.Checks))
		for i, c := range r.LastTest.Checks {
			if len(c.Facts) > 0 {
				m := make(map[string]string, len(c.Facts))
				for k, v := range c.Facts {
					m[k] = v
				}
				c.Facts = m
			}
			tr.Checks[i] = c
		}
		cp.LastTest = &tr
	}
	return &cp
}

// ---------- Alerts, Audit, Cleanup, Auth, Scheduler ports ----------

// Alert describes an operational alert raised strictly through internal/alerts.
type Alert struct {
	Kind       string
	Severity   string
	Source     string
	SubjectRef string
	TitleKey   string
	DedupeKey  string
	Detail     map[string]any
}

// AlertRaiser raises and clears alerts via internal/alerts (never writing SQLite table `alert`).
type AlertRaiser interface {
	Raise(ctx context.Context, a Alert) error
	Clear(ctx context.Context, dedupeKey string) error
}

// NewAlertsServiceRaiser adapts *alerts.Service onto AlertRaiser.
func NewAlertsServiceRaiser(svc *alerts.Service) AlertRaiser {
	if svc == nil {
		return nil
	}
	return alertsServiceRaiser{svc: svc}
}

type alertsServiceRaiser struct {
	svc *alerts.Service
}

func (r alertsServiceRaiser) Raise(ctx context.Context, a Alert) error {
	src := a.Source
	if src == "" {
		src = "devaccounts"
	}
	_, err := r.svc.Raise(ctx, alerts.RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     src,
		SubjectRef: a.SubjectRef,
		TitleKey:   a.TitleKey,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

func (r alertsServiceRaiser) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := r.svc.Clear(ctx, dedupeKey)
	return err
}

// AuditEvent is one non-secret audit record emitted by devaccounts.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records devaccounts audit events.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink appends audit records atomically inside a store.Writer transaction.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// NewAuditSink adapts *audit.Log onto TxAuditSink.
func NewAuditSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogSink{log: log}
}

type auditLogSink struct {
	log *audit.Log
}

func (a auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

func (a auditLogSink) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Deleter removes ephemeral scratch directory trees (wired to *cleanup.Deleter in production).
type Deleter interface {
	Delete(ctx context.Context, path string) error
}

// TokenVerifier verifies Bearer access tokens when SigningHandler runs without api auth middleware.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// ScheduleRegistrar matches *scheduler.Scheduler.RegisterHandler.
type ScheduleRegistrar interface {
	RegisterHandler(name string, h scheduler.Handler) error
}

// LookupHostFunc resolves hostnames during DNS connectivity checks.
type LookupHostFunc func(ctx context.Context, host string) ([]string, error)

// DialFunc dials TCP endpoints during connectivity checks.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Config configures a devaccounts.Service.
type Config struct {
	HubRoot         string
	RemoteStatePath string
	ScratchBaseDir  string

	Store           *store.Store
	Settings        *settings.Registry
	Secrets         *secrets.Store
	Policy          *policy.Engine
	Verifier        TokenVerifier
	Audit           AuditSink
	Alerts          AlertRaiser
	Deleter         Deleter
	RemoteStore     DevinfoRemoteStore
	ASCChecker      ASCChecker
	PlayChecker     PlayChecker
	WindowsProvider WindowsProviderReader
	GitHubTeams     GitHubTeamReader
	ReleaseManagers ReleaseManagerLister

	GitBin        string
	HTTPClient    *http.Client
	GitCAFile     string
	LookupHost    LookupHostFunc
	Dial          DialFunc
	ConfirmWindow time.Duration

	Now    func() time.Time
	Logger *slog.Logger
}

// NewDevinfoRemoteProvider adapts *Service onto devinfo.DevinfoRemoteProvider so devinfo.HubService
// reads the live V6 devinfo remote configured via SaveDevinfoRemote.
func NewDevinfoRemoteProvider(svc *Service) devinfo.DevinfoRemoteProvider {
	return devinfoRemoteProviderAdapter{svc: svc}
}

type devinfoRemoteProviderAdapter struct {
	svc *Service
}

func (a devinfoRemoteProviderAdapter) GetDevinfoRemote(ctx context.Context, teamID string) (devinfo.RemoteConfig, error) {
	if a.svc == nil {
		return devinfo.RemoteConfig{}, devinfo.ErrRemoteNotConfigured
	}
	r, err := a.svc.loadRemote(ctx)
	if err != nil {
		return devinfo.RemoteConfig{}, err
	}
	if r == nil || strings.TrimSpace(r.URL) == "" {
		return devinfo.RemoteConfig{}, devinfo.ErrRemoteNotConfigured
	}
	authKind := devinfo.RemoteAuthHTTPSToken
	if r.AuthKind == AuthSSHDeployKey {
		authKind = devinfo.RemoteAuthSSHDeployKey
	}
	return devinfo.RemoteConfig{
		TeamID:         teamID,
		URL:            r.URL,
		HostKind:       devinfo.NormalizeRemoteHostKind(r.HostKind),
		AuthKind:       authKind,
		ReadSecretRef:  r.SecretRef,
		WriteSecretRef: r.SecretRef,
		SSHPublicKey:   r.SSHPublicKey,
		SSHHostKey:     r.HostKeyPin,
		TeamMirror: devinfo.TeamMirrorConfig{
			Enabled:  r.TeamMirror.Enabled,
			Org:      r.TeamMirror.Org,
			TeamSlug: r.TeamMirror.Team,
		},
		Version: r.Version,
	}, nil
}
